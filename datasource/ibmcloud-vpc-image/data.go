//go:generate packer-sdc mapstructure-to-hcl2 -type Config,DatasourceOutput

// Package vpcimage implements the ibmcloud-vpc-image data source, which looks
// up an IBM Cloud VPC image by name, operating system, status, visibility and
// tags and returns the newest match.
package vpcimage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	globaltaggingv1 "github.com/IBM/platform-services-go-sdk/globaltaggingv1"
	"github.com/IBM/vpc-go-sdk/vpcv1"
	"github.com/hashicorp/hcl/v2/hcldec"
	"github.com/hashicorp/packer-plugin-sdk/multistep"
	packersdk "github.com/hashicorp/packer-plugin-sdk/packer"
	"github.com/hashicorp/packer-plugin-sdk/template/config"
	"github.com/zclconf/go-cty/cty"

	"packer-plugin-ibmcloud/builder/ibmcloud/vpc"
)

const imagePageLimit = 100

// Config is the configuration of the ibmcloud-vpc-image data source.
type Config struct {
	// Exactly one of api_key or iam_service_api_key must be set. They behave
	// as they do in the ibmcloud-vpc builder.
	IBMApiKey        string `mapstructure:"api_key"`
	IAMServiceAPIKey string `mapstructure:"iam_service_api_key"`
	DesiredIAMID     string `mapstructure:"desired_iam_id"`
	Region           string `mapstructure:"region"`
	Endpoint         string `mapstructure:"vpc_endpoint_url"`
	IAMEndpoint      string `mapstructure:"iam_url"`
	GhostEndpoint    string `mapstructure:"ghost_endpoint_url"`

	// Exact image name.
	Name string `mapstructure:"name"`
	// Regular expression (RE2) that the image name must match.
	NameRegex string `mapstructure:"name_regex"`
	// Operating system name of the image, for example "ubuntu-24-04-amd64".
	OperatingSystem string `mapstructure:"operating_system"`
	// Image status. Defaults to "available".
	Status string `mapstructure:"status"`
	// Image visibility: "private" or "public". Any if unset.
	Visibility string `mapstructure:"visibility"`
	// Only consider images in this resource group.
	ResourceGroupID string `mapstructure:"resource_group_id"`
	// Only consider images that have all of these user tags.
	Tags []string `mapstructure:"tags"`
	// When more than one image matches, return the newest instead of failing.
	MostRecent bool `mapstructure:"most_recent"`

	nameRegex *regexp.Regexp
}

// DatasourceOutput is what the data source exposes to the template.
type DatasourceOutput struct {
	// The image ID.
	ID string `mapstructure:"id"`
	// The image name.
	Name string `mapstructure:"name"`
	// The image CRN.
	CRN string `mapstructure:"crn"`
	// The image status.
	Status string `mapstructure:"status"`
	// The image visibility.
	Visibility string `mapstructure:"visibility"`
	// The operating system name of the image.
	OperatingSystem string `mapstructure:"operating_system"`
	// The resource group ID of the image.
	ResourceGroupID string `mapstructure:"resource_group_id"`
	// The creation time of the image, in RFC 3339 format.
	CreatedAt string `mapstructure:"created_at"`
}

// Datasource implements packersdk.Datasource.
type Datasource struct {
	config Config
}

var validStatuses = []string{
	vpcv1.ImageStatusAvailableConst,
	vpcv1.ImageStatusDeprecatedConst,
	vpcv1.ImageStatusObsoleteConst,
	vpcv1.ImageStatusPartiallyAvailableConst,
	vpcv1.ImageStatusPendingConst,
	vpcv1.ImageStatusUnusableConst,
	vpcv1.ImageStatusFailedConst,
	vpcv1.ImageStatusDeletingConst,
}

func (d *Datasource) ConfigSpec() hcldec.ObjectSpec {
	return d.config.FlatMapstructure().HCL2Spec()
}

func (d *Datasource) OutputSpec() hcldec.ObjectSpec {
	return (&DatasourceOutput{}).FlatMapstructure().HCL2Spec()
}

