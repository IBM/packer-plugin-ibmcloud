package vpc

import (
	"strings"
	"testing"
	"time"

	"github.com/IBM/vpc-go-sdk/vpcv1"
)

// otherwise-valid config so Prepare surfaces only the boot-volume checks.
func validVPCConfig() *Config {
	c := &Config{}
	c.Comm.Type = "ssh"
	c.IBMApiKey = "test-api-key"
	c.Region = "us-east"
	c.SubnetID = "0717-test-subnet"
	c.VSIBaseImageID = "r014-test-image"
	c.VSIProfile = "bz2-4x16"
	c.VSIBootCapacity = 100
	return c
}

func TestPrepareBootVolumeCapacity(t *testing.T) {
	const wantMsg = "boot capacity out of bound"

	cases := []struct {
		name       string
		capacity   int
		wantReject bool
	}{
		{"zero uses image default", 0, false},
		{"minimum 10", 10, false},
		{"just below minimum", 9, true},
		{"mid range", 50, false},
		{"sdp range above old limit", 1000, false},
		{"maximum 32000", 32000, false},
		{"just above maximum", 32001, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.VSIBootCapacity = tc.capacity

			_, err := c.Prepare()

			rejected := err != nil && strings.Contains(err.Error(), wantMsg)
			if rejected != tc.wantReject {
				t.Errorf("VSIBootCapacity=%d: boot-capacity rejected=%v, want %v (err=%v)",
					tc.capacity, rejected, tc.wantReject, err)
			}
		})
	}
}

func TestPrepareBootVolumeProfile(t *testing.T) {
	const wantMsg = "vsi_boot_vol_profile must be one of"

	cases := []struct {
		name       string
		profile    string
		wantReject bool
	}{
		{"empty uses default", "", false},
		{"general-purpose", "general-purpose", false},
		{"5iops-tier", "5iops-tier", false},
		{"10iops-tier", "10iops-tier", false},
		{"sdp", "sdp", false},
		{"custom", "custom", false},
		{"unknown profile", "platinum-tier", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.VSIBootProfile = tc.profile
			_, err := c.Prepare()
			rejected := err != nil && strings.Contains(err.Error(), wantMsg)
			if rejected != tc.wantReject {
				t.Errorf("profile=%q rejected=%v, want %v (err=%v)", tc.profile, rejected, tc.wantReject, err)
			}
		})
	}
}

func TestPrepareBootVolumeIopsBandwidth(t *testing.T) {
	// iops is honored by custom and sdp; bandwidth only by sdp.
	const iopsMsg = "vsi_boot_vol_iops requires vsi_boot_vol_profile to be 'custom' or 'sdp'"
	const bandwidthMsg = "vsi_boot_vol_bandwidth requires vsi_boot_vol_profile to be 'sdp'"

	cases := []struct {
		name      string
		profile   string
		iops      int
		bandwidth int
		wantMsg   string // empty => must be accepted
	}{
		{"iops with sdp", "sdp", 10000, 0, ""},
		{"bandwidth with sdp", "sdp", 0, 4000, ""},
		{"iops with custom", "custom", 5000, 0, ""},
		{"bandwidth with custom", "custom", 0, 4000, bandwidthMsg},
		{"none set", "general-purpose", 0, 0, ""},
		{"iops without a profile", "", 5000, 0, iopsMsg},
		{"iops with a tiered profile", "general-purpose", 5000, 0, iopsMsg},
		{"bandwidth with a tiered profile", "10iops-tier", 0, 2000, bandwidthMsg},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.VSIBootProfile = tc.profile
			c.VSIBootIops = tc.iops
			c.VSIBootBandwidth = tc.bandwidth
			_, err := c.Prepare()
			rejected := err != nil && tc.wantMsg != "" && strings.Contains(err.Error(), tc.wantMsg)
			if rejected != (tc.wantMsg != "") {
				t.Errorf("profile=%q iops=%d bandwidth=%d rejected=%v, want %q (err=%v)",
					tc.profile, tc.iops, tc.bandwidth, rejected, tc.wantMsg, err)
			}
		})
	}
}

