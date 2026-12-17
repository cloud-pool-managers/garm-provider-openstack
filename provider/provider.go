// Copyright 2023 Cloudbase Solutions SRL
//
//    Licensed under the Apache License, Version 2.0 (the "License"); you may
//    not use this file except in compliance with the License. You may obtain
//    a copy of the License at
//
//         http://www.apache.org/licenses/LICENSE-2.0
//
//    Unless required by applicable law or agreed to in writing, software
//    distributed under the License is distributed on an "AS IS" BASIS, WITHOUT
//    WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the
//    License for the specific language governing permissions and limitations
//    under the License.

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/gophercloud/gophercloud/v2/openstack/image/v2/images"

	execution "github.com/cloudbase/garm-provider-common/execution/v0.1.0"
	"github.com/cloudbase/garm-provider-common/params"

	"github.com/cloudbase/garm-provider-openstack/client"
	"github.com/cloudbase/garm-provider-openstack/config"
	"github.com/cloudbase/garm-provider-openstack/internal/winedit"
)

var _ execution.ExternalProvider = &openstackProvider{}

var Version = "v0.0.0-unknown"

const (
	controllerIDTagName = "garm-controller-id"
	poolIDTagName       = "garm-pool-id"
)

// GARM reserves pending states for its own lifecycle tracking.
var statusMap = map[string]params.InstanceStatus{
	"ACTIVE":  params.InstanceRunning,
	"SHUTOFF": params.InstanceStopped,
	"ERROR":   params.InstanceError,
}

var addrTypeMap = map[string]params.AddressType{
	"fixed":    params.PrivateAddress,
	"floating": params.PublicAddress,
}

// OfflineEditor rewrites the runner name inside the root volume before its
// first boot (offline_hostname): the Windows SYSTEM hive editor. Tests replace
// it; a nil editor makes the extra spec refuse at run time, before any volume
// exists.
var OfflineEditor client.Editor = winedit.Editor{}

func NewOpenStackProvider(ctx context.Context, configPath, controllerID string) (execution.ExternalProvider, error) {
	conf, err := config.NewConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("error loading config: %w", err)
	}

	cli, err := client.NewClient(ctx, conf, controllerID)
	if err != nil {
		return nil, fmt.Errorf("failed to get client: %w", err)
	}
	return &openstackProvider{
		cfg:          conf,
		controllerID: controllerID,
		cli:          cli,
	}, nil
}

type openstackProvider struct {
	cfg          *config.Config
	cli          *client.OpenstackClient
	controllerID string
}

func openstackServerToInstance(srv client.ServerWithExt) params.ProviderInstance {
	addresses := []params.Address{}
	for _, val := range srv.Addresses {
		addrs, ok := val.([]interface{})
		if !ok {
			continue
		}
		for _, addr := range addrs {
			addrDetails, ok := addr.(map[string]interface{})
			if !ok {
				continue
			}
			address := addrDetails["addr"]
			addrType := addrDetails["OS-EXT-IPS:type"]
			if addrType == nil || address == nil {
				continue
			}
			addrAsStr, ok := address.(string)
			if !ok {
				continue
			}
			addrTypeAsStr, ok := addrType.(string)
			if !ok {
				continue
			}

			if addrTypeAsStr != "fixed" && addrTypeAsStr != "floating" {
				continue
			}
			addresses = append(addresses, params.Address{
				Address: addrAsStr,
				Type:    addrTypeMap[addrTypeAsStr],
			})
		}
	}

	arch := srv.Metadata["os_arch"]
	osType := srv.Metadata["os_type"]
	osName := srv.Metadata["os_name"]
	osVersion := srv.Metadata["os_version"]
	status, ok := statusMap[srv.Status]
	if !ok {
		status = params.InstanceStatusUnknown
	}
	instance := params.ProviderInstance{
		ProviderID: srv.ID,
		Name:       srv.Name,
		OSArch:     params.OSArch(arch),
		OSType:     params.OSType(osType),
		Status:     status,
		OSName:     osName,
		OSVersion:  osVersion,
		Addresses:  addresses,
	}

	if srv.Status == "ERROR" {
		if fault, err := json.Marshal(srv.Fault); err == nil && srv.Fault.Message != "" {
			instance.ProviderFault = fault
		}
	}

	return instance
}

