package vpc

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/IBM/vpc-go-sdk/vpcv1"
	"github.com/hashicorp/packer-plugin-sdk/multistep"
	"github.com/hashicorp/packer-plugin-sdk/packer"
)

// defaultPollInterval is the wait between status polls when a caller does not
// set one explicitly. Transient API errors are handled by the SDK's request
// retries (see vpcRetryMaxAttempts); this interval is purely the cadence at
// which we re-check a resource's status while waiting for it to reach its goal.
const defaultPollInterval = 10 * time.Second

// sleepOrDone waits interval between polls and then reports whether the poll
// goroutine should stop because its parent has already returned (done closed).
func sleepOrDone(interval time.Duration, done <-chan struct{}) (stop bool) {
	time.Sleep(interval)
	select {
	case <-done:
		return true
	default:
		return false
	}
}

type IBMCloudClient struct {
	// // The http client for communicating
	http *http.Client

	// Credentials
	IBMApiKey string
}

// capacityStatusReasonCodes are the instance status-reason codes that mean the
// zone could not place the instance for a capacity / host-placement reason.
// These surface at instance start (the instance is created, then goes to
// "failed"), so a build that supplies several subnets can delete the failed
// instance and retry in another zone. Other failure codes (e.g.
// encryption_key_deleted) are not capacity-related and are not retried.
var capacityStatusReasonCodes = map[string]bool{
	vpcv1.InstanceStatusReasonCodeCannotStartCapacityConst:            true,
	vpcv1.InstanceStatusReasonCodeCannotStartComputeConst:             true,
	vpcv1.InstanceStatusReasonCodeCannotStartPlacementGroupConst:      true,
	vpcv1.InstanceStatusReasonCodeCannotStartReservationCapacityConst: true,
}

// capacityError marks an instance-start failure that a different zone might
// satisfy. stepCreateInstance uses errors.As to decide whether to fall through
// to the next subnet.
type capacityError struct{ msg string }

func (e *capacityError) Error() string { return e.msg }

// newInstanceFailedError builds the error for an instance that reached the
// "failed" status. When the first status reason is a capacity / host-placement
// code it returns a *capacityError (retry another zone); otherwise a plain error
// that aborts the build.
func newInstanceFailedError(reasons []vpcv1.InstanceStatusReason) error {
	if len(reasons) == 0 {
		return fmt.Errorf("[ERROR] Instance returned failed status with no status reason")
	}
	// Prefer a capacity reason from any slot so fallback still triggers when the
	// capacity code isn't the primary reason; IBM usually returns one reason, but
	// the ordering isn't guaranteed.
	chosen, isCapacity := reasons[0], false
	for _, r := range reasons {
		if r.Code != nil && capacityStatusReasonCodes[*r.Code] {
			chosen, isCapacity = r, true
			break
		}
	}
	code, message := "", ""
	if chosen.Code != nil {
		code = *chosen.Code
	}
	if chosen.Message != nil {
		message = *chosen.Message
	}
	full := fmt.Sprintf("[ERROR] Instance returned failed status. Status Reason - %s: %s", code, message)
	if isCapacity {
		return &capacityError{msg: full}
	}
	return fmt.Errorf("%s", full)
}

func (client IBMCloudClient) New(IBMApiKey string) *IBMCloudClient {
	return &IBMCloudClient{
		http: &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
			},
		},
		IBMApiKey: IBMApiKey,
	}
}

func (client IBMCloudClient) waitForResourceReady(resourceID string, resourceType string, timeout time.Duration, state multistep.StateBag) error {
	return client.pollUntil(resourceID, resourceType, "ready", timeout, state, client.isResourceReady)
}