func TestPrepareBootVolumeRequiresCapacity(t *testing.T) {
	const wantMsg = "require vsi_boot_vol_capacity to be set"

	cases := []struct {
		name       string
		profile    string
		iops       int
		bandwidth  int
		capacity   int
		snapshot   bool // use the create-from-snapshot path instead of by-image
		wantReject bool
	}{
		{"profile without capacity", "sdp", 0, 0, 0, false, true},
		{"iops without capacity", "sdp", 10000, 0, 0, false, true},
		{"bandwidth without capacity", "sdp", 0, 4000, 0, false, true},
		{"profile with capacity", "sdp", 0, 0, 100, false, false},
		{"nothing set, no capacity", "", 0, 0, 0, false, false},
		// Snapshot path: capacity is optional (the restored volume inherits the
		// snapshot's size), so a profile/iops/bandwidth without capacity is allowed.
		{"snapshot profile without capacity", "sdp", 0, 0, 0, true, false},
		{"snapshot iops without capacity", "sdp", 10000, 0, 0, true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			if tc.snapshot {
				c.VSIBaseImageID = ""
				c.VSIBootSnapshotID = "r006-test-snapshot"
			}
			c.VSIBootCapacity = tc.capacity
			c.VSIBootProfile = tc.profile
			c.VSIBootIops = tc.iops
			c.VSIBootBandwidth = tc.bandwidth
			_, err := c.Prepare()
			rejected := err != nil && strings.Contains(err.Error(), wantMsg)
			if rejected != tc.wantReject {
				t.Errorf("profile=%q iops=%d bandwidth=%d capacity=%d snapshot=%v rejected=%v, want %v (err=%v)",
					tc.profile, tc.iops, tc.bandwidth, tc.capacity, tc.snapshot, rejected, tc.wantReject, err)
			}
		})
	}
}

// Attaching an existing volume by ID must reject any boot-volume tuning fields,
// since the by-ID create path ignores them — accepting them would silently drop
// the user's settings.
func TestPrepareBootVolumeByIDRejectsTuning(t *testing.T) {
	const wantMsg = "cannot be combined with vsi_boot_volume_id"

	cases := []struct {
		name       string
		profile    string
		iops       int
		bandwidth  int
		capacity   int
		wantReject bool
	}{
		{"profile", "sdp", 0, 0, 0, true},
		{"iops", "", 10000, 0, 0, true},
		{"bandwidth", "", 0, 4000, 0, true},
		{"capacity", "", 0, 0, 100, true},
		{"nothing extra", "", 0, 0, 0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			// Switch to the by-ID path (mutually exclusive with the base image).
			c.VSIBaseImageID = ""
			c.VSIBootVolumeID = "r006-test-volume"
			c.VSIBootCapacity = tc.capacity
			c.VSIBootProfile = tc.profile
			c.VSIBootIops = tc.iops
			c.VSIBootBandwidth = tc.bandwidth
			_, err := c.Prepare()
			rejected := err != nil && strings.Contains(err.Error(), wantMsg)
			if rejected != tc.wantReject {
				t.Errorf("profile=%q iops=%d bandwidth=%d capacity=%d rejected=%v, want %v (err=%v)",
					tc.profile, tc.iops, tc.bandwidth, tc.capacity, rejected, tc.wantReject, err)
			}
		})
	}
}

func TestPrepareBootVolumeNegative(t *testing.T) {
	const wantMsg = "must not be negative"

	cases := []struct {
		name       string
		iops       int
		bandwidth  int
		wantReject bool
	}{
		{"negative iops", -1, 0, true},
		{"negative bandwidth", 0, -1, true},
		{"positive values", 10000, 4000, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.VSIBootProfile = "sdp"
			c.VSIBootIops = tc.iops
			c.VSIBootBandwidth = tc.bandwidth
			_, err := c.Prepare()
			rejected := err != nil && strings.Contains(err.Error(), wantMsg)
			if rejected != tc.wantReject {
				t.Errorf("iops=%d bandwidth=%d rejected=%v, want %v (err=%v)",
					tc.iops, tc.bandwidth, rejected, tc.wantReject, err)
			}
		})
	}
}

