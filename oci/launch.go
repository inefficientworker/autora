package oci

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/inefficientworker/autora/store"

	"github.com/oracle/oci-go-sdk/v65/core"
)

// LaunchResult holds details of a newly created OCI compute instance.
type LaunchResult struct {
	InstanceID         string
	DisplayName        string
	AvailabilityDomain string
	PublicIP           string
	PrivateIP          string
	IPv6               string
	Region             string
}

// IsFlexShape reports whether the OCI shape accepts ShapeConfig (OCPU/memory).
func IsFlexShape(shape string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(shape)), ".flex")
}

// BuildLaunchInstanceRequest constructs a validated OCI LaunchInstanceRequest from a task spec.
func BuildLaunchInstanceRequest(spec store.InstanceSpec, adName string) (core.LaunchInstanceRequest, error) {
	if strings.TrimSpace(spec.CompartmentOCID) == "" {
		return core.LaunchInstanceRequest{}, errors.New("oci: compartment_ocid is required")
	}
	if strings.TrimSpace(spec.SubnetOCID) == "" {
		return core.LaunchInstanceRequest{}, errors.New("oci: subnet_ocid is required")
	}
	if strings.TrimSpace(spec.ImageOCID) == "" {
		return core.LaunchInstanceRequest{}, errors.New("oci: image_ocid is required")
	}
	if strings.TrimSpace(spec.Shape) == "" {
		return core.LaunchInstanceRequest{}, errors.New("oci: shape is required")
	}
	if strings.TrimSpace(adName) == "" {
		return core.LaunchInstanceRequest{}, errors.New("oci: availability domain is required")
	}

	source := core.InstanceSourceViaImageDetails{
		ImageId: new(spec.ImageOCID),
	}
	if spec.BootVolumeSizeGB > 0 {
		source.BootVolumeSizeInGBs = new(spec.BootVolumeSizeGB)
	}

	vnicDetails := &core.CreateVnicDetails{
		SubnetId:       new(spec.SubnetOCID),
		AssignPublicIp: new(spec.AssignPublicIP),
	}
	if spec.AssignIPv6 {
		vnicDetails.AssignIpv6Ip = new(true)
	}

	details := core.LaunchInstanceDetails{
		AvailabilityDomain: new(adName),
		CompartmentId:      new(spec.CompartmentOCID),
		Shape:              new(spec.Shape),
		SourceDetails:      source,
		CreateVnicDetails:  vnicDetails,
	}

	if strings.TrimSpace(spec.DisplayName) != "" {
		details.DisplayName = new(spec.DisplayName)
	}

	if IsFlexShape(spec.Shape) {
		shapeCfg := &core.LaunchInstanceShapeConfigDetails{}
		if spec.OCPUs > 0 {
			shapeCfg.Ocpus = new(spec.OCPUs)
		}
		if spec.MemoryInGBs > 0 {
			shapeCfg.MemoryInGBs = new(spec.MemoryInGBs)
		}
		details.ShapeConfig = shapeCfg
	}

	if sshKeys := strings.TrimSpace(spec.SSHAuthorizedKeys); sshKeys != "" {
		details.Metadata = map[string]string{
			"ssh_authorized_keys": sshKeys,
		}
	}

	return core.LaunchInstanceRequest{
		LaunchInstanceDetails: details,
	}, nil
}

// LaunchInstance calls OCI LaunchInstance for the given spec and Availability Domain,
// then performs a best-effort poll (up to 15s) to retrieve the primary VNIC's IP addresses.
func (m *Manager) LaunchInstance(ctx context.Context, spec store.InstanceSpec, adName string) (*LaunchResult, error) {
	pc, err := m.client(spec.Profile)
	if err != nil {
		return nil, err
	}

	if strings.TrimSpace(spec.CompartmentOCID) == "" {
		spec.CompartmentOCID = pc.compartmentID
	}

	req, err := BuildLaunchInstanceRequest(spec, adName)
	if err != nil {
		return nil, err
	}

	resp, err := pc.compute.LaunchInstance(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("launch instance (%s / %s): %w", spec.Profile, adName, err)
	}

	res := &LaunchResult{
		AvailabilityDomain: adName,
		DisplayName:        spec.DisplayName,
		Region:             pc.region,
	}
	if resp.Instance.Id != nil {
		res.InstanceID = *resp.Instance.Id
	}
	if resp.Instance.DisplayName != nil {
		res.DisplayName = *resp.Instance.DisplayName
	}

	if res.InstanceID != "" {
		pubIP, privIP, ipv6 := m.pollInstanceIPs(ctx, pc, spec.CompartmentOCID, res.InstanceID, spec.AssignIPv6)
		res.PublicIP = pubIP
		res.PrivateIP = privIP
		res.IPv6 = ipv6
	}

	return res, nil
}

func (m *Manager) pollInstanceIPs(ctx context.Context, pc *profileClients, compartmentID, instanceID string, expectIPv6 bool) (string, string, string) {
	pollCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	var lastPub, lastPriv, lastIPv6 string
	for {
		pub, priv, ipv6, done := tryFetchVNICIPs(pollCtx, pc, compartmentID, instanceID, expectIPv6)
		if pub != "" {
			lastPub = pub
		}
		if priv != "" {
			lastPriv = priv
		}
		if ipv6 != "" {
			lastIPv6 = ipv6
		}
		if done {
			return lastPub, lastPriv, lastIPv6
		}

		select {
		case <-pollCtx.Done():
			return lastPub, lastPriv, lastIPv6
		case <-ticker.C:
		}
	}
}

func tryFetchVNICIPs(ctx context.Context, pc *profileClients, compartmentID, instanceID string, expectIPv6 bool) (string, string, string, bool) {
	attResp, err := pc.compute.ListVnicAttachments(ctx, core.ListVnicAttachmentsRequest{
		CompartmentId: new(compartmentID),
		InstanceId:    new(instanceID),
	})
	if err != nil || len(attResp.Items) == 0 {
		return "", "", "", false
	}

	for _, att := range attResp.Items {
		if att.VnicId == nil || *att.VnicId == "" {
			continue
		}
		vnicResp, err := pc.vnet.GetVnic(ctx, core.GetVnicRequest{
			VnicId: att.VnicId,
		})
		if err != nil {
			continue
		}
		var pub, priv, ipv6 string
		if vnicResp.Vnic.PublicIp != nil {
			pub = *vnicResp.Vnic.PublicIp
		}
		if vnicResp.Vnic.PrivateIp != nil {
			priv = *vnicResp.Vnic.PrivateIp
		}
		if len(vnicResp.Vnic.Ipv6Addresses) > 0 {
			ipv6 = strings.Join(vnicResp.Vnic.Ipv6Addresses, ", ")
		} else if expectIPv6 {
			if v6Resp, v6Err := pc.vnet.ListIpv6s(ctx, core.ListIpv6sRequest{VnicId: att.VnicId}); v6Err == nil && len(v6Resp.Items) > 0 {
				var addrs []string
				for _, item := range v6Resp.Items {
					if item.IpAddress != nil && *item.IpAddress != "" {
						addrs = append(addrs, *item.IpAddress)
					}
				}
				ipv6 = strings.Join(addrs, ", ")
			}
		}

		hasIPv4 := pub != "" || priv != ""
		if hasIPv4 && (!expectIPv6 || ipv6 != "") {
			return pub, priv, ipv6, true
		}
		if hasIPv4 || ipv6 != "" {
			return pub, priv, ipv6, false
		}
	}
	return "", "", "", false
}