// CreateInstance creates a new compute instance in the provider.
func (a *openstackProvider) CreateInstance(ctx context.Context, bootstrapParams params.BootstrapInstance) (params.ProviderInstance, error) {
	if err := requireJIT(bootstrapParams); err != nil {
		return params.ProviderInstance{}, err
	}
	spec, err := NewMachineSpec(bootstrapParams, a.cfg, a.controllerID)
	if err != nil {
		return params.ProviderInstance{}, fmt.Errorf("failed to build machine spec: %w", err)
	}
	flavor, err := a.cli.GetFlavor(ctx, spec.Flavor)
	if err != nil {
		return params.ProviderInstance{}, fmt.Errorf("failed to resolve flavor %s: %w", bootstrapParams.Flavor, err)
	}

	net, err := a.cli.GetNetwork(ctx, spec.NetworkID)
	if err != nil {
		return params.ProviderInstance{}, fmt.Errorf("failed to resolve network %s: %w", spec.NetworkID, err)
	}

	image, err := a.cli.GetImage(ctx, spec.Image, spec.ImageVisibility)
	if err != nil {
		return params.ProviderInstance{}, fmt.Errorf("failed to resolve image info: %w", err)
	}

	// verify owner
	if len(spec.AllowedImageOwners) > 0 {
		allowed := false
		for _, owner := range spec.AllowedImageOwners {
			if owner == image.Owner {
				allowed = true
				break
			}
		}
		if !allowed {
			return params.ProviderInstance{}, fmt.Errorf("image owner %s is not allowed, allowed owners: %v", image.Owner, spec.AllowedImageOwners)
		}
	}

	spec.SetSpecFromImage(*image)

	srvCreateOpts, err := spec.GetServerCreateOpts(*flavor, *net, *image)
	if err != nil {
		return params.ProviderInstance{}, fmt.Errorf("failed to get server create options: %w", err)
	}

	var srv client.ServerWithExt
	var fallbackNote string
	if spec.OfflineHostname {
		if OfflineEditor == nil {
			return params.ProviderInstance{}, errors.New("offline_hostname: this build has no disk editor")
		}
		serverID, err := client.OwnServerID(ctx, a.cfg.ProviderServerID, a.cfg.MetadataURL)
		if err != nil {
			return params.ProviderInstance{}, fmt.Errorf("offline_hostname: %w", err)
		}
		off := client.OfflineSpec{
			RunnerName:       spec.BootstrapParams.Name,
			SnapshotID:       spec.BootSourceSnapshotID,
			VolumeType:       spec.StorageBackend,
			Metadata:         spec.Properties,
			ProviderServerID: serverID,
			Editor:           OfflineEditor,
			Devices:          client.ByIDOpener{},
		}
		if spec.bootDiskSizeSet {
			off.SizeGB = int(spec.BootDiskSize)
		}
		srv, err = a.cli.CreateServerFromOfflineEditedVolume(ctx, srvCreateOpts, off, client.WithActiveTimeout(spec.CreateTimeout))
		if err != nil {
			return params.ProviderInstance{}, fmt.Errorf("failed to create server with offline rename: %w", err)
		}
		return openstackServerToInstance(srv), nil
	}
	if !spec.BootFromVolume {
		srv, err = a.cli.CreateServerFromImage(ctx, srvCreateOpts, client.WithActiveTimeout(spec.CreateTimeout))
		if err != nil {
			return params.ProviderInstance{}, fmt.Errorf("failed to create server: %w", err)
		}
	} else if own, note, ok := a.ownBootVolume(ctx, spec, *image); ok {
		srv, err = a.cli.CreateServerFromOwnVolume(ctx, srvCreateOpts, own, client.WithActiveTimeout(spec.CreateTimeout))
		if err != nil {
			return params.ProviderInstance{}, fmt.Errorf("failed to create server: %w", err)
		}
	} else {
		fallbackNote = note
		// The durable, operator-visible record of the fallback is a property of the
		// server itself (GARM discards the provider's stderr on success and
		// overwrites provider_fault). The map is copied: spec.Properties is shared.
		meta := make(map[string]string, len(srvCreateOpts.Metadata)+1)
		for k, v := range srvCreateOpts.Metadata {
			meta[k] = v
		}
		meta[UntaggedMetadataKey] = untaggedValue(note)
		srvCreateOpts.Metadata = meta
		createOption, err := spec.GetBootFromVolumeOpts(srvCreateOpts)
		if err != nil {
			return params.ProviderInstance{}, fmt.Errorf("failed to get boot from volume create options: %w", err)
		}
		srv, err = a.cli.CreateServerFromVolume(ctx, createOption, spec.BootstrapParams.Name, client.WithActiveTimeout(spec.CreateTimeout))
		if err != nil {
			return params.ProviderInstance{}, fmt.Errorf("failed to create server: %w", err)
		}
	}
	inst := openstackServerToInstance(srv)
	if fallbackNote != "" {
		// The provider_fault is transient: GARM overwrites it on the first status
		// callback or heartbeat (database/sql/instances.go assigns it
		// unconditionally), and GARM discards the provider's stderr when the call
		// succeeds. The durable signal is the UntaggedMetadataKey property set on
		// the server above.
		inst.ProviderFault = []byte(fallbackNote)
	}
	return inst, nil
}