func TestBootVolumePrototype(t *testing.T) {
	t.Run("default profile, no iops or bandwidth", func(t *testing.T) {
		vol := bootVolumePrototype(&Config{VSIBootCapacity: 100})
		if got := *vol.Profile.(*vpcv1.VolumeProfileIdentity).Name; got != "general-purpose" {
			t.Errorf("profile = %q, want general-purpose", got)
		}
		if got := *vol.Capacity; got != 100 {
			t.Errorf("capacity = %d, want 100", got)
		}
		if vol.Iops != nil {
			t.Errorf("Iops = %d, want nil (unset)", *vol.Iops)
		}
		if vol.Bandwidth != nil {
			t.Errorf("Bandwidth = %d, want nil (unset)", *vol.Bandwidth)
		}
	})

	// iops and bandwidth are set from two independent blocks, so verify each is
	// honored on its own (guards against a copy-paste bug coupling the two).
	t.Run("custom profile with iops only", func(t *testing.T) {
		vol := bootVolumePrototype(&Config{
			VSIBootCapacity: 100,
			VSIBootProfile:  "custom",
			VSIBootIops:     5000,
		})
		if got := *vol.Profile.(*vpcv1.VolumeProfileIdentity).Name; got != "custom" {
			t.Errorf("profile = %q, want custom", got)
		}
		if vol.Iops == nil || *vol.Iops != 5000 {
			t.Errorf("Iops = %v, want 5000", vol.Iops)
		}
		if vol.Bandwidth != nil {
			t.Errorf("Bandwidth = %d, want nil (unset)", *vol.Bandwidth)
		}
	})

	t.Run("sdp profile with bandwidth only", func(t *testing.T) {
		vol := bootVolumePrototype(&Config{
			VSIBootCapacity:  100,
			VSIBootProfile:   "sdp",
			VSIBootBandwidth: 4000,
		})
		if vol.Bandwidth == nil || *vol.Bandwidth != 4000 {
			t.Errorf("Bandwidth = %v, want 4000", vol.Bandwidth)
		}
		if vol.Iops != nil {
			t.Errorf("Iops = %d, want nil (unset)", *vol.Iops)
		}
	})

	t.Run("sdp profile with iops and bandwidth", func(t *testing.T) {
		vol := bootVolumePrototype(&Config{
			VSIBootCapacity:  50,
			VSIBootProfile:   "sdp",
			VSIBootIops:      10000,
			VSIBootBandwidth: 4000,
		})
		if got := *vol.Profile.(*vpcv1.VolumeProfileIdentity).Name; got != "sdp" {
			t.Errorf("profile = %q, want sdp", got)
		}
		if vol.Iops == nil || *vol.Iops != 10000 {
			t.Errorf("Iops = %v, want 10000", vol.Iops)
		}
		if vol.Bandwidth == nil || *vol.Bandwidth != 4000 {
			t.Errorf("Bandwidth = %v, want 4000", vol.Bandwidth)
		}
	})
}

func TestSnapshotBootVolumePrototype(t *testing.T) {
	snap := &vpcv1.SnapshotIdentity{ID: &[]string{"r006-snap"}[0]}

	t.Run("defaults: profile general-purpose, capacity inherited from snapshot", func(t *testing.T) {
		vol := snapshotBootVolumePrototype(&Config{}, snap)
		if got := *vol.Profile.(*vpcv1.VolumeProfileIdentity).Name; got != "general-purpose" {
			t.Errorf("profile = %q, want general-purpose", got)
		}
		// Capacity unset means the restored volume inherits the snapshot's size.
		if vol.Capacity != nil {
			t.Errorf("Capacity = %d, want nil (inherit from snapshot)", *vol.Capacity)
		}
		if vol.Iops != nil {
			t.Errorf("Iops = %d, want nil (unset)", *vol.Iops)
		}
		if vol.Bandwidth != nil {
			t.Errorf("Bandwidth = %d, want nil (unset)", *vol.Bandwidth)
		}
	})

	t.Run("sdp profile with capacity, iops and bandwidth", func(t *testing.T) {
		vol := snapshotBootVolumePrototype(&Config{
			VSIBootCapacity:  120,
			VSIBootProfile:   "sdp",
			VSIBootIops:      10000,
			VSIBootBandwidth: 4000,
		}, snap)
		if got := *vol.Profile.(*vpcv1.VolumeProfileIdentity).Name; got != "sdp" {
			t.Errorf("profile = %q, want sdp", got)
		}
		if vol.Capacity == nil || *vol.Capacity != 120 {
			t.Errorf("Capacity = %v, want 120", vol.Capacity)
		}
		if vol.Iops == nil || *vol.Iops != 10000 {
			t.Errorf("Iops = %v, want 10000", vol.Iops)
		}
		if vol.Bandwidth == nil || *vol.Bandwidth != 4000 {
			t.Errorf("Bandwidth = %v, want 4000", vol.Bandwidth)
		}
		if vol.SourceSnapshot != snap {
			t.Error("SourceSnapshot was not propagated")
		}
	})
}

