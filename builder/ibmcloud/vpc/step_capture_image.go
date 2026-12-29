package vpc

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"time"

	globaltaggingv1 "github.com/IBM/platform-services-go-sdk/globaltaggingv1"
	"github.com/IBM/vpc-go-sdk/vpcv1"
	"github.com/go-openapi/strfmt"
	"github.com/hashicorp/packer-plugin-sdk/multistep"
	"github.com/hashicorp/packer-plugin-sdk/packer"
)

type stepCaptureImage struct{}

func (s *stepCaptureImage) Run(_ context.Context, state multistep.StateBag) multistep.StepAction {
	client := state.Get("client").(*IBMCloudClient)
	config := state.Get("config").(Config)
	ui := state.Get("ui").(packer.Ui)

	var vpcService *vpcv1.VpcV1
	if state.Get("vpcService") != nil {
		vpcService = state.Get("vpcService").(*vpcv1.VpcV1)
	}

	instanceData := state.Get("instance_data").(*vpcv1.Instance)
	instanceID := *instanceData.ID

	ui.Say(fmt.Sprintf("Stopping instance ID: %s ...", instanceID))
	status, err := client.manageInstance(instanceID, "stop", state)
	if err != nil {
		err := fmt.Errorf("[ERROR] Error stopping the instance: %s", err)
		state.Put("error", err)
		ui.Error(err.Error())
		// log.Fatalf(err.Error())
		return multistep.ActionHalt
	}

	if status != "stopped" {
		err := client.waitForResourceDown(instanceID, "instances", config.StateTimeout, state)
		if err != nil {
			err := fmt.Errorf("[ERROR] Error stopping the instance: %s", err)
			state.Put("error", err)
			ui.Error(err.Error())
			// log.Fatalf(err.Error())
			return multistep.ActionHalt
		}
	}
	ui.Say("Instance successfully stopped!")

	ui.Say(fmt.Sprintf("Creating an Image from instance ID: %s ...", instanceID))
	bootVolumeAttachment := instanceData.BootVolumeAttachment
	bootVolume := bootVolumeAttachment.Volume
	bootVolumeId := *bootVolume.ID
	validName := regexp.MustCompile(`[^a-z0-9\-]+`)

	config.ImageName = validName.ReplaceAllString(config.ImageName, "")

	options := &vpcv1.CreateImageOptions{}
	imagePrototype := &vpcv1.ImagePrototypeImageBySourceVolume{
		Name: &config.ImageName,
		SourceVolume: &vpcv1.VolumeIdentityByID{
			ID: &bootVolumeId,
		},
	}

	// Lifecycle dates were validated as RFC 3339 in Config.Prepare.
	if config.ImageDeprecationAt != "" {
		t, _ := time.Parse(time.RFC3339, config.ImageDeprecationAt)
		dt := strfmt.DateTime(t)
		imagePrototype.DeprecationAt = &dt
	}
	if config.ImageObsolescenceAt != "" {
		t, _ := time.Parse(time.RFC3339, config.ImageObsolescenceAt)
		dt := strfmt.DateTime(t)
		imagePrototype.ObsolescenceAt = &dt
	}

	// Encryption key to create an encrypted image
	if config.EncryptionKeyCRN != "" {
		imagePrototype.EncryptionKey = &vpcv1.EncryptionKeyIdentity{
			CRN: &config.EncryptionKeyCRN,
		}
	}
	if config.ResourceGroupID != "" {
		imagePrototype.ResourceGroup = &vpcv1.ResourceGroupIdentityByID{
			ID: &config.ResourceGroupID,
		}
	} else if config.ResourceGroupName != "" {
		derivedResourceGroupId := state.Get("derived_resource_group_id")
		if derivedResourceGroupId != nil && derivedResourceGroupId.(string) != "" {
			derivedResourceGroupIdStr := derivedResourceGroupId.(string)
			imagePrototype.ResourceGroup = &vpcv1.ResourceGroupIdentityByID{
				ID: &derivedResourceGroupIdStr,
			}
		}
	}

	options.SetImagePrototype(imagePrototype)

	imageData, _, err := vpcService.CreateImage(options)

	if err != nil {
		err := fmt.Errorf("[ERROR] Error sending the HTTP request that creates the image. Error: %s", err)
		// Record the error under the "error" state-bag key (the convention the
		// other halting steps here follow) so the builder's Run surfaces this
		// specific CreateImage failure via buildResultError, instead of the
		// generic "no image_id" fallback.
		state.Put("error", err)
		ui.Error(err.Error())
		log.Println(err.Error())
		return multistep.ActionHalt
	}

	imageId := *imageData.ID

	state.Put("image_id", imageId)
	if err := writeTrackedResources(state); err != nil {
		err := fmt.Errorf("[ERROR] Error writing tracked resources file: %s", err)
		state.Put("error", err)
		ui.Error(err.Error())
		return multistep.ActionHalt
	}

	ui.Say("Image Successfully created!")
	ui.Say(fmt.Sprintf("Image's Name: %s", config.ImageName))
	ui.Say(fmt.Sprintf("Image's ID: %s", imageId))

	if len(config.ImageTags) > 0 {

		optGlbTag := globaltaggingv1.GlobalTaggingV1Options{
			Authenticator: vpcService.Service.Options.Authenticator,
		}
		if config.GhostEndpoint != "" {
			optGlbTag.URL = config.GhostEndpoint
		}
		serviceClientOptions, errOpt := globaltaggingv1.NewGlobalTaggingV1(&optGlbTag)
		if errOpt != nil {
			err := fmt.Errorf("[ERROR] Error creating global tagging client: %s", errOpt)
			state.Put("error", err)
			ui.Error(err.Error())
			return multistep.ActionHalt
		}
		if config.XRequestID != "" || config.XCorrelationID != "" {
			serviceClientOptions.SetDefaultHeaders(requestIDHeaders(config.XRequestID, config.XCorrelationID))
		}

		var tagType = new(string)
		*tagType = "user"
		resources := []globaltaggingv1.Resource{}
		r := globaltaggingv1.Resource{ResourceID: imageData.CRN, ResourceType: nil}
		resources = append(resources, r)
		AttachTagOptions := &globaltaggingv1.AttachTagOptions{}
		AttachTagOptions.Resources = resources
		AttachTagOptions.TagNames = config.ImageTags
		AttachTagOptions.TagType = tagType

		_, resp, err := serviceClientOptions.AttachTag(AttachTagOptions)
		if err != nil {
			// Tags were explicitly requested, so a tagging failure is a build
			// failure: halt (like the tagging-client failure above) rather than
			// returning the image as a successful artifact. (The image already
			// exists at this point and is not deleted on halt; see the orphaned-image
			// note in Cleanup.)
			err := fmt.Errorf("[ERROR] Error attaching tags %v : %s\n%s", config.ImageTags, err, resp)
			state.Put("error", err)
			ui.Error(err.Error())
			return multistep.ActionHalt
		}
	}

	return multistep.ActionContinue
}