func (d *Datasource) Configure(raws ...interface{}) error {
	if err := config.Decode(&d.config, &config.DecodeOpts{
		PluginType: "ibmcloud-vpc-image",
	}, raws...); err != nil {
		return err
	}

	c := &d.config
	var errs *packersdk.MultiError

	switch {
	case c.IBMApiKey != "" && c.IAMServiceAPIKey != "":
		errs = packersdk.MultiErrorAppend(errs, errors.New("api_key and iam_service_api_key are mutually exclusive; specify only one"))
	case c.IBMApiKey == "" && c.IAMServiceAPIKey == "":
		errs = packersdk.MultiErrorAppend(errs, errors.New("one of api_key or iam_service_api_key must be specified"))
	}
	if c.IAMServiceAPIKey != "" && c.DesiredIAMID == "" {
		errs = packersdk.MultiErrorAppend(errs, errors.New("desired_iam_id is required when iam_service_api_key is set"))
	}
	if c.DesiredIAMID != "" && c.IAMServiceAPIKey == "" {
		errs = packersdk.MultiErrorAppend(errs, errors.New("desired_iam_id requires iam_service_api_key to be set"))
	}
	if c.Region == "" {
		errs = packersdk.MultiErrorAppend(errs, errors.New("a region must be specified"))
	}

	if c.Status == "" {
		c.Status = vpcv1.ImageStatusAvailableConst
	}
	if !slices.Contains(validStatuses, c.Status) {
		errs = packersdk.MultiErrorAppend(errs, fmt.Errorf("status must be one of %s", strings.Join(validStatuses, ", ")))
	}
	if c.Visibility != "" && c.Visibility != vpcv1.ListImagesOptionsVisibilityPrivateConst && c.Visibility != vpcv1.ListImagesOptionsVisibilityPublicConst {
		errs = packersdk.MultiErrorAppend(errs, errors.New("visibility must be private or public"))
	}
	if c.NameRegex != "" {
		re, err := regexp.Compile(c.NameRegex)
		if err != nil {
			errs = packersdk.MultiErrorAppend(errs, fmt.Errorf("name_regex is not a valid regular expression: %w", err))
		}
		c.nameRegex = re
	}
	for _, tag := range c.Tags {
		if tag == "" {
			errs = packersdk.MultiErrorAppend(errs, errors.New("tags must not contain an empty value"))
			break
		}
	}

	// Same precedence as the builder: template value, then environment, then default.
	if c.IAMEndpoint == "" {
		if v := os.Getenv("IC_IAM_URL"); v != "" {
			c.IAMEndpoint = v
		} else {
			c.IAMEndpoint = "https://iam.cloud.ibm.com"
		}
	}
	if c.Endpoint == "" {
		if v := os.Getenv("IC_VPC_URL"); v != "" {
			c.Endpoint = v
		} else if c.Region != "" {
			c.Endpoint = "https://" + c.Region + ".iaas.cloud.ibm.com/v1/"
		}
	}
	if c.GhostEndpoint == "" {
		c.GhostEndpoint = os.Getenv("IC_GHOST_URL")
	}

	if errs != nil && len(errs.Errors) > 0 {
		return errs
	}
	return nil
}

func (d *Datasource) Execute() (cty.Value, error) {
	c := d.config

	vpcService, err := newVPCService(c)
	if err != nil {
		return cty.NullVal(cty.DynamicPseudoType), err
	}

	images, err := listImages(vpcService, c)
	if err != nil {
		return cty.NullVal(cty.DynamicPseudoType), err
	}

	candidates := filterImages(images, c)

	var listTags tagLister
	if len(c.Tags) > 0 {
		listTags, err = newTagLister(vpcService, c)
		if err != nil {
			return cty.NullVal(cty.DynamicPseudoType), err
		}
	}

	image, err := selectImage(candidates, c, listTags)
	if err != nil {
		return cty.NullVal(cty.DynamicPseudoType), err
	}
	return outputValue(image), nil
}

// newVPCService reuses the builder's step so that authentication, endpoints,
// retries and service ID support behave the same as in the builder.
func newVPCService(c Config) (*vpcv1.VpcV1, error) {
	state := new(multistep.BasicStateBag)
	state.Put("config", vpc.Config{
		IBMApiKey:        c.IBMApiKey,
		IAMServiceAPIKey: c.IAMServiceAPIKey,
		DesiredIAMID:     c.DesiredIAMID,
		Region:           c.Region,
		Endpoint:         c.Endpoint,
		IAMEndpoint:      c.IAMEndpoint,
	})
	state.Put("ui", &packersdk.BasicUi{Writer: io.Discard, ErrorWriter: io.Discard})

	if action := new(vpc.StepCreateVPCServiceInstance).Run(context.Background(), state); action == multistep.ActionHalt {
		if err, ok := state.Get("error").(error); ok && err != nil {
			return nil, err
		}
		return nil, errors.New("failed to create the VPC client")
	}
	return state.Get("vpcService").(*vpcv1.VpcV1), nil
}