func TestPrepareDataVolumeCapacity(t *testing.T) {
	const wantMsg = "data capacity out of bound"

	cases := []struct {
		name       string
		capacity   int
		wantReject bool
	}{
		{"zero means no data volume", 0, false},
		{"minimum 10", 10, false},
		{"just below minimum", 9, true},
		{"mid range", 60, false},
		{"maximum 32000", 32000, false},
		{"just above maximum", 32001, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.VSIDataCapacity = tc.capacity
			_, err := c.Prepare()
			rejected := err != nil && strings.Contains(err.Error(), wantMsg)
			if rejected != tc.wantReject {
				t.Errorf("VSIDataCapacity=%d rejected=%v, want %v (err=%v)",
					tc.capacity, rejected, tc.wantReject, err)
			}
		})
	}
}

func TestPrepareDataVolumeProfile(t *testing.T) {
	const wantMsg = "vsi_data_vol_profile must be one of"

	cases := []struct {
		name       string
		profile    string
		wantReject bool
	}{
		{"empty uses default", "", false},
		{"general-purpose", "general-purpose", false},
		{"5iops-tier", "5iops-tier", false},
		{"10iops-tier", "10iops-tier", false},
		{"sdp", "sdp", false},
		{"custom", "custom", false},
		{"unknown profile", "platinum-tier", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.VSIDataCapacity = 60
			c.VSIDataProfile = tc.profile
			_, err := c.Prepare()
			rejected := err != nil && strings.Contains(err.Error(), wantMsg)
			if rejected != tc.wantReject {
				t.Errorf("profile=%q rejected=%v, want %v (err=%v)", tc.profile, rejected, tc.wantReject, err)
			}
		})
	}
}

func TestPrepareDataVolumeIopsBandwidth(t *testing.T) {
	// iops is honored by custom and sdp; bandwidth only by sdp.
	const iopsMsg = "vsi_data_vol_iops requires vsi_data_vol_profile to be 'custom' or 'sdp'"
	const bandwidthMsg = "vsi_data_vol_bandwidth requires vsi_data_vol_profile to be 'sdp'"

	cases := []struct {
		name      string
		profile   string
		iops      int
		bandwidth int
		wantMsg   string // empty => must be accepted
	}{
		{"iops with sdp", "sdp", 10000, 0, ""},
		{"bandwidth with sdp", "sdp", 0, 2000, ""},
		{"iops with custom", "custom", 5000, 0, ""},
		{"bandwidth with custom", "custom", 0, 2000, bandwidthMsg},
		{"none set", "general-purpose", 0, 0, ""},
		{"iops without a profile", "", 5000, 0, iopsMsg},
		{"iops with a tiered profile", "general-purpose", 5000, 0, iopsMsg},
		{"bandwidth with a tiered profile", "10iops-tier", 0, 2000, bandwidthMsg},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.VSIDataCapacity = 60
			c.VSIDataProfile = tc.profile
			c.VSIDataIops = tc.iops
			c.VSIDataBandwidth = tc.bandwidth
			_, err := c.Prepare()
			rejected := err != nil && tc.wantMsg != "" && strings.Contains(err.Error(), tc.wantMsg)
			if rejected != (tc.wantMsg != "") {
				t.Errorf("profile=%q iops=%d bandwidth=%d rejected=%v, want %q (err=%v)",
					tc.profile, tc.iops, tc.bandwidth, rejected, tc.wantMsg, err)
			}
		})
	}
}

