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
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cloudbase/garm-provider-common/cloudconfig"
	"github.com/cloudbase/garm-provider-common/params"
	"github.com/cloudbase/garm-provider-common/util"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/gophercloud/gophercloud/v2/openstack/image/v2/images"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/networks"
	"github.com/invopop/jsonschema"
	"github.com/xeipuuv/gojsonschema"

	"github.com/cloudbase/garm-provider-openstack/client"
	"github.com/cloudbase/garm-provider-openstack/config"
)

var defaultBootDiskSize int64 = 50

// errJITRequired is returned for a bootstrap that is not a JIT one. The
// non-JIT templates of garm-provider-common run `config.sh --token ...` and
// `config.cmd --token ... --windowslogonpassword ...`, which puts the GitHub
// registration token (and the Windows logon password) on a command line,
// visible in the process table and in the boot log.
var errJITRequired = errors.New("this provider requires JIT runners: the bootstrap has jit_config_enabled=false, whose cloud-init puts the runner registration token (and on Windows the logon password) on a command line; enable JIT runners on the GARM pool")

// requireJIT refuses any bootstrap that would render a registration token or
// a logon password into the runner's user data command lines.
func requireJIT(b params.BootstrapInstance) error {
	if !b.JitConfigEnabled {
		return errJITRequired
	}
	return nil
}

type ToolFetchFunc func(osType params.OSType, osArch params.OSArch, tools []params.RunnerApplicationDownload) (params.RunnerApplicationDownload, error)

type GetCloudConfigFunc func(bootstrapParams params.BootstrapInstance, tools params.RunnerApplicationDownload, runnerName string) (string, error)

var (
	DefaultToolFetch      ToolFetchFunc      = util.GetTools
	DefaultGetCloudconfig GetCloudConfigFunc = cloudconfig.GetCloudConfig
)

type extraSpecs struct {
	SecurityGroups     []string `json:"security_groups,omitempty"`
	AllowedImageOwners []string `json:"allowed_image_owners,omitempty" jsonschema:"description=A list of image owners to allow when creating the instance. If not specified, all images will be allowed."`
	ImageVisibility    string   `json:"image_visibility,omitempty" jsonschema:"description=The visibility of the image to use."`
	NetworkID          string   `json:"network_id,omitempty" jsonschema:"description=The tenant network to which runners will be connected to."`
	StorageBackend     string   `json:"storage_backend,omitempty" jsonschema:"description=The cinder backend to use when creating volumes."`
	BootFromVolume     *bool    `json:"boot_from_volume,omitempty" jsonschema:"description=Whether to boot from volume or not. Use this option if the root disk size defined by the flavor is not enough."`
	BootDiskSize       *int64   `json:"boot_disk_size,omitempty" jsonschema:"description=The size of the root disk in GB. Default is 50 GB."`
	UseConfigDrive     *bool    `json:"use_config_drive,omitempty" jsonschema:"description=Use config drive."`
	EnableBootDebug    *bool    `json:"enable_boot_debug,omitempty" jsonschema:"description=Enable cloud-init debug mode. Adds 'set -x' into the cloud-init script."`
	DisableUpdates     *bool    `json:"disable_updates,omitempty" jsonschema:"description=Disable automatic updates on the VM."`
	ExtraPackages      []string `json:"extra_packages,omitempty" jsonschema:"description=Extra packages to install on the VM."`
	CreateTimeout      *int64   `json:"create_timeout_seconds,omitempty" jsonschema:"description=Seconds to wait for the server to reach ACTIVE. Default is 120. With boot from volume the provider also waits up to this long for the boot volume to become available (5 minutes when unset): the two waits are separate, so the worst case is twice this value. Raise it for boot from volume with large disks.,minimum=1"`
	BootSourceSnapshot string   `json:"boot_source_snapshot_id,omitempty" jsonschema:"description=The ID (UUID) of a Cinder volume snapshot to boot from. Each runner's root volume is created from this snapshot instead of from the pool image. Requires boot_from_volume to be true."`
	OfflineHostname    *bool    `json:"offline_hostname,omitempty" jsonschema:"description=Rename the runner offline: its root volume is created from boot_source_snapshot_id, attached to the GARM host, edited there (hostname written into the Windows registry) and only then booted. Saves the rename reboot. Requires boot_from_volume and boot_source_snapshot_id."`
	// The Cloudconfig struct from common package
	cloudconfig.CloudConfigSpec
}

