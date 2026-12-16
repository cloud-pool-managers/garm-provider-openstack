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
	"regexp"
	"testing"

	"github.com/cloudbase/garm-provider-common/params"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/stretchr/testify/assert"

	"github.com/cloudbase/garm-provider-openstack/config"
)

// canonicalUUID is an oracle independent of client.IsUUID for the fuzz test.
var canonicalUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const testSnapshotID = "3f1c9a52-7b8e-4c0d-9a41-0e2d5b6c7f88"

func snapshotTestData(extraSpecs string) params.BootstrapInstance {
	return params.BootstrapInstance{
		Name:          "test-instance",
		InstanceToken: "test-token",
		OSArch:        params.Amd64,
		OSType:        params.Windows,
		Flavor:        "m1.small",
		Image:         "win-2022",
		PoolID:        "test-pool",
		// The provider refuses non-JIT bootstraps (token on a command line).
		JitConfigEnabled: true,
		Tools: []params.RunnerApplicationDownload{
			{
				OS:                Ptr("win"),
				Architecture:      Ptr("x64"),
				DownloadURL:       Ptr("http://test.com"),
				Filename:          Ptr("runner.zip"),
				SHA256Checksum:    Ptr("sha256:1123"),
				TempDownloadToken: Ptr("test-token"),
			},
		},
		ExtraSpecs: json.RawMessage(extraSpecs),
	}
}

func newSnapshotTestSpec(t *testing.T, extraSpecs string) (*machineSpec, error) {
	t.Helper()
	data := snapshotTestData(extraSpecs)
	old := DefaultToolFetch
	DefaultToolFetch = func(params.OSType, params.OSArch, []params.RunnerApplicationDownload) (params.RunnerApplicationDownload, error) {
		return data.Tools[0], nil
	}
	t.Cleanup(func() { DefaultToolFetch = old })
	cfg := &config.Config{DefaultNetworkID: "network"}
	return NewMachineSpec(data, cfg, "controllerID")
}

func TestBootSourceSnapshotBlockDevice(t *testing.T) {
	spec, err := newSnapshotTestSpec(t, `{
		"boot_from_volume": true,
		"boot_disk_size": 80,
		"storage_backend": "ceph",
		"boot_source_snapshot_id": "`+testSnapshotID+`"
	}`)
	assert.NoError(t, err)

	srvOpts := servers.CreateOpts{Name: "runner", ImageRef: "image-id", FlavorRef: "flavor-id"}
	got, err := spec.GetBootFromVolumeOpts(srvOpts)
	assert.NoError(t, err)
	assert.Empty(t, got.ImageRef, "imageRef is not required for boot from volume")
	if assert.Len(t, got.BlockDevice, 1) {
		bd := got.BlockDevice[0]
		assert.Equal(t, servers.SourceSnapshot, bd.SourceType)
		assert.Equal(t, testSnapshotID, bd.UUID)
		assert.Equal(t, servers.DestinationVolume, bd.DestinationType)
		assert.Equal(t, 0, bd.BootIndex)
		assert.True(t, bd.DeleteOnTermination)
		assert.Equal(t, 80, bd.VolumeSize)
		assert.Equal(t, "ceph", bd.VolumeType)
	}
}

func TestBootSourceSnapshotWithoutBackendHasNoVolumeType(t *testing.T) {
	spec, err := newSnapshotTestSpec(t, `{
		"boot_from_volume": true,
		"boot_source_snapshot_id": "`+testSnapshotID+`"
	}`)
	assert.NoError(t, err)
	got, err := spec.GetBootFromVolumeOpts(servers.CreateOpts{ImageRef: "image-id"})
	assert.NoError(t, err)
	if assert.Len(t, got.BlockDevice, 1) {
		assert.Empty(t, got.BlockDevice[0].VolumeType)
		assert.Equal(t, 0, got.BlockDevice[0].VolumeSize, "Nova uses the snapshot's size")
	}
}