func TestPrepareDataVolumeRequiresCapacity(t *testing.T) {
	const wantMsg = "require vsi_data_vol_capacity to be set"

	cases := []struct {
		name       string
		profile    string
		iops       int
		bandwidth  int
		capacity   int
		wantReject bool
	}{
		{"profile without capacity", "sdp", 0, 0, 0, true},
		{"iops without capacity", "sdp", 10000, 0, 0, true},
		{"bandwidth without capacity", "sdp", 0, 2000, 0, true},
		{"profile with capacity", "sdp", 0, 0, 60, false},
		{"nothing set, no capacity", "", 0, 0, 0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.VSIDataCapacity = tc.capacity
			c.VSIDataProfile = tc.profile
			c.VSIDataIops = tc.iops
			c.VSIDataBandwidth = tc.bandwidth
			_, err := c.Prepare()
			rejected := err != nil && strings.Contains(err.Error(), wantMsg)
			if rejected != tc.wantReject {
				t.Errorf("profile=%q iops=%d bandwidth=%d capacity=%d rejected=%v, want %v (err=%v)",
					tc.profile, tc.iops, tc.bandwidth, tc.capacity, rejected, tc.wantReject, err)
			}
		})
	}
}

func TestPrepareDataVolumeNegative(t *testing.T) {
	const wantMsg = "vsi_data_vol_iops and vsi_data_vol_bandwidth must not be negative"

	cases := []struct {
		name       string
		iops       int
		bandwidth  int
		wantReject bool
	}{
		{"negative iops", -1, 0, true},
		{"negative bandwidth", 0, -1, true},
		{"positive values", 10000, 2000, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.VSIDataCapacity = 60
			c.VSIDataProfile = "sdp"
			c.VSIDataIops = tc.iops
			c.VSIDataBandwidth = tc.bandwidth
			_, err := c.Prepare()
			rejected := err != nil && strings.Contains(err.Error(), wantMsg)
			if rejected != tc.wantReject {
				t.Errorf("iops=%d bandwidth=%d rejected=%v, want %v (err=%v)",
					tc.iops, tc.bandwidth, rejected, tc.wantReject, err)
			}
		})
	}
}

func TestDataVolumeAttachments(t *testing.T) {
	t.Run("no capacity attaches nothing", func(t *testing.T) {
		if att := dataVolumeAttachments(&Config{}); att != nil {
			t.Errorf("attachments = %v, want nil when no data volume is configured", att)
		}
	})

	t.Run("default profile, deleted with instance, no iops or bandwidth", func(t *testing.T) {
		att := dataVolumeAttachments(&Config{VSIDataCapacity: 60})
		if len(att) != 1 {
			t.Fatalf("len(attachments) = %d, want 1", len(att))
		}
		if att[0].DeleteVolumeOnInstanceDelete == nil || !*att[0].DeleteVolumeOnInstanceDelete {
			t.Error("DeleteVolumeOnInstanceDelete should be true so the scratch volume is torn down with the VSI")
		}
		vol := att[0].Volume.(*vpcv1.VolumeAttachmentPrototypeVolumeVolumePrototypeInstanceContext)
		if got := *vol.Profile.(*vpcv1.VolumeProfileIdentity).Name; got != "general-purpose" {
			t.Errorf("profile = %q, want general-purpose", got)
		}
		if got := *vol.Capacity; got != 60 {
			t.Errorf("capacity = %d, want 60", got)
		}
		if vol.Iops != nil {
			t.Errorf("Iops = %d, want nil (unset)", *vol.Iops)
		}
		if vol.Bandwidth != nil {
			t.Errorf("Bandwidth = %d, want nil (unset)", *vol.Bandwidth)
		}
	})

	// iops and bandwidth are set from two independent blocks, so verify each is
	// honored on its own (guards against a copy-paste bug coupling the two).
	t.Run("custom profile with iops only", func(t *testing.T) {
		att := dataVolumeAttachments(&Config{
			VSIDataCapacity: 60,
			VSIDataProfile:  "custom",
			VSIDataIops:     5000,
		})
		vol := att[0].Volume.(*vpcv1.VolumeAttachmentPrototypeVolumeVolumePrototypeInstanceContext)
		if got := *vol.Profile.(*vpcv1.VolumeProfileIdentity).Name; got != "custom" {
			t.Errorf("profile = %q, want custom", got)
		}
		if vol.Iops == nil || *vol.Iops != 5000 {
			t.Errorf("Iops = %v, want 5000", vol.Iops)
		}
		if vol.Bandwidth != nil {
			t.Errorf("Bandwidth = %d, want nil (unset)", *vol.Bandwidth)
		}
	})

	t.Run("sdp profile with bandwidth only", func(t *testing.T) {
		att := dataVolumeAttachments(&Config{
			VSIDataCapacity:  60,
			VSIDataProfile:   "sdp",
			VSIDataBandwidth: 2000,
		})
		vol := att[0].Volume.(*vpcv1.VolumeAttachmentPrototypeVolumeVolumePrototypeInstanceContext)
		if vol.Bandwidth == nil || *vol.Bandwidth != 2000 {
			t.Errorf("Bandwidth = %v, want 2000", vol.Bandwidth)
		}
		if vol.Iops != nil {
			t.Errorf("Iops = %d, want nil (unset)", *vol.Iops)
		}
	})

	t.Run("sdp profile with iops and bandwidth", func(t *testing.T) {
		att := dataVolumeAttachments(&Config{
			VSIDataCapacity:  60,
			VSIDataProfile:   "sdp",
			VSIDataIops:      10000,
			VSIDataBandwidth: 2000,
		})
		vol := att[0].Volume.(*vpcv1.VolumeAttachmentPrototypeVolumeVolumePrototypeInstanceContext)
		if got := *vol.Profile.(*vpcv1.VolumeProfileIdentity).Name; got != "sdp" {
			t.Errorf("profile = %q, want sdp", got)
		}
		if vol.Iops == nil || *vol.Iops != 10000 {
			t.Errorf("Iops = %v, want 10000", vol.Iops)
		}
		if vol.Bandwidth == nil || *vol.Bandwidth != 2000 {
			t.Errorf("Bandwidth = %v, want 2000", vol.Bandwidth)
		}
	})
}