// pollUntil repeatedly invokes check until it reports the resource has reached
// its goal state, the timeout elapses, or check returns an error. Transient API
// errors (5xx/429/network blips) are retried beneath check by the SDK's
// per-request retries (up to vpcRetryMaxAttempts each, see EnableRetries); an
// error surfacing here therefore means those retries were exhausted or the error
// is fatal, so the wait aborts rather than re-checking. goal is used only in
// log/timeout messages (e.g. "ready", "stopped").
func (client IBMCloudClient) pollUntil(
	resourceID string,
	resourceType string,
	goal string,
	timeout time.Duration,
	state multistep.StateBag,
	check func(resourceID string, resourceType string, state multistep.StateBag) (bool, error),
) error {
	ui := state.Get("ui").(packer.Ui)
	done := make(chan struct{})
	defer close(done)
	result := make(chan error, 1)

	go func() {
		attempts := 0
		for {
			attempts += 1
			if attempts%6 == 0 {
				ui.Say(fmt.Sprintf("Waiting time: %d minutes", attempts/6))
			} else {
				ui.Say(".")
			}

			log.Printf("Checking resource state... (attempt: %d)", attempts)
			reached, err := check(resourceID, resourceType, state)
			if err != nil {
				result <- err
				return
			}
			if reached {
				result <- nil
				return
			}

			if sleepOrDone(defaultPollInterval, done) {
				return
			}
		}
	}()

	log.Printf("Waiting for up to %d seconds for resource to become %s", timeout/time.Second, goal)
	select {
	case err := <-result:
		return err
	case <-time.After(timeout):
		err := fmt.Errorf("timeout while waiting for the resource to become %s", goal)
		return err
	}
}

func (client IBMCloudClient) isResourceReady(resourceID string, resourceType string, state multistep.StateBag) (bool, error) {
	var ready bool
	var vpcService *vpcv1.VpcV1
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}

	if resourceType == "instances" {
		options := vpcService.NewGetInstanceOptions(resourceID)
		instance, _, err := vpcService.GetInstance(options)
		if err != nil {
			err := fmt.Errorf("[ERROR] Error occurred while getting instance information. Error: %s", err)
			return false, err
		}
		status := *instance.Status
		if status == "failed" {
			return false, newInstanceFailedError(instance.StatusReasons)
		}
		ready = status == "running"
		return ready, err
	} else if resourceType == "floating_ips" {
		options := vpcService.NewGetFloatingIPOptions(resourceID)
		floatingIP, _, err := vpcService.GetFloatingIP(options)
		if err != nil {
			err := fmt.Errorf("[ERROR] Error occurred while getting floating ip information. Error: %s", err)
			return false, err
		}
		status := *floatingIP.Status
		ready = status == "available"
		return ready, err
	} else if resourceType == "subnets" {
		options := vpcService.NewGetSubnetOptions(resourceID)
		subnet, _, err := vpcService.GetSubnet(options)
		if err != nil {
			err := fmt.Errorf("[ERROR] Error occurred while getting subnet information. Error: %s", err)
			return false, err
		}
		status := *subnet.Status
		ready = status == "available"
		return ready, err
	} else if resourceType == "images" {
		options := vpcService.NewGetImageOptions(resourceID)
		image, _, err := vpcService.GetImage(options)
		if err != nil {
			err := fmt.Errorf("[ERROR] Error occurred while getting image information. Error: %s", err)
			return false, err
		}
		status := *image.Status
		ready = status == "available" || status == "obsolete" || status == "deprecated"
		if status == "failed" {
			err = fmt.Errorf("[ERROR] Image went into failed state")
		}
		return ready, err
	}
	return ready, nil
}

func (client IBMCloudClient) waitForResourceDown(resourceID string, resourceType string, timeout time.Duration, state multistep.StateBag) error {
	return client.pollUntil(resourceID, resourceType, "stopped", timeout, state, client.isResourceDown)
}

func (client IBMCloudClient) isResourceDown(resourceID string, resourceType string, state multistep.StateBag) (bool, error) {
	var down bool

	var vpcService *vpcv1.VpcV1
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}
	if resourceType == "instances" {
		options := &vpcv1.GetInstanceOptions{}
		options.SetID(resourceID)
		instance, _, err := vpcService.GetInstance(options)
		if err != nil {
			err := fmt.Errorf("[ERROR] Failed retrieving resource information. Error: %s", err)
			return false, err
		}
		status := *instance.Status
		down = status == "stopped"
		return down, err
	}
	return down, nil
}