func generateJSONSchema() *jsonschema.Schema {
	reflector := jsonschema.Reflector{
		AllowAdditionalProperties: false,
	}
	// Reflect the extraSpecs struct
	schema := reflector.Reflect(extraSpecs{})

	return schema
}

func jsonSchemaValidation(schema json.RawMessage) error {
	jsonSchema := generateJSONSchema()
	schemaLoader := gojsonschema.NewGoLoader(jsonSchema)
	extraSpecsLoader := gojsonschema.NewBytesLoader(schema)
	result, err := gojsonschema.Validate(schemaLoader, extraSpecsLoader)
	if err != nil {
		return fmt.Errorf("failed to validate schema: %w", err)
	}
	if !result.Valid() {
		return fmt.Errorf("schema validation failed: %s", result.Errors())
	}
	return nil
}

func extraSpecsFromBootstrapData(data params.BootstrapInstance) (extraSpecs, error) {
	if len(data.ExtraSpecs) == 0 {
		return extraSpecs{}, nil
	}

	var spec extraSpecs
	if err := jsonSchemaValidation(data.ExtraSpecs); err != nil {
		return extraSpecs{}, fmt.Errorf("failed to validate extra specs: %w", err)
	}
	if err := json.Unmarshal(data.ExtraSpecs, &spec); err != nil {
		return extraSpecs{}, fmt.Errorf("failed to unmarshal extra_specs: %w", err)
	}

	return spec, nil
}

func getTags(controllerID, poolID string) []string {
	return []string{
		fmt.Sprintf("%s=%s", poolIDTagName, poolID),
		fmt.Sprintf("%s=%s", controllerIDTagName, controllerID),
	}
}

func getProperties(data params.BootstrapInstance, controllerID string) map[string]string {
	ret := map[string]string{
		"os_arch":           string(data.OSArch),
		"os_type":           string(data.OSType),
		poolIDTagName:       data.PoolID,
		controllerIDTagName: controllerID,
	}

	return ret
}

func NewMachineSpec(data params.BootstrapInstance, cfg *config.Config, controllerID string) (*machineSpec, error) {
	if cfg == nil {
		return nil, fmt.Errorf("invalid config")
	}

	var tools params.RunnerApplicationDownload
	var err error
	if data.OSType == osOpenBSD {
		tools, err = openBSDTools(cfg, data.OSArch)
	} else {
		tools, err = DefaultToolFetch(data.OSType, data.OSArch, data.Tools)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get tools: %s", err)
	}

	extraSpec, err := extraSpecsFromBootstrapData(data)
	if err != nil {
		return nil, fmt.Errorf("failed to get extra specs: %w", err)
	}

	bootDiskSize := defaultBootDiskSize
	bootDiskSizeSet := false
	if cfg.BootDiskSize != nil {
		bootDiskSize = *cfg.BootDiskSize
		bootDiskSizeSet = true
	}

	if cfg.DisableUpdatesOnBoot {
		data.UserDataOptions.DisableUpdatesOnBoot = true
	}

	if cfg.EnableBootDebug {
		data.UserDataOptions.EnableBootDebug = true
	}

	spec := &machineSpec{
		StorageBackend:     cfg.DefaultStorageBackend,
		SecurityGroups:     cfg.DefaultSecurityGroups,
		AllowedImageOwners: cfg.AllowedImageOwners,
		ImageVisibility:    cfg.ImageVisibility,
		NetworkID:          cfg.DefaultNetworkID,
		BootFromVolume:     cfg.BootFromVolume,
		BootDiskSize:       bootDiskSize,
		bootDiskSizeSet:    bootDiskSizeSet,
		UseConfigDrive:     cfg.UseConfigDrive,
		Flavor:             data.Flavor,
		Image:              data.Image,
		Tools:              tools,
		Tags:               getTags(controllerID, data.PoolID),
		BootstrapParams:    data,
		Properties:         getProperties(data, controllerID),
		ExtraPackages:      extraSpec.ExtraPackages,
	}
	spec.MergeExtraSpecs(extraSpec)

	if err := spec.Validate(); err != nil {
		return nil, fmt.Errorf("failed to validate spec: %w", err)
	}

	return spec, nil
}