// TestPrepareSubnetSelection covers the mutual exclusion between subnet_id and
// subnet_ids, empty-entry rejection, and normalization of a lone subnet_id into
// the list form the build steps read.
func TestPrepareSubnetSelection(t *testing.T) {
	cases := []struct {
		name        string
		subnetID    string
		subnetIDs   []string
		wantErr     string // substring expected in the error, "" means accept
		wantSubnets []string
	}{
		{
			name:        "only subnet_id normalizes to list",
			subnetID:    "0717-subnet-a",
			wantSubnets: []string{"0717-subnet-a"},
		},
		{
			name:        "only subnet_ids is kept",
			subnetIDs:   []string{"0717-subnet-a", "0727-subnet-b"},
			wantSubnets: []string{"0717-subnet-a", "0727-subnet-b"},
		},
		{
			name:      "both set is rejected",
			subnetID:  "0717-subnet-a",
			subnetIDs: []string{"0727-subnet-b"},
			wantErr:   "only one of subnet_id or subnet_ids",
		},
		{
			name:    "neither set is rejected",
			wantErr: "a subnet_id or subnet_ids must be specified",
		},
		{
			name:      "empty entry in subnet_ids is rejected",
			subnetIDs: []string{"0717-subnet-a", ""},
			wantErr:   "subnet_ids must not contain empty entries",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			// validVPCConfig omits ssh_username; set it so a valid case yields a
			// clean Prepare and the normalization assertion isn't masked.
			c.Comm.SSHUsername = "root"
			c.SubnetID = tc.subnetID
			c.SubnetIDs = tc.subnetIDs

			_, err := c.Prepare()

			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Prepare() error = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Prepare() unexpected error: %v", err)
			}
			if len(c.SubnetIDs) != len(tc.wantSubnets) {
				t.Fatalf("SubnetIDs = %v, want %v", c.SubnetIDs, tc.wantSubnets)
			}
			for i, want := range tc.wantSubnets {
				if c.SubnetIDs[i] != want {
					t.Errorf("SubnetIDs[%d] = %q, want %q", i, c.SubnetIDs[i], want)
				}
			}
		})
	}
}