// Perfomr actions (stops, reboot, etc.) over an instance
func (client IBMCloudClient) manageInstance(resourceID string, action string, state multistep.StateBag) (string, error) {
	ui := state.Get("ui").(packer.Ui)

	var vpcService *vpcv1.VpcV1
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}

	// Construct the Instance Action object which will be decoded into json and posted to the API
	// Create Instance Action Payload
	options := &vpcv1.CreateInstanceActionOptions{}
	options.SetInstanceID(resourceID)
	options.SetType(action)
	response, _, err := vpcService.CreateInstanceAction(options)
	if err != nil {
		err := fmt.Errorf("[ERROR] Failed to perform %s action over instance. Error: %s", action, err)
		ui.Error(err.Error())
		log.Println(err.Error())
		return "", err
	}

	if response.Status == nil {
		return "", nil
	}
	return *response.Status, nil
}

func (client IBMCloudClient) retrieveResource(resourceID string, state multistep.StateBag) (*vpcv1.Instance, error) {
	ui := state.Get("ui").(packer.Ui)

	var vpcService *vpcv1.VpcV1
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}
	options := &vpcv1.GetInstanceOptions{}
	options.SetID(resourceID)
	instance, _, err := vpcService.GetInstance(options)

	if err != nil {
		err := fmt.Errorf("[ERROR] Failed retrieving resource information. Error: %s", err)
		ui.Error(err.Error())
		log.Println(err.Error())
		return nil, err
	}
	return instance, nil
}

func (client IBMCloudClient) createFloatingIP(state multistep.StateBag) (*vpcv1.FloatingIP, error) {
	ui := state.Get("ui").(packer.Ui)
	config := state.Get("config").(Config)

	var vpcService *vpcv1.VpcV1
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}

	instanceData := state.Get("instance_data").(*vpcv1.Instance)
	instanceResourceGroup := instanceData.ResourceGroup
	instanceResourceGroupID := *instanceResourceGroup.ID

	networkInterfaces := instanceData.NetworkInterfaces
	instanceNetworkInterface := networkInterfaces[0]
	networkInterfaceID := *instanceNetworkInterface.ID
	var vniId string
	if instanceData.PrimaryNetworkAttachment != nil && instanceData.PrimaryNetworkAttachment.VirtualNetworkInterface != nil && instanceData.PrimaryNetworkAttachment.VirtualNetworkInterface.ID != nil {
		vniId = *instanceData.PrimaryNetworkAttachment.VirtualNetworkInterface.ID
	}
	options := &vpcv1.CreateFloatingIPOptions{}
	prototype := &vpcv1.FloatingIPPrototype{
		Name: &config.FloatingIPName,
		Target: &vpcv1.FloatingIPTargetPrototype{
			ID: &networkInterfaceID,
		},
		ResourceGroup: &vpcv1.ResourceGroupIdentityByID{
			ID: &instanceResourceGroupID,
		},
	}
	options.FloatingIPPrototype = prototype
	floatingIP, _, err := vpcService.CreateFloatingIP(options)
	if err != nil && (vniId != "") {
		if strings.Contains(err.Error(), "target is a network attachment") {
			// retry with vniId instead of networkInterfaceID
			prototype.Target = &vpcv1.FloatingIPTargetPrototype{
				ID: &vniId,
			}
			options.FloatingIPPrototype = prototype
			floatingIP, _, err = vpcService.CreateFloatingIP(options)

			if err != nil && (vniId != "") {
				err := fmt.Errorf("[ERROR] Failed creating Floating IP Request. Error: %s", err)
				ui.Error(err.Error())
				log.Println(err.Error())
				return nil, err
			}
		} else {
			err := fmt.Errorf("[ERROR] Failed creating Floating IP Request. Error: %s", err)
			ui.Error(err.Error())
			log.Println(err.Error())
			return nil, err
		}
	}
	return floatingIP, err
}

