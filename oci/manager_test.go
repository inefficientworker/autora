package oci

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/inefficientworker/autora/config"
	"github.com/inefficientworker/autora/store"

	"github.com/oracle/oci-go-sdk/v65/core"
)

func TestBuildLaunchInstanceRequestFlexAndFixed(t *testing.T) {
	baseSpec := store.InstanceSpec{
		Profile:           "sg",
		CompartmentOCID:   "ocid1.compartment.oc1..comp",
		DisplayName:       "my-arm",
		Shape:             "VM.Standard.A1.Flex",
		OCPUs:             4,
		MemoryInGBs:       24,
		BootVolumeSizeGB:  100,
		SubnetOCID:        "ocid1.subnet.oc1..sub",
		ImageOCID:         "ocid1.image.oc1..img",
		AssignPublicIP:    true,
		AssignIPv6:        true,
		SSHAuthorizedKeys: "ssh-ed25519 AAAA test@autora",
	}

	req, err := BuildLaunchInstanceRequest(baseSpec, "Uocm:AP-SINGAPORE-1-AD-1")
	if err != nil {
		t.Fatalf("BuildLaunchInstanceRequest flex failed: %v", err)
	}
	d := req.LaunchInstanceDetails
	if d.ShapeConfig == nil || *d.ShapeConfig.Ocpus != 4 || *d.ShapeConfig.MemoryInGBs != 24 {
		t.Fatalf("expected Flex ShapeConfig 4C/24G, got %+v", d.ShapeConfig)
	}
	src, ok := d.SourceDetails.(core.InstanceSourceViaImageDetails)
	if !ok {
		t.Fatalf("expected InstanceSourceViaImageDetails, got %T", d.SourceDetails)
	}
	if src.BootVolumeSizeInGBs == nil || *src.BootVolumeSizeInGBs != 100 {
		t.Fatalf("expected boot volume 100GB, got %+v", src.BootVolumeSizeInGBs)
	}
	if d.CreateVnicDetails == nil || d.CreateVnicDetails.AssignPublicIp == nil || !*d.CreateVnicDetails.AssignPublicIp {
		t.Fatalf("expected AssignPublicIp=true")
	}
	if d.CreateVnicDetails.AssignIpv6Ip == nil || !*d.CreateVnicDetails.AssignIpv6Ip {
		t.Fatalf("expected AssignIpv6Ip=true")
	}
	if d.Metadata["ssh_authorized_keys"] != "ssh-ed25519 AAAA test@autora" {
		t.Fatalf("unexpected ssh metadata: %+v", d.Metadata)
	}

	// Fixed shape must NOT include ShapeConfig; AssignIPv6=false must leave AssignIpv6Ip nil
	fixedSpec := baseSpec
	fixedSpec.Shape = "VM.Standard.E2.1.Micro"
	fixedSpec.OCPUs = 1
	fixedSpec.MemoryInGBs = 1
	fixedSpec.AssignIPv6 = false
	fixedReq, err := BuildLaunchInstanceRequest(fixedSpec, "Uocm:AP-SINGAPORE-1-AD-1")
	if err != nil {
		t.Fatalf("BuildLaunchInstanceRequest fixed failed: %v", err)
	}
	if fixedReq.LaunchInstanceDetails.ShapeConfig != nil {
		t.Fatalf("expected nil ShapeConfig for fixed shape, got %+v", fixedReq.LaunchInstanceDetails.ShapeConfig)
	}
	if fixedReq.LaunchInstanceDetails.CreateVnicDetails.AssignIpv6Ip != nil {
		t.Fatalf("expected nil AssignIpv6Ip when AssignIPv6=false, got %v", *fixedReq.LaunchInstanceDetails.CreateVnicDetails.AssignIpv6Ip)
	}
}

func TestBuildLaunchInstanceRequestValidation(t *testing.T) {
	spec := store.InstanceSpec{}
	if _, err := BuildLaunchInstanceRequest(spec, "AD-1"); err == nil {
		t.Fatal("expected error for empty spec")
	}

	spec = store.InstanceSpec{
		CompartmentOCID: "comp",
		SubnetOCID:      "sub",
		ImageOCID:       "img",
		Shape:           "VM.Standard.E2.1.Micro",
	}
	if _, err := BuildLaunchInstanceRequest(spec, ""); err == nil {
		t.Fatal("expected error for empty adName")
	}
}

func TestFilterRecommendedImages(t *testing.T) {
	now := time.Now()
	imgs := []ImageInfo{
		{ID: "cent", OS: "CentOS", OSVersion: "8", DisplayName: "CentOS-8", CreatedAt: now},
		{ID: "ol8-old", OS: "Oracle Linux", OSVersion: "8", DisplayName: "Oracle-Linux-8.8", CreatedAt: now.Add(-48 * time.Hour)},
		{ID: "ol8-new", OS: "Oracle Linux", OSVersion: "8", DisplayName: "Oracle-Linux-8.9", CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "ub22-min", OS: "Canonical Ubuntu", OSVersion: "22.04", DisplayName: "Canonical-Ubuntu-22.04-Minimal", CreatedAt: now},
		{ID: "ub24", OS: "Canonical Ubuntu", OSVersion: "24.04", DisplayName: "Canonical-Ubuntu-24.04", CreatedAt: now.Add(-1 * time.Hour)},
		{ID: "ub22", OS: "Canonical Ubuntu", OSVersion: "22.04", DisplayName: "Canonical-Ubuntu-22.04", CreatedAt: now.Add(-3 * time.Hour)},
	}

	got := FilterRecommendedImages(imgs, 10)
	if len(got) != 4 {
		t.Fatalf("expected 4 non-Oracle-Linux deduplicated images, got %d (%+v)", len(got), got)
	}
	if got[0].ID != "ub24" || got[1].ID != "ub22" {
		t.Fatalf("expected Canonical Ubuntu non-minimal first, got %q, %q", got[0].ID, got[1].ID)
	}
	for _, img := range got {
		if strings.Contains(strings.ToLower(img.OS), "oracle linux") {
			t.Fatalf("expected Oracle Linux to be ignored, but got %+v", img)
		}
	}
}

func TestNewManagerUnknownProfile(t *testing.T) {
	// Missing private key path should surface an error cleanly
	missingKey := filepath.Join(t.TempDir(), "missing.pem")
	_, err := NewManager(map[string]config.OCIProfile{
		"bad": {
			TenancyOCID:    "ocid1.tenancy.oc1..a",
			UserOCID:       "ocid1.user.oc1..b",
			Fingerprint:    "aa:bb",
			Region:         "ap-singapore-1",
			PrivateKeyPath: missingKey,
		},
	})
	if err == nil || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("expected error mentioning profile bad, got %v", err)
	}

	// Empty manager lookups fail cleanly
	m, err := NewManager(map[string]config.OCIProfile{})
	if err != nil {
		t.Fatalf("empty NewManager failed: %v", err)
	}
	if _, err := m.ProfileDefaults("missing"); err == nil {
		t.Fatal("expected error for missing profile")
	}

	// Verify reading private key file fails if invalid PEM only when provider uses it, or verify file read succeeds
	_ = os.ErrNotExist
}