func TestEndpointEnvVarFallback(t *testing.T) {
	const (
		envIAM = "IC_IAM_URL"
		envVPC = "IC_VPC_URL"
		envRC  = "IC_RC_URL"

		testIAM = "https://iam.test.cloud.ibm.com"
		testVPC = "https://us-east.iaas.test.cloud.ibm.com/v1/"
		testRC  = "https://resource-controller.test.cloud.ibm.com"

		hclIAM = "https://iam.hcl.example.com"
		hclVPC = "https://vpc.hcl.example.com/v1/"
		hclRC  = "https://rc.hcl.example.com"
	)

	cases := []struct {
		name      string
		envIAMVal string
		envVPCVal string
		envRCVal  string
		hclIAMVal string
		hclVPCVal string
		hclRCVal  string
		wantIAM   string
		wantVPC   string
		wantRC    string
	}{
		{
			name:      "all three env vars used when HCL fields empty",
			envIAMVal: testIAM, envVPCVal: testVPC, envRCVal: testRC,
			wantIAM: testIAM, wantVPC: testVPC, wantRC: testRC,
		},
		// When both HCL field and env var are set, the if c.Field == "" block is
		// skipped entirely, so the HCL value is used unchanged. Each field is
		// tested independently so a regression in one is easy to identify.
		{
			name:      "HCL iam_url wins over IC_IAM_URL",
			envIAMVal: testIAM, envVPCVal: testVPC, envRCVal: testRC,
			hclIAMVal: hclIAM,
			wantIAM: hclIAM, wantVPC: testVPC, wantRC: testRC,
		},
		{
			name:      "HCL vpc_endpoint_url wins over IC_VPC_URL",
			envIAMVal: testIAM, envVPCVal: testVPC, envRCVal: testRC,
			hclVPCVal: hclVPC,
			wantIAM: testIAM, wantVPC: hclVPC, wantRC: testRC,
		},
		{
			name:      "HCL rc_endpoint_url wins over IC_RC_URL",
			envIAMVal: testIAM, envVPCVal: testVPC, envRCVal: testRC,
			hclRCVal: hclRC,
			wantIAM: testIAM, wantVPC: testVPC, wantRC: hclRC,
		},
		{
			name:      "all HCL fields win over all env vars",
			envIAMVal: testIAM, envVPCVal: testVPC, envRCVal: testRC,
			hclIAMVal: hclIAM, hclVPCVal: hclVPC, hclRCVal: hclRC,
			wantIAM: hclIAM, wantVPC: hclVPC, wantRC: hclRC,
		},
		{
			name:    "hardcoded defaults used when no env var and no HCL field",
			wantIAM: "https://iam.cloud.ibm.com",
			wantVPC: "https://us-east.iaas.cloud.ibm.com/v1/",
			wantRC:  "https://resource-controller.cloud.ibm.com",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envIAMVal != "" {
				t.Setenv(envIAM, tc.envIAMVal)
			}
			if tc.envVPCVal != "" {
				t.Setenv(envVPC, tc.envVPCVal)
			}
			if tc.envRCVal != "" {
				t.Setenv(envRC, tc.envRCVal)
			}

			c := validVPCConfig()
			c.Comm.SSHUsername = "root"
			c.IAMEndpoint = tc.hclIAMVal
			c.Endpoint = tc.hclVPCVal
			c.RCEndpoint = tc.hclRCVal

			if _, err := c.Prepare(); err != nil {
				t.Fatalf("Prepare() unexpected error: %v", err)
			}

			if c.IAMEndpoint != tc.wantIAM {
				t.Errorf("IAMEndpoint = %q, want %q", c.IAMEndpoint, tc.wantIAM)
			}
			if c.Endpoint != tc.wantVPC {
				t.Errorf("Endpoint = %q, want %q", c.Endpoint, tc.wantVPC)
			}
			if c.RCEndpoint != tc.wantRC {
				t.Errorf("RCEndpoint = %q, want %q", c.RCEndpoint, tc.wantRC)
			}
		})
	}
}