type machineSpec struct {
	StorageBackend     string
	SecurityGroups     []string
	AllowedImageOwners []string
	ImageVisibility    string
	NetworkID          string
	BootFromVolume     bool
	BootDiskSize       int64
	// bootDiskSizeSet records that BootDiskSize came from the config or the
	// extra specs rather than from the built-in default.
	bootDiskSizeSet bool
	UseConfigDrive  bool
	Flavor          string
	Image           string
	DisableUpdates  bool
	CreateTimeout   time.Duration
	// BootSourceSnapshotID, when set, makes the root volume a clone of this
	// Cinder snapshot instead of a conversion of the pool image.
	BootSourceSnapshotID string
	// OfflineHostname renames the runner on its root volume before the first
	// boot; it requires BootFromVolume and BootSourceSnapshotID.
	OfflineHostname bool
	ExtraPackages   []string
	Tools           params.RunnerApplicationDownload
	Tags            []string
	Properties      map[string]string
	BootstrapParams params.BootstrapInstance
}

func (m *machineSpec) Validate() error {
	if m.NetworkID == "" {
		return fmt.Errorf("missing network ID")
	}

	if m.BootFromVolume {
		if m.BootDiskSize == 0 {
			return fmt.Errorf("boot from volume is enabled, and boot disk size is 0")
		}
	}

	if m.BootSourceSnapshotID != "" {
		if !m.BootFromVolume {
			return fmt.Errorf("boot_source_snapshot_id requires boot_from_volume to be true")
		}
		if !client.IsUUID(m.BootSourceSnapshotID) {
			return fmt.Errorf("boot_source_snapshot_id is not a valid UUID")
		}
	}

	if m.OfflineHostname {
		if !m.BootFromVolume {
			return fmt.Errorf("offline_hostname requires boot_from_volume to be true")
		}
		if m.BootSourceSnapshotID == "" {
			return fmt.Errorf("offline_hostname requires boot_source_snapshot_id")
		}
	}

	if m.OfflineHostname && m.BootstrapParams.OSType == osOpenBSD {
		return fmt.Errorf("offline_hostname is only for Windows runners")
	}

	if m.Flavor == "" {
		return fmt.Errorf("missing flavor")
	}

	if m.Image == "" {
		return fmt.Errorf("missing image")
	}

	if len(m.Tags) == 0 {
		return fmt.Errorf("missing tags; at least the controller ID and pool ID must be set")
	}

	if m.Tools.DownloadURL == nil {
		return fmt.Errorf("missing tools")
	}

	if m.BootstrapParams.Name == "" {
		return fmt.Errorf("missing bootstrap params")
	}
	return nil
}

// SetSpecFromImage looks for aditional info in the image metadata that can be set
// on a machine for later retrieval.
func (m *machineSpec) SetSpecFromImage(img images.Image) {
	if os_name, ok := img.Properties["os_distro"]; ok {
		val, ok := os_name.(string)
		if ok {
			m.Properties["os_name"] = val
		}
	}

	if os_version, ok := img.Properties["os_version"]; ok {
		val, ok := os_version.(string)
		if ok {
			m.Properties["os_version"] = val
		}
	}
}

func (m *machineSpec) MergeExtraSpecs(spec extraSpecs) {
	if spec.StorageBackend != "" {
		m.StorageBackend = spec.StorageBackend
	}

	if spec.BootDiskSize != nil {
		m.BootDiskSize = *spec.BootDiskSize
		m.bootDiskSizeSet = true
	}

	if spec.BootFromVolume != nil {
		m.BootFromVolume = *spec.BootFromVolume
	}

	if spec.NetworkID != "" {
		m.NetworkID = spec.NetworkID
	}

	if len(spec.SecurityGroups) > 0 {
		m.SecurityGroups = spec.SecurityGroups
	}

	if spec.UseConfigDrive != nil {
		m.UseConfigDrive = *spec.UseConfigDrive
	}

	if spec.AllowedImageOwners != nil {
		m.AllowedImageOwners = spec.AllowedImageOwners
	}

	if spec.EnableBootDebug != nil {
		m.BootstrapParams.UserDataOptions.EnableBootDebug = *spec.EnableBootDebug
	}

	if spec.DisableUpdates != nil {
		m.DisableUpdates = *spec.DisableUpdates
	}

	if spec.BootSourceSnapshot != "" {
		m.BootSourceSnapshotID = spec.BootSourceSnapshot
	}

	if spec.OfflineHostname != nil {
		m.OfflineHostname = *spec.OfflineHostname
	}

	if spec.CreateTimeout != nil {
		m.CreateTimeout = time.Duration(*spec.CreateTimeout) * time.Second
	}

	// an empty visibility in the extra specs should not override the
	// the config's visibility
	if config.IsValidVisibility(spec.ImageVisibility) {
		m.ImageVisibility = spec.ImageVisibility
	}
}

