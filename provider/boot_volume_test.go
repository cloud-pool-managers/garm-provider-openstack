// Copyright 2026 cloud-pool-managers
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

//go:build testing

package provider

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/cloudbase/garm-provider-common/params"
	"github.com/gophercloud/gophercloud/v2/openstack/image/v2/images"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudbase/garm-provider-openstack/client"
	"github.com/cloudbase/garm-provider-openstack/config"
)

const bootHostID = "11111111-2222-3333-4444-555555555555"

func bootSpecFixture() *machineSpec {
	return &machineSpec{
		BootFromVolume:  true,
		BootDiskSize:    80,
		bootDiskSizeSet: true,
		StorageBackend:  "ceph",
		CreateTimeout:   1800 * time.Second,
		Properties:      map[string]string{"garm-pool-id": "p"},
		BootstrapParams: params.BootstrapInstance{Name: "garm-x"},
	}
}

func withLockDir(t *testing.T, mode os.FileMode) {
	t.Helper()
	old := client.OfflineLockDir
	client.OfflineLockDir = t.TempDir()
	t.Cleanup(func() { client.OfflineLockDir = old })
	require.NoError(t, os.Chmod(client.OfflineLockDir, mode))
}

func TestOwnBootVolumeSnapshot(t *testing.T) {
	withLockDir(t, 0o700)
	p := &openstackProvider{cfg: &config.Config{ProviderServerID: bootHostID}}
	spec := bootSpecFixture()
	spec.BootSourceSnapshotID = testSnapshotID

	own, ok := p.ownBootVolume(context.Background(), spec, images.Image{ID: "img"})
	require.True(t, ok)
	assert.Equal(t, testSnapshotID, own.SnapshotID)
	assert.Empty(t, own.ImageID)
	assert.Equal(t, 80, own.SizeGB)
	assert.Equal(t, bootHostID, own.ProviderServerID)
	assert.Equal(t, 1800*time.Second, own.VolumeTimeout, "the volume wait is bounded by create_timeout_seconds")
	assert.Equal(t, "garm-x", own.RunnerName)
}

func TestOwnBootVolumeSnapshotKeepsTheSnapshotSizeWhenUnset(t *testing.T) {
	withLockDir(t, 0o700)
	p := &openstackProvider{cfg: &config.Config{ProviderServerID: bootHostID}}
	spec := bootSpecFixture()
	spec.BootSourceSnapshotID = testSnapshotID
	spec.bootDiskSizeSet = false

	own, ok := p.ownBootVolume(context.Background(), spec, images.Image{ID: "img"})
	require.True(t, ok)
	assert.Zero(t, own.SizeGB)
}

func TestOwnBootVolumeImage(t *testing.T) {
	withLockDir(t, 0o700)
	p := &openstackProvider{cfg: &config.Config{ProviderServerID: bootHostID}}
	own, ok := p.ownBootVolume(context.Background(), bootSpecFixture(), images.Image{ID: "img-1"})
	require.True(t, ok)
	assert.Equal(t, "img-1", own.ImageID)
	assert.Empty(t, own.SnapshotID)
	assert.Equal(t, 80, own.SizeGB)
}

func TestOwnBootVolumeFallsBackWhenHostIsUnknown(t *testing.T) {
	withLockDir(t, 0o700)
	p := &openstackProvider{cfg: &config.Config{ProviderServerID: "not-a-uuid"}}
	_, ok := p.ownBootVolume(context.Background(), bootSpecFixture(), images.Image{ID: "img"})
	assert.False(t, ok, "an untaggable volume must fall back to the one Nova builds")
}

func TestOwnBootVolumeFallsBackWithoutAUsableLockDir(t *testing.T) {
	withLockDir(t, 0o755)
	p := &openstackProvider{cfg: &config.Config{ProviderServerID: bootHostID}}
	_, ok := p.ownBootVolume(context.Background(), bootSpecFixture(), images.Image{ID: "img"})
	assert.False(t, ok)
}