func listImages(vpcService *vpcv1.VpcV1, c Config) ([]vpcv1.Image, error) {
	options := &vpcv1.ListImagesOptions{
		Status: []string{c.Status},
	}
	options.SetLimit(imagePageLimit)
	if c.Name != "" {
		options.Name = &c.Name
	}
	if c.Visibility != "" {
		options.Visibility = &c.Visibility
	}
	if c.ResourceGroupID != "" {
		options.ResourceGroupID = &c.ResourceGroupID
	}

	var images []vpcv1.Image
	for {
		page, _, err := vpcService.ListImages(options)
		if err != nil {
			return nil, fmt.Errorf("error listing images: %w", err)
		}
		images = append(images, page.Images...)

		next, err := page.GetNextStart()
		if err != nil {
			return nil, fmt.Errorf("error reading the next image page: %w", err)
		}
		if next == nil {
			return images, nil
		}
		options.SetStart(*next)
	}
}

// filterImages applies the filters the VPC API cannot apply itself.
func filterImages(images []vpcv1.Image, c Config) []vpcv1.Image {
	var out []vpcv1.Image
	for _, img := range images {
		if c.nameRegex != nil && !c.nameRegex.MatchString(str(img.Name)) {
			continue
		}
		if c.OperatingSystem != "" && (img.OperatingSystem == nil || str(img.OperatingSystem.Name) != c.OperatingSystem) {
			continue
		}
		out = append(out, img)
	}
	return out
}

// tagLister returns the user tags attached to a resource CRN.
type tagLister func(crn string) ([]string, error)

func newTagLister(vpcService *vpcv1.VpcV1, c Config) (tagLister, error) {
	options := &globaltaggingv1.GlobalTaggingV1Options{
		Authenticator: vpcService.Service.Options.Authenticator,
	}
	if c.GhostEndpoint != "" {
		options.URL = c.GhostEndpoint
	}
	client, err := globaltaggingv1.NewGlobalTaggingV1(options)
	if err != nil {
		return nil, fmt.Errorf("error creating global tagging client: %w", err)
	}
	return func(crn string) ([]string, error) {
		tagList, _, err := client.ListTags(&globaltaggingv1.ListTagsOptions{
			AttachedTo: &crn,
			Providers:  []string{globaltaggingv1.ListTagsOptionsProvidersGhostConst},
			TagType:    &[]string{globaltaggingv1.ListTagsOptionsTagTypeUserConst}[0],
			Limit:      &[]int64{1000}[0],
		})
		if err != nil {
			return nil, fmt.Errorf("error listing tags of %s: %w", crn, err)
		}
		var names []string
		for _, tag := range tagList.Items {
			names = append(names, str(tag.Name))
		}
		return names, nil
	}, nil
}

func hasAllTags(have, want []string) bool {
	for _, w := range want {
		if !slices.ContainsFunc(have, func(h string) bool { return strings.EqualFold(h, w) }) {
			return false
		}
	}
	return true
}

// selectImage returns the single image the data source resolves to. Candidates
// are examined newest first, and tags are checked last because each check is
// an API call.
func selectImage(candidates []vpcv1.Image, c Config, listTags tagLister) (*vpcv1.Image, error) {
	sort.SliceStable(candidates, func(i, j int) bool {
		ti, tj := createdAt(candidates[i]), createdAt(candidates[j])
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return str(candidates[i].ID) < str(candidates[j].ID)
	})

	var matches []vpcv1.Image
	for _, img := range candidates {
		if len(c.Tags) > 0 {
			have, err := listTags(str(img.CRN))
			if err != nil {
				return nil, err
			}
			if !hasAllTags(have, c.Tags) {
				continue
			}
		}
		matches = append(matches, img)
		if c.MostRecent || len(matches) > 1 {
			break
		}
	}

	switch {
	case len(matches) == 0:
		return nil, errors.New("no image matches the given filters")
	case len(matches) > 1:
		return nil, fmt.Errorf("more than one image matches the given filters (for example %s and %s); narrow the filters or set most_recent = true",
			str(matches[0].ID), str(matches[1].ID))
	}
	return &matches[0], nil
}

func outputValue(img *vpcv1.Image) cty.Value {
	osName, resourceGroupID, created := "", "", ""
	if img.OperatingSystem != nil {
		osName = str(img.OperatingSystem.Name)
	}
	if img.ResourceGroup != nil {
		resourceGroupID = str(img.ResourceGroup.ID)
	}
	if img.CreatedAt != nil {
		created = createdAt(*img).Format(time.RFC3339)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"id":                cty.StringVal(str(img.ID)),
		"name":              cty.StringVal(str(img.Name)),
		"crn":               cty.StringVal(str(img.CRN)),
		"status":            cty.StringVal(str(img.Status)),
		"visibility":        cty.StringVal(str(img.Visibility)),
		"operating_system":  cty.StringVal(osName),
		"resource_group_id": cty.StringVal(resourceGroupID),
		"created_at":        cty.StringVal(created),
	})
}

func createdAt(img vpcv1.Image) time.Time {
	if img.CreatedAt == nil {
		return time.Time{}
	}
	return time.Time(*img.CreatedAt)
}

func str(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