func TestBootSourceSnapshotExplicitSizeFromConfig(t *testing.T) {
	data := snapshotTestData(`{"boot_from_volume": true, "boot_source_snapshot_id": "` + testSnapshotID + `"}`)
	old := DefaultToolFetch
	DefaultToolFetch = func(params.OSType, params.OSArch, []params.RunnerApplicationDownload) (params.RunnerApplicationDownload, error) {
		return data.Tools[0], nil
	}
	defer func() { DefaultToolFetch = old }()
	size := int64(120)
	spec, err := NewMachineSpec(data, &config.Config{DefaultNetworkID: "network", BootDiskSize: &size}, "controllerID")
	assert.NoError(t, err)
	got, err := spec.GetBootFromVolumeOpts(servers.CreateOpts{})
	assert.NoError(t, err)
	if assert.Len(t, got.BlockDevice, 1) {
		assert.Equal(t, 120, got.BlockDevice[0].VolumeSize)
	}
}

func TestBootSourceSnapshotRequiresBootFromVolume(t *testing.T) {
	for _, specs := range []string{
		`{"boot_source_snapshot_id": "` + testSnapshotID + `"}`,
		`{"boot_from_volume": false, "boot_source_snapshot_id": "` + testSnapshotID + `"}`,
	} {
		_, err := newSnapshotTestSpec(t, specs)
		if assert.Error(t, err, specs) {
			assert.Contains(t, err.Error(), "requires boot_from_volume")
		}
	}
}

func TestBootSourceSnapshotRejectsNonUUID(t *testing.T) {
	for _, id := range []string{
		"not-a-uuid",
		testSnapshotID + "0",
		"3f1c9a52-7b8e-4c0d-9a41-0e2d5b6c7f8g",
		"3f1c9a527b8e4c0d9a410e2d5b6c7f88",
		`3f1c9a52-7b8e-4c0d-9a41-0e2d5b6c7f88\", \"x\": \"y`,
		" " + testSnapshotID,
	} {
		_, err := newSnapshotTestSpec(t, `{"boot_from_volume": true, "boot_source_snapshot_id": "`+id+`"}`)
		assert.Error(t, err, id)
	}
}

func TestBootFromVolumeWithoutSnapshotKeepsImageSource(t *testing.T) {
	spec, err := newSnapshotTestSpec(t, `{"boot_from_volume": true, "boot_disk_size": 80}`)
	assert.NoError(t, err)
	got, err := spec.GetBootFromVolumeOpts(servers.CreateOpts{ImageRef: "image-id"})
	assert.NoError(t, err)
	assert.Equal(t, "image-id", got.ImageRef)
	if assert.Len(t, got.BlockDevice, 1) {
		assert.Equal(t, servers.SourceImage, got.BlockDevice[0].SourceType)
		assert.Equal(t, "image-id", got.BlockDevice[0].UUID)
	}
}

// FuzzExtraSpecsFromBootstrapData feeds arbitrary bytes to the extra specs
// parser: it must never panic, and anything it accepts must satisfy the
// boot_source_snapshot_id contract once validated.
func FuzzExtraSpecsFromBootstrapData(f *testing.F) {
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"boot_from_volume": true, "boot_source_snapshot_id": "` + testSnapshotID + `"}`))
	f.Add([]byte(`{"boot_from_volume":true,"boot_source_snapshot_id":"x"}`))
	f.Add([]byte(`{"boot_source_snapshot_id": 5}`))
	f.Add([]byte(`{"boot_source_snapshot_id": "x", "unknown": 1}`))
	f.Add([]byte(`[`))
	f.Fuzz(func(t *testing.T, data []byte) {
		spec, err := extraSpecsFromBootstrapData(params.BootstrapInstance{ExtraSpecs: json.RawMessage(data)})
		if err != nil {
			return
		}
		m := &machineSpec{
			BootDiskSize: 50,
			NetworkID:    "network",
			Flavor:       "m1.small",
			Image:        "win-2022",
			Tags:         []string{"tag"},
			Tools:        params.RunnerApplicationDownload{DownloadURL: Ptr("http://test.com")},
			BootstrapParams: params.BootstrapInstance{
				Name: "test-instance",
			},
		}
		m.MergeExtraSpecs(spec)
		if m.Validate() != nil || m.BootSourceSnapshotID == "" {
			return
		}
		assert.True(t, canonicalUUID.MatchString(m.BootSourceSnapshotID), m.BootSourceSnapshotID)
		assert.True(t, m.BootFromVolume)
	})
}