func (client IBMCloudClient) GrabCredentials(instanceID string, state multistep.StateBag) (string, string, error) {
	ui := state.Get("ui").(packer.Ui)
	var vpcService *vpcv1.VpcV1
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}
	options := &vpcv1.GetInstanceInitializationOptions{
		ID: &instanceID,
	}
	instanceCredentials, _, err := vpcService.GetInstanceInitialization(options)
	if err != nil {
		err := fmt.Errorf("[ERROR] Failed getting instance initialization data. Error: %s", err)
		ui.Error(err.Error())
		log.Println(err.Error())
		return "", "", err
	}
	password := *instanceCredentials.Password.EncryptedPassword
	windowsPassword, err := client.DecryptPassword(password, state)
	if err != nil {
		err := fmt.Errorf("[ERROR] Failed Grabbing Instance Credentials - Unable to obtain Windows' Password. Error: %s", err)
		ui.Error(err.Error())
		log.Println(err.Error())
		return "", "", err
	}

	return "Administrator", windowsPassword, nil
}

// DecryptPassword decrypts the instance's RSA-encrypted (PKCS#1 v1.5) Windows
// password using the in-memory SSH private key. Following documentation
// https://cloud.ibm.com/docs/vpc?topic=vpc-vsi_is_connecting_windows
func (client IBMCloudClient) DecryptPassword(encryptedPwd []byte, state multistep.StateBag) (string, error) {
	ui := state.Get("ui").(packer.Ui)

	fail := func(format string, args ...interface{}) (string, error) {
		err := fmt.Errorf(format, args...)
		ui.Error(err.Error())
		log.Println(err.Error())
		return "", err
	}

	privateKeyPEM, ok := state.Get("ssh_private_key_pem").([]byte)
	if !ok || len(privateKeyPEM) == 0 {
		return fail("[ERROR] Failed decrypting the password. SSH private key not found in state")
	}
	block, _ := pem.Decode(privateKeyPEM)
	if block == nil {
		return fail("[ERROR] Failed decrypting the password. SSH private key is not valid PEM")
	}
	rsaKey, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return fail("[ERROR] Failed decrypting the password. An RSA private key is required: %s", err)
	}
	password, err := rsa.DecryptPKCS1v15(nil, rsaKey, encryptedPwd)
	if err != nil {
		return fail("[ERROR] Failed decrypting the decoded password. Error: %s", err)
	}
	return string(password), nil
}

func (client IBMCloudClient) createSSHKeyVPC(state multistep.StateBag) (*vpcv1.Key, error) {
	ui := state.Get("ui").(packer.Ui)
	config := state.Get("config").(Config)

	publicKeyBytes, ok := state.Get("ssh_public_key").([]byte)
	if !ok || len(publicKeyBytes) == 0 {
		err := fmt.Errorf("[ERROR] SSH public key not found in state")
		ui.Error(err.Error())
		log.Println(err.Error())
		return nil, err
	}

	publicKey := string(publicKeyBytes)

	options := &vpcv1.CreateKeyOptions{}
	if config.SshKeyType != "" && config.SshKeyType == "ed25519" {
		options.SetType("ed25519")
	}
	options.SetName(config.VpcSshKeyName)
	options.SetPublicKey(publicKey)
	if config.ResourceGroupID != "" {
		options.SetResourceGroup(
			&vpcv1.ResourceGroupIdentity{
				ID: &config.ResourceGroupID,
			},
		)
	}
	var vpcService *vpcv1.VpcV1
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}

	key, _, err := vpcService.CreateKey(options)
	if err != nil {
		err := fmt.Errorf("[ERROR] Error sending the HTTP request that creates the SSH Key for VPC. Error: %s", err)
		ui.Error(err.Error())
		log.Println(err.Error())
		return nil, err
	}
	return key, nil
}
func (client IBMCloudClient) getSecurityGroup(state multistep.StateBag, securityGroupData vpcv1.GetSecurityGroupOptions) (*vpcv1.SecurityGroup, error) {
	ui := state.Get("ui").(packer.Ui)

	var vpcService *vpcv1.VpcV1
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}

	securityGroup, _, err := vpcService.GetSecurityGroup(&securityGroupData)
	if err != nil {
		err := fmt.Errorf("[ERROR] Error getting the Security Group. Error: %s", err)
		ui.Error(err.Error())
		log.Println(err.Error())
		return nil, err
	}
	return securityGroup, nil
}
func (client IBMCloudClient) createSecurityGroup(state multistep.StateBag, securityGroupData vpcv1.CreateSecurityGroupOptions) (*vpcv1.SecurityGroup, error) {
	ui := state.Get("ui").(packer.Ui)

	var vpcService *vpcv1.VpcV1
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}

	securityGroup, _, err := vpcService.CreateSecurityGroup(&securityGroupData)
	if err != nil {
		err := fmt.Errorf("[ERROR] Error creating the Security Group. Error: %s", err)
		ui.Error(err.Error())
		log.Println(err.Error())
		return nil, err
	}
	return securityGroup, nil
}

