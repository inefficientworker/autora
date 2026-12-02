package oci

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/inefficientworker/autora/config"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/core"
	"github.com/oracle/oci-go-sdk/v65/identity"
)

// ProfileDefaults exposes resolved defaults for an OCI profile.
type ProfileDefaults struct {
	Name                     string
	Region                   string
	CompartmentOCID          string
	DefaultSubnetOCID        string
	DefaultSSHAuthorizedKeys string
}

// ProfileTestResult summarizes a connectivity check against OCI.
type ProfileTestResult struct {
	Profile         string
	Region          string
	CompartmentOCID string
	ADCount         int
	ADNames         []string
}

type profileClients struct {
	name          string
	cfg           config.OCIProfile
	provider      common.ConfigurationProvider
	compute       core.ComputeClient
	vnet          core.VirtualNetworkClient
	identity      identity.IdentityClient
	compartmentID string
	region        string
}

// Manager manages OCI SDK clients across multiple configured profiles.
type Manager struct {
	profiles map[string]*profileClients
}

// NewManager initializes OCI ConfigurationProviders and service clients for all profiles.
func NewManager(profiles map[string]config.OCIProfile) (*Manager, error) {
	m := &Manager{
		profiles: make(map[string]*profileClients, len(profiles)),
	}

	for name, prof := range profiles {
		pc, err := initProfileClients(name, prof)
		if err != nil {
			return nil, fmt.Errorf("initializing OCI profile %q: %w", name, err)
		}
		m.profiles[name] = pc
	}
	return m, nil
}

func initProfileClients(name string, prof config.OCIProfile) (*profileClients, error) {
	provider, err := buildConfigurationProvider(prof)
	if err != nil {
		return nil, err
	}

	compute, err := core.NewComputeClientWithConfigurationProvider(provider)
	if err != nil {
		return nil, fmt.Errorf("creating compute client: %w", err)
	}
	vnet, err := core.NewVirtualNetworkClientWithConfigurationProvider(provider)
	if err != nil {
		return nil, fmt.Errorf("creating virtual network client: %w", err)
	}
	idClient, err := identity.NewIdentityClientWithConfigurationProvider(provider)
	if err != nil {
		return nil, fmt.Errorf("creating identity client: %w", err)
	}

	compartmentID := strings.TrimSpace(prof.CompartmentOCID)
	if compartmentID == "" {
		tenancy, err := provider.TenancyOCID()
		if err != nil {
			return nil, fmt.Errorf("resolving tenancy OCID: %w", err)
		}
		compartmentID = tenancy
	}

	region, err := provider.Region()
	if err != nil {
		return nil, fmt.Errorf("resolving region: %w", err)
	}

	return &profileClients{
		name:          name,
		cfg:           prof,
		provider:      provider,
		compute:       compute,
		vnet:          vnet,
		identity:      idClient,
		compartmentID: compartmentID,
		region:        region,
	}, nil
}

func buildConfigurationProvider(prof config.OCIProfile) (common.ConfigurationProvider, error) {
	if prof.ConfigFile != "" {
		provider, err := common.ConfigurationProviderFromFileWithProfile(
			prof.ConfigFile,
			prof.ProfileName,
			prof.Passphrase,
		)
		if err != nil {
			return nil, fmt.Errorf("loading OCI config %s [%s]: %w", prof.ConfigFile, prof.ProfileName, err)
		}
		return provider, nil
	}

	keyBytes, err := os.ReadFile(prof.PrivateKeyPath)
	if err != nil {
		return nil, fmt.Errorf("reading private key %s: %w", prof.PrivateKeyPath, err)
	}

	var passphrase *string
	if prof.Passphrase != "" {
		passphrase = new(prof.Passphrase)
	}

	return common.NewRawConfigurationProvider(
		prof.TenancyOCID,
		prof.UserOCID,
		prof.Region,
		prof.Fingerprint,
		string(keyBytes),
		passphrase,
	), nil
}

// Profiles returns sorted profile names.
func (m *Manager) Profiles() []string {
	names := make([]string, 0, len(m.profiles))
	for name := range m.profiles {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// ProfileDefaults returns resolved defaults for the named profile.
func (m *Manager) ProfileDefaults(name string) (ProfileDefaults, error) {
	pc, err := m.client(name)
	if err != nil {
		return ProfileDefaults{}, err
	}
	return ProfileDefaults{
		Name:                     pc.name,
		Region:                   pc.region,
		CompartmentOCID:          pc.compartmentID,
		DefaultSubnetOCID:        pc.cfg.DefaultSubnetOCID,
		DefaultSSHAuthorizedKeys: pc.cfg.DefaultSSHAuthorizedKeys,
	}, nil
}

// TestProfile verifies credentials and network connectivity by listing Availability Domains.
func (m *Manager) TestProfile(ctx context.Context, name string) (ProfileTestResult, error) {
	pc, err := m.client(name)
	if err != nil {
		return ProfileTestResult{}, err
	}
	ads, err := m.ListAvailabilityDomains(ctx, name, pc.compartmentID)
	if err != nil {
		return ProfileTestResult{}, err
	}
	return ProfileTestResult{
		Profile:         name,
		Region:          pc.region,
		CompartmentOCID: pc.compartmentID,
		ADCount:         len(ads),
		ADNames:         ads,
	}, nil
}

func (m *Manager) client(name string) (*profileClients, error) {
	pc, ok := m.profiles[name]
	if !ok {
		return nil, fmt.Errorf("unknown OCI profile %q", name)
	}
	return pc, nil
}