func TestPrepareXRequestID(t *testing.T) {
	cases := []struct {
		name       string
		requestID  string
		wantID     string
		wantReject bool
	}{
		{name: "empty request id is optional and accepted", requestID: "", wantID: "", wantReject: false},
		{name: "valid lowercase v4 uuid is accepted", requestID: "3f2b8c1e-5a7d-4e9a-9c3b-1d2e4f6a8b0c", wantID: "3f2b8c1e-5a7d-4e9a-9c3b-1d2e4f6a8b0c", wantReject: false},
		{name: "valid uppercase v4 uuid is lowercased", requestID: "3F2B8C1E-5A7D-4E9A-9C3B-1D2E4F6A8B0C", wantID: "3f2b8c1e-5a7d-4e9a-9c3b-1d2e4f6a8b0c", wantReject: false},
		{name: "invalid non-uuid is rejected", requestID: "not-a-uuid", wantReject: true},
		{name: "invalid uuid v1 is rejected", requestID: "6ba7b810-9dad-11d1-80b4-00c04fd430c8", wantReject: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.Comm.SSHUsername = "root"
			c.XRequestID = tc.requestID

			_, err := c.Prepare()
			if tc.wantReject {
				if err == nil || !strings.Contains(err.Error(), "x_request_id must be a valid version 4 UUID") {
					t.Fatalf("expected rejection for %q, got err = %v", tc.requestID, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.requestID, err)
			}
			if c.XRequestID != tc.wantID {
				t.Errorf("c.XRequestID = %q, want %q", c.XRequestID, tc.wantID)
			}
		})
	}
}


func TestPrepareXCorrelationID(t *testing.T) {
	const reqID = "3f2b8c1e-5a7d-4e9a-9c3b-1d2e4f6a8b0c"
	const corrID = "9a1b2c3d-4e5f-4a6b-8c7d-0e1f2a3b4c5d"
	cases := []struct {
		name       string
		requestID  string
		corrID     string
		wantCorrID string
		wantReject bool
	}{
		{name: "stays empty when not set", requestID: reqID, corrID: "", wantCorrID: ""},
		{name: "user supplied value is kept", requestID: reqID, corrID: corrID, wantCorrID: corrID},
		{name: "user supplied value is lowercased", requestID: reqID, corrID: "9A1B2C3D-4E5F-4A6B-8C7D-0E1F2A3B4C5D", wantCorrID: corrID},
		{name: "invalid value is rejected", requestID: reqID, corrID: "not-a-uuid", wantReject: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.Comm.SSHUsername = "root"
			c.XRequestID = tc.requestID
			c.XCorrelationID = tc.corrID

			_, err := c.Prepare()
			if tc.wantReject {
				if err == nil || !strings.Contains(err.Error(), "x_correlation_id must be a valid version 4 UUID") {
					t.Fatalf("expected rejection for %q, got err = %v", tc.corrID, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.XCorrelationID != tc.wantCorrID {
				t.Errorf("c.XCorrelationID = %q, want %q", c.XCorrelationID, tc.wantCorrID)
			}
		})
	}
}

func TestPrepareImageLifecycleDates(t *testing.T) {
	now := time.Now().UTC()
	dep := now.Add(24 * time.Hour).Format(time.RFC3339)
	obs := now.Add(48 * time.Hour).Format(time.RFC3339)
	past := now.Add(-24 * time.Hour).Format(time.RFC3339)

	cases := []struct {
		name    string
		dep     string
		obs     string
		wantErr string
	}{
		{"unset", "", "", ""},
		{"both valid", dep, obs, ""},
		{"deprecation only", dep, "", ""},
		{"obsolescence only", "", obs, ""},
		{"bad deprecation format", "tomorrow", "", "image_deprecation_at must be an RFC 3339"},
		{"bad obsolescence format", "", "2027-01-01", "image_obsolescence_at must be an RFC 3339"},
		{"deprecation in past", past, "", "image_deprecation_at must not be in the past"},
		{"obsolescence in past", "", past, "image_obsolescence_at must not be in the past"},
		{"obsolescence before deprecation", obs, dep, "image_obsolescence_at must be later than image_deprecation_at"},
		{"obsolescence equals deprecation", dep, dep, "image_obsolescence_at must be later than image_deprecation_at"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validVPCConfig()
			c.Comm.SSHUsername = "root"
			c.ImageDeprecationAt = tc.dep
			c.ImageObsolescenceAt = tc.obs

			_, err := c.Prepare()

			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
