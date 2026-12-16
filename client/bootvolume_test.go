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

package client

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func bootSpec() BootVolumeSpec {
	return BootVolumeSpec{
		RunnerName:       "garm-abc123",
		SnapshotID:       offSnapID,
		VolumeType:       "ceph",
		Metadata:         map[string]string{"garm-pool-id": "pool-1"},
		ProviderServerID: offProvID,
		VolumeTimeout:    2 * time.Second,
		Timeout:          1800 * time.Second,
	}
}

func createOwn(t *testing.T, f *fakeCloud, spec BootVolumeSpec) (*OpenstackClient, ServerWithExt, error) {
	t.Helper()
	cli := setupOfflineCloud(t, f)
	srv, err := cli.CreateServerFromOwnVolume(context.Background(),
		servers.CreateOpts{Name: "garm-abc123", ImageRef: "must-be-cleared", FlavorRef: "fl"}, spec)
	return cli, srv, err
}

func TestBootVolumeSnapshotHappyPath(t *testing.T) {
	f := &fakeCloud{}
	_, srv, err := createOwn(t, f, bootSpec())
	require.NoError(t, err)
	assert.Equal(t, offSrvID, srv.ID)
	assert.Equal(t, []string{
		"create-volume:garm-abc123:" + offSnapID + ":pool-1",
		"create-server",
	}, f.log())

	// The tags travel in the create request itself.
	assert.Equal(t, "garm-abc123", f.meta[BootMetadataKey])
	assert.Equal(t, offProvID, f.meta[BootHostKey])
	assert.Equal(t, "1800", f.meta[BootTimeoutKey])
	created, err := time.Parse(time.RFC3339, f.meta[BootCreatedKey])
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), created, time.Minute)
	assert.Equal(t, "pool-1", f.meta["garm-pool-id"])

	b := f.srvBody["server"].(map[string]any)["block_device_mapping_v2"].([]any)
	require.Len(t, b, 1)
	bdm := b[0].(map[string]any)
	assert.Equal(t, "volume", bdm["source_type"])
	assert.Equal(t, "volume", bdm["destination_type"])
	assert.Equal(t, offVolID, bdm["uuid"])
	assert.Equal(t, true, bdm["delete_on_termination"])
	assert.EqualValues(t, 0, bdm["boot_index"])
	if v, ok := f.srvBody["server"].(map[string]any)["imageRef"]; ok {
		assert.Equal(t, "", v, "imageRef must be cleared")
	}
	assert.NoFileExists(t, filepath.Join(OfflineLockDir, offVolID+".lock"), "lock released")
}

func TestBootVolumeImagePath(t *testing.T) {
	f := &fakeCloud{}
	spec := bootSpec()
	spec.SnapshotID, spec.ImageID, spec.SizeGB = "", "img-1", 80
	_, _, err := createOwn(t, f, spec)
	require.NoError(t, err)
	assert.Equal(t, "img-1", f.volImageID)
	assert.Equal(t, 80, f.volReqSize)
}

func TestBootVolumeUserPropertiesCannotHideTheVolume(t *testing.T) {
	f := &fakeCloud{}
	spec := bootSpec()
	spec.Metadata = map[string]string{BootMetadataKey: "x", BootHostKey: "other", BootCreatedKey: "2020-01-01T00:00:00Z", BootTimeoutKey: "1"}
	_, _, err := createOwn(t, f, spec)
	require.NoError(t, err)
	assert.Equal(t, "garm-abc123", f.meta[BootMetadataKey])
	assert.Equal(t, offProvID, f.meta[BootHostKey])
	assert.Equal(t, "1800", f.meta[BootTimeoutKey])
	assert.NotEqual(t, "2020-01-01T00:00:00Z", f.meta[BootCreatedKey])
}

func TestBootVolumeLockHeldUntilServerCreateReturned(t *testing.T) {
	f := &fakeCloud{}
	var lockErr error
	f.onCreateServer = func() {
		lk, err := lockVolume(OfflineLockDir, offVolID)
		if err == nil {
			lk.Release()
		}
		lockErr = err
	}
	_, _, err := createOwn(t, f, bootSpec())
	require.NoError(t, err)
	assert.ErrorIs(t, lockErr, ErrVolumeLocked, "the volume must be locked while Nova creates the server")
	lk, err := lockVolume(OfflineLockDir, offVolID)
	require.NoError(t, err, "lock must be free afterwards")
	lk.Release()
}