// ownBootVolume returns the spec of the boot volume this provider creates
// itself (tagged, so the garbage collector can find it if it leaks). It
// reports false, with a note for the operator, when the GARM host's server id
// is unknown or the lock directory unusable: the volume could not be stamped
// or protected, so the create falls back to the untagged volume Nova builds.
func (a *openstackProvider) ownBootVolume(ctx context.Context, spec *machineSpec, img images.Image) (client.BootVolumeSpec, string, bool) {
	if err := client.CheckBootLocks(); err != nil {
		return client.BootVolumeSpec{}, fallbackMessage(err), false
	}
	hostID, err := client.OwnServerIDRetry(ctx, a.cfg.ProviderServerID, a.cfg.MetadataURL)
	if err != nil {
		return client.BootVolumeSpec{}, fallbackMessage(err), false
	}
	own := client.BootVolumeSpec{
		RunnerName:       spec.BootstrapParams.Name,
		SnapshotID:       spec.BootSourceSnapshotID,
		VolumeType:       spec.StorageBackend,
		Metadata:         spec.Properties,
		ProviderServerID: hostID,
		VolumeTimeout:    spec.CreateTimeout,
		Timeout:          spec.CreateTimeout,
	}
	if own.SnapshotID == "" {
		own.ImageID = img.ID
	}
	if own.SnapshotID == "" || spec.bootDiskSizeSet {
		own.SizeGB = int(spec.BootDiskSize)
	}
	return own, "", true
}

// fallbackMessage words the fallback to the untagged Nova-built boot volume. It
// is logged and returned as the instance's provider_fault.
func fallbackMessage(err error) string {
	msg := fallbackPrefix + err.Error()
	log.Printf("garm-provider-openstack: %s", msg)
	return msg
}

const fallbackPrefix = "boot volume NOT tagged: the provider fell back to the volume Nova builds, which nothing can garbage collect if the build aborts: "

// UntaggedMetadataKey is the server property that records a fallback to the
// untagged Nova-built boot volume. Its value is "untagged:<short reason>".
const UntaggedMetadataKey = "garm-boot-volume"

// maxUntaggedValue keeps the property value well under Nova's 255-character
// metadata limit.
const maxUntaggedValue = 200

// untaggedValue is "untagged:" and the reason of note, reduced to printable
// ASCII and cut to maxUntaggedValue bytes.
func untaggedValue(note string) string {
	reason := strings.TrimPrefix(note, fallbackPrefix)
	b := make([]byte, 0, maxUntaggedValue)
	b = append(b, "untagged:"...)
	for i := 0; i < len(reason) && len(b) < maxUntaggedValue; i++ {
		c := reason[i]
		if c < 0x20 || c > 0x7e {
			c = '?'
		}
		b = append(b, c)
	}
	return string(b)
}

// Delete instance will delete the instance in a provider.
func (a *openstackProvider) DeleteInstance(ctx context.Context, instance string) error {
	if err := a.cli.DeleteServer(ctx, instance, true); err != nil {
		return fmt.Errorf("failed to delete server: %w", err)
	}
	return nil
}

// GetInstance will return details about one instance.
func (a *openstackProvider) GetInstance(ctx context.Context, instance string) (params.ProviderInstance, error) {
	srv, err := a.cli.GetServer(ctx, instance)
	if err != nil {
		return params.ProviderInstance{}, fmt.Errorf("failed to get server: %w", err)
	}
	return openstackServerToInstance(srv), nil
}

// ListInstances will list all instances for a provider.
func (a *openstackProvider) ListInstances(ctx context.Context, poolID string) ([]params.ProviderInstance, error) {
	servers, err := a.cli.ListServers(ctx, poolID)
	if err != nil {
		return nil, fmt.Errorf("failed to list servers: %w", err)
	}

	ret := make([]params.ProviderInstance, len(servers))
	for idx, srv := range servers {
		ret[idx] = openstackServerToInstance(srv)
	}
	return ret, nil
}

// RemoveAllInstances will remove all instances created by this provider.
func (a *openstackProvider) RemoveAllInstances(ctx context.Context) error {
	return nil
}

// Stop shuts down the instance.
func (a *openstackProvider) Stop(ctx context.Context, instance string, force bool) error {
	if err := a.cli.StopServer(ctx, instance); err != nil {
		return fmt.Errorf("failed to stop server: %w", err)
	}
	return nil
}

// Start boots up an instance.
func (a *openstackProvider) Start(ctx context.Context, instance string) error {
	if err := a.cli.StartServer(ctx, instance); err != nil {
		return fmt.Errorf("failed to start server: %w", err)
	}
	return nil
}

// GetVersion returns the version of the provider.
func (a *openstackProvider) GetVersion(ctx context.Context) string {
	return Version
}