func (s *stepCaptureImage) Cleanup(state multistep.StateBag) {
	// Note: this does not delete the captured image. If the build halts after
	// CreateImage succeeds (e.g. tag attachment or the AVAILABLE wait fails), the
	// image is left in the account and must be removed manually.
	ui := state.Get("ui").(packer.Ui)
	ui.Say("")
	ui.Say("****************************************************************************")
	ui.Say("* Cleaning Up all temporary infrastructure created during packer execution *")
	ui.Say("****************************************************************************")
	ui.Say("")
}

// stepWaitforImage polls until the newly created image reaches AVAILABLE status.
type stepWaitforImage struct{}

func (s *stepWaitforImage) Run(_ context.Context, state multistep.StateBag) multistep.StepAction {
	client := state.Get("client").(*IBMCloudClient)
	config := state.Get("config").(Config)
	ui := state.Get("ui").(packer.Ui)

	imageId := state.Get("image_id").(string)

	ui.Say("Waiting for the Image to become AVAILABLE...")
	if err := client.waitForResourceReady(imageId, "images", config.StateTimeout, state); err != nil {
		err := fmt.Errorf("[ERROR] Error waiting for the Image to become AVAILABLE: %s", err)
		state.Put("error", err)
		ui.Error(err.Error())
		// log.Fatalf(err.Error())
		return multistep.ActionHalt
	}
	ui.Say("Image is now AVAILABLE!")
	return multistep.ActionContinue
}

func (s *stepWaitforImage) Cleanup(state multistep.StateBag) {}