func (client IBMCloudClient) createRule(rule vpcv1.CreateSecurityGroupRuleOptions, state multistep.StateBag) (*vpcv1.SecurityGroupRuleSecurityGroupRuleProtocolTcpudp, error) {
	ui := state.Get("ui").(packer.Ui)

	var vpcService *vpcv1.VpcV1
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}

	securityGroupRuleIntf, _, err := vpcService.CreateSecurityGroupRule(&rule)
	if err != nil {
		err := fmt.Errorf("[ERROR] Error sending the HTTP request that creates a Security Group's rule. Error: %s", err)
		ui.Error(err.Error())
		log.Println(err.Error())
		return nil, err
	}
	securityGroupRule, ok := securityGroupRuleIntf.(*vpcv1.SecurityGroupRuleSecurityGroupRuleProtocolTcpudp)
	if !ok || securityGroupRule == nil {
		err := fmt.Errorf("[ERROR] unexpected type returned for security group rule: %T", securityGroupRuleIntf)
		ui.Error(err.Error())
		log.Println(err.Error())
		return nil, err
	}
	return securityGroupRule, nil
}

func (client IBMCloudClient) addNetworkInterfaceToSecurityGroup(securityGroupID string, networkInterfaceID string, vniId string, state multistep.StateBag) (*vpcv1.SecurityGroupTargetReference, error) {
	ui := state.Get("ui").(packer.Ui)
	var vpcService *vpcv1.VpcV1
	var securityGroupTargetReferenceIntf vpcv1.SecurityGroupTargetReferenceIntf
	var vnierr, err error
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}
	options := vpcService.NewCreateSecurityGroupTargetBindingOptions(
		securityGroupID,
		networkInterfaceID,
	)
	securityGroupTargetReferenceIntf, _, err = vpcService.CreateSecurityGroupTargetBinding(options)
	if err != nil {
		if strings.Contains(err.Error(), "cannot be a network attachment") && vniId != "" {
			// retry with vniId instead of networkInterfaceID
			vnioptions := vpcService.NewCreateSecurityGroupTargetBindingOptions(
				securityGroupID,
				vniId,
			)
			securityGroupTargetReferenceIntf, _, vnierr = vpcService.CreateSecurityGroupTargetBinding(vnioptions)
			if vnierr != nil {
				vnierr := fmt.Errorf("[ERROR] Error sending the HTTP request that Add the VSI's VNI to the Security Group. Error: %s", err)
				ui.Error(vnierr.Error())
				log.Println(vnierr.Error())
				return nil, vnierr
			}
		} else {
			err := fmt.Errorf("[ERROR] Error sending the HTTP request that Add the VSI's network interface to the Security Group. Error: %s", err)
			ui.Error(err.Error())
			log.Println(err.Error())
			return nil, err
		}
	}
	securityGroupTargetReference, ok := securityGroupTargetReferenceIntf.(*vpcv1.SecurityGroupTargetReference)
	if !ok || securityGroupTargetReference == nil {
		err := fmt.Errorf("[ERROR] unexpected type returned for security group target reference: %T", securityGroupTargetReferenceIntf)
		ui.Error(err.Error())
		log.Println(err.Error())
		return nil, err
	}
	return securityGroupTargetReference, nil
}