func (m *machineSpec) ComposeUserData() ([]byte, error) {
	if err := requireJIT(m.BootstrapParams); err != nil {
		return nil, err
	}
	bootstrapParams := m.BootstrapParams
	bootstrapParams.UserDataOptions.DisableUpdatesOnBoot = m.DisableUpdates
	bootstrapParams.UserDataOptions.ExtraPackages = m.ExtraPackages
	bootstrapParams.UserDataOptions.EnableBootDebug = m.BootstrapParams.UserDataOptions.EnableBootDebug
	if bootstrapParams.OSType == params.Linux {
		specs, err := withTokenSafeInstallTemplate(bootstrapParams, m.Tools)
		if err != nil {
			return nil, fmt.Errorf("failed to prepare the runner install template: %w", err)
		}
		bootstrapParams.ExtraSpecs = specs
	}
	switch m.BootstrapParams.OSType {
	case params.Linux, params.Windows:
		udata, err := cloudconfig.GetCloudConfig(bootstrapParams, m.Tools, bootstrapParams.Name)
		if err != nil {
			return nil, fmt.Errorf("failed to generate userdata: %w", err)
		}
		if m.BootstrapParams.OSType == params.Linux {
			udata, err = privateInstallScript(udata)
			if err != nil {
				return nil, fmt.Errorf("failed to restrict the install script: %w", err)
			}
		}
		if m.DisableUpdates && m.BootstrapParams.OSType == params.Linux {
			udata, err = quiesceApt(udata)
			if err != nil {
				return nil, fmt.Errorf("failed to disable background apt jobs: %w", err)
			}
		}
		return []byte(udata), nil
	case osOpenBSD:
		return composeOpenBSDUserData(bootstrapParams, m.Tools)
	}
	return nil, fmt.Errorf("unsupported OS type for cloud config: %s", bootstrapParams.OSType)
}

func (m *machineSpec) GetServerCreateOpts(flavor flavors.Flavor, net networks.Network, img images.Image) (servers.CreateOpts, error) {
	udata, err := m.ComposeUserData()
	if err != nil {
		return servers.CreateOpts{}, fmt.Errorf("failed to get user data: %w", err)
	}
	return servers.CreateOpts{
		Name:           m.BootstrapParams.Name,
		ImageRef:       img.ID,
		FlavorRef:      flavor.ID,
		SecurityGroups: m.SecurityGroups,
		Networks: []servers.Network{
			{
				UUID: net.ID,
			},
		},
		Metadata:    m.Properties,
		ConfigDrive: &m.UseConfigDrive,
		Tags:        m.Tags,
		UserData:    udata,
	}, nil
}

func (m *machineSpec) GetBootFromVolumeOpts(srvOpts servers.CreateOpts) (servers.CreateOpts, error) {
	rootDisk := servers.BlockDevice{
		BootIndex:           0,
		DeleteOnTermination: true,
		DestinationType:     servers.DestinationVolume,
		SourceType:          servers.SourceImage,
		UUID:                srvOpts.ImageRef,
		VolumeSize:          int(m.BootDiskSize),
	}
	if m.BootSourceSnapshotID != "" {
		// The root volume is cloned from a Cinder snapshot. Nova's api-ref
		// says imageRef "is not required in case of boot from volume", so
		// it is cleared: the snapshot carries the image metadata.
		rootDisk.SourceType = servers.SourceSnapshot
		rootDisk.UUID = m.BootSourceSnapshotID
		srvOpts.ImageRef = ""
		if !m.bootDiskSizeSet {
			// volume_size is omitted when zero; Nova then uses the
			// snapshot's size instead of the 50 GB built-in default.
			rootDisk.VolumeSize = 0
		}
	}
	if m.StorageBackend != "" {
		rootDisk.VolumeType = m.StorageBackend
	}
	srvOpts.BlockDevice = []servers.BlockDevice{rootDisk}
	return srvOpts, nil
}

func Ptr[T any](v T) *T {
	return &v
}