func TestBootVolumeFailuresDiscardTheVolume(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeCloud)
		want  string
	}{
		{"volume goes to error", func(f *fakeCloud) { f.failCreateStatus = "error" }, "boot volume did not become available"},
		{"server create refused", func(f *fakeCloud) { f.failServer = true }, "failed to create server"},
		{"server goes to ERROR", func(f *fakeCloud) { f.srvStatus = "ERROR" }, "ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCloud{}
			tc.setup(f)
			_, _, err := createOwn(t, f, bootSpec())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.False(t, f.exists, "volume leaked: %v", f.log())
			assert.GreaterOrEqual(t, f.index("delete-volume"), 0, "%v", f.log())
			if tc.name == "volume goes to error" {
				assert.Equal(t, -1, f.index("create-server"), "no server for a volume in error")
			}
			assert.NoFileExists(t, filepath.Join(OfflineLockDir, offVolID+".lock"))
		})
	}
}

// A volume whose lock someone else holds is not ours to wait on: the create
// refuses, discards the volume and never reaches Nova.
func TestBootVolumeRefusesWhenTheLockIsHeld(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	held, err := lockVolume(OfflineLockDir, offVolID)
	require.NoError(t, err)
	t.Cleanup(held.Release)

	_, err = cli.CreateServerFromOwnVolume(context.Background(),
		servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, bootSpec())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to lock volume")
	assert.Equal(t, -1, f.index("create-server"))
	assert.GreaterOrEqual(t, f.index("delete-volume"), 0, "%v", f.log())
}

// The incident: the volume stays in "creating" past the wait. It cannot be
// deleted; it is logged and left to the garbage collector.
func TestBootVolumeStuckCreatingIsLeftAndLogged(t *testing.T) {
	var logged []string
	was := offlineLog
	offlineLog = func(format string, a ...any) { logged = append(logged, fmt.Sprintf(format, a...)) }
	t.Cleanup(func() { offlineLog = was })

	f := &fakeCloud{failCreateStatus: "creating"}
	spec := bootSpec()
	spec.VolumeTimeout = 50 * time.Millisecond
	_, _, err := createOwn(t, f, spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boot volume did not become available")
	assert.Equal(t, -1, f.index("delete-volume"), "a creating volume cannot be deleted: %v", f.log())
	assert.Equal(t, -1, f.index("create-server"))
	assert.True(t, f.exists)
	require.Len(t, logged, 1)
	assert.Contains(t, logged[0], offVolID)
	assert.Contains(t, logged[0], "garbage collector")
}

func TestBootVolumeWaitIsBoundedByTheSpecNotByNova(t *testing.T) {
	f := &fakeCloud{failCreateStatus: "creating"}
	spec := bootSpec()
	spec.VolumeTimeout = 100 * time.Millisecond
	start := time.Now()
	_, _, err := createOwn(t, f, spec)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestBootVolumeCreateRefused(t *testing.T) {
	f := &fakeCloud{failCreate: true}
	_, _, err := createOwn(t, f, bootSpec())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create boot volume")
	assert.Equal(t, -1, f.index("create-server"))
}

func TestBootVolumeSpecRefusals(t *testing.T) {
	cases := map[string]func(*BootVolumeSpec){
		"empty name":     func(s *BootVolumeSpec) { s.RunnerName = "" },
		"neither source": func(s *BootVolumeSpec) { s.SnapshotID = "" },
		"both sources":   func(s *BootVolumeSpec) { s.ImageID = "img" },
		"snapshot !UUID": func(s *BootVolumeSpec) { s.SnapshotID = "nope" },
		"no host id":     func(s *BootVolumeSpec) { s.ProviderServerID = "" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeCloud{}
			spec := bootSpec()
			mut(&spec)
			_, _, err := createOwn(t, f, spec)
			require.Error(t, err)
			assert.Empty(t, f.log(), "nothing may be created")
		})
	}
}

func TestBootVolumeRefusesAnUnusableLockDir(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	require.NoError(t, os.Chmod(OfflineLockDir, 0o755))
	_, err := cli.CreateServerFromOwnVolume(context.Background(), servers.CreateOpts{Name: "x"}, bootSpec())
	require.Error(t, err)
	assert.Empty(t, f.log(), "no volume may exist when it cannot be locked")
	assert.Error(t, CheckBootLocks())
}
