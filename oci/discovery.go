package oci

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/oracle/oci-go-sdk/v65/core"
	"github.com/oracle/oci-go-sdk/v65/identity"
)

// SubnetInfo describes a discovered OCI subnet.
type SubnetInfo struct {
	ID                 string
	DisplayName        string
	CIDRBlock          string
	Public             bool
	IPv6Enabled        bool
	AvailabilityDomain string
}

// ImageInfo describes a discovered OCI OS image.
type ImageInfo struct {
	ID          string
	DisplayName string
	OS          string
	OSVersion   string
	CreatedAt   time.Time
}

// ListAvailabilityDomains returns the Availability Domain names for the given profile and compartment.
func (m *Manager) ListAvailabilityDomains(ctx context.Context, profile, compartmentID string) ([]string, error) {
	pc, err := m.client(profile)
	if err != nil {
		return nil, err
	}
	if compartmentID == "" {
		compartmentID = pc.compartmentID
	}

	resp, err := pc.identity.ListAvailabilityDomains(ctx, identity.ListAvailabilityDomainsRequest{
		CompartmentId: new(compartmentID),
	})
	if err != nil {
		return nil, fmt.Errorf("listing availability domains for %s: %w", profile, err)
	}

	ads := make([]string, 0, len(resp.Items))
	for _, ad := range resp.Items {
		if ad.Name != nil && *ad.Name != "" {
			ads = append(ads, *ad.Name)
		}
	}
	return ads, nil
}

// ListSubnets lists available subnets in the compartment for the given profile.
func (m *Manager) ListSubnets(ctx context.Context, profile, compartmentID string) ([]SubnetInfo, error) {
	pc, err := m.client(profile)
	if err != nil {
		return nil, err
	}
	if compartmentID == "" {
		compartmentID = pc.compartmentID
	}

	var result []SubnetInfo
	var page *string
	for {
		resp, err := pc.vnet.ListSubnets(ctx, core.ListSubnetsRequest{
			CompartmentId:  new(compartmentID),
			LifecycleState: core.SubnetLifecycleStateAvailable,
			Limit:          new(50),
			Page:           page,
		})
		if err != nil {
			return nil, fmt.Errorf("listing subnets for %s: %w", profile, err)
		}

		for _, s := range resp.Items {
			info := SubnetInfo{
				Public:      s.ProhibitPublicIpOnVnic == nil || !*s.ProhibitPublicIpOnVnic,
				IPv6Enabled: (s.Ipv6CidrBlock != nil && *s.Ipv6CidrBlock != "") || len(s.Ipv6CidrBlocks) > 0,
			}
			if s.Id != nil {
				info.ID = *s.Id
			}
			if s.DisplayName != nil {
				info.DisplayName = *s.DisplayName
			}
			if s.CidrBlock != nil {
				info.CIDRBlock = *s.CidrBlock
			}
			if s.AvailabilityDomain != nil {
				info.AvailabilityDomain = *s.AvailabilityDomain
			}
			if info.ID != "" {
				result = append(result, info)
			}
		}

		if resp.OpcNextPage == nil || *resp.OpcNextPage == "" {
			break
		}
		page = resp.OpcNextPage
	}

	slices.SortFunc(result, func(a, b SubnetInfo) int {
		if a.Public != b.Public {
			if a.Public {
				return -1
			}
			return 1
		}
		return strings.Compare(a.DisplayName, b.DisplayName)
	})
	return result, nil
}

// ListImages returns recommended compatible images (prioritizing latest Ubuntu and Oracle Linux) for the given shape.
func (m *Manager) ListImages(ctx context.Context, profile, compartmentID, shape string) ([]ImageInfo, error) {
	pc, err := m.client(profile)
	if err != nil {
		return nil, err
	}
	if compartmentID == "" {
		compartmentID = pc.compartmentID
	}

	var all []ImageInfo
	var page *string
	// Fetch up to 2 pages (200 images) so we have enough candidates without excessive API calls.
	for range 2 {
		req := core.ListImagesRequest{
			CompartmentId:  new(compartmentID),
			LifecycleState: core.ImageLifecycleStateAvailable,
			SortBy:         core.ListImagesSortByTimecreated,
			SortOrder:      core.ListImagesSortOrderDesc,
			Limit:          new(100),
			Page:           page,
		}
		if shape != "" {
			req.Shape = new(shape)
		}
		resp, err := pc.compute.ListImages(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("listing images for %s (%s): %w", profile, shape, err)
		}
		for _, img := range resp.Items {
			if img.Id == nil || *img.Id == "" {
				continue
			}
			info := ImageInfo{
				ID: *img.Id,
			}
			if img.DisplayName != nil {
				info.DisplayName = *img.DisplayName
			}
			if img.OperatingSystem != nil {
				info.OS = *img.OperatingSystem
			}
			if img.OperatingSystemVersion != nil {
				info.OSVersion = *img.OperatingSystemVersion
			}
			if img.TimeCreated != nil {
				info.CreatedAt = img.TimeCreated.Time
			}
			all = append(all, info)
		}
		if resp.OpcNextPage == nil || *resp.OpcNextPage == "" {
			break
		}
		page = resp.OpcNextPage
	}

	return FilterRecommendedImages(all, 10), nil
}

// FilterRecommendedImages selects the newest image per OS/version, excluding Oracle Linux
// by default and prioritizing Canonical Ubuntu while preserving other compatible images up to limit.
func FilterRecommendedImages(images []ImageInfo, limit int) []ImageInfo {
	if limit <= 0 {
		limit = 10
	}

	filtered := make([]ImageInfo, 0, len(images))
	for _, img := range images {
		if isOracleLinux(img) {
			continue
		}
		filtered = append(filtered, img)
	}

	slices.SortStableFunc(filtered, func(a, b ImageInfo) int {
		pa, pb := imageOSPriority(a), imageOSPriority(b)
		if pa != pb {
			return pa - pb
		}
		return b.CreatedAt.Compare(a.CreatedAt)
	})

	seen := make(map[string]struct{}, len(filtered))
	out := make([]ImageInfo, 0, min(limit, len(filtered)))
	for _, img := range filtered {
		variant := imageVariantKey(img)
		if _, exists := seen[variant]; exists {
			continue
		}
		seen[variant] = struct{}{}
		out = append(out, img)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func isOracleLinux(img ImageInfo) bool {
	osLower := strings.ToLower(img.OS)
	nameLower := strings.ToLower(img.DisplayName)
	return strings.Contains(osLower, "oracle linux") ||
		strings.Contains(nameLower, "oracle-linux") ||
		strings.Contains(nameLower, "oracle linux")
}

func imageOSPriority(img ImageInfo) int {
	osLower := strings.ToLower(img.OS)
	nameLower := strings.ToLower(img.DisplayName)
	isMinimal := strings.Contains(nameLower, "minimal")
	switch {
	case strings.Contains(osLower, "ubuntu") && !isMinimal:
		return 0
	case strings.Contains(osLower, "ubuntu"):
		return 1
	default:
		return 2
	}
}

func imageVariantKey(img ImageInfo) string {
	osLower := strings.ToLower(strings.TrimSpace(img.OS))
	verLower := strings.ToLower(strings.TrimSpace(img.OSVersion))
	nameLower := strings.ToLower(img.DisplayName)
	variant := "standard"
	if strings.Contains(nameLower, "minimal") {
		variant = "minimal"
	} else if strings.Contains(nameLower, "aarch64") {
		variant = "aarch64"
	}
	if osLower == "" && verLower == "" {
		return img.ID
	}
	return osLower + "|" + verLower + "|" + variant
}
