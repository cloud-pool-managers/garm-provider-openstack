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

package client

import (
	"context"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cancelEditor cancels the caller's context in the middle of the edit.
type cancelEditor struct {
	f      *fakeCloud
	cancel context.CancelFunc
}

func (e *cancelEditor) Edit(ctx context.Context, _ ReadWriterAt, _ int64, _ string) error {
	e.f.add("edit")
	e.cancel()
	return ctx.Err()
}

// A cancelled context must still detach and delete the volume.
func TestOfflineCancelledMidFlowDetachesAndDeletes(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	spec, _, _ := offlineFixture(f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	spec.Editor = &cancelEditor{f: f, cancel: cancel}

	_, err := cli.CreateServerFromOfflineEditedVolume(ctx, servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.ErrorIs(t, err, context.Canceled)

	d, del := f.index("detach"), f.index("delete-volume")
	require.GreaterOrEqual(t, d, 0, "volume not detached: %v", f.log())
	require.GreaterOrEqual(t, del, 0, "volume not deleted: %v", f.log())
	assert.Less(t, d, del, "%v", f.log())
	assert.False(t, f.exists)
	assert.Equal(t, -1, f.index("create-server"), "%v", f.log())
}

// The volume carries the garm-offline metadata, which a user property cannot
// override.
func TestOfflineVolumeIsTaggedForTheReaper(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	spec, _, _ := offlineFixture(f)
	spec.Metadata[OfflineMetadataKey] = "someone-else"

	_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.NoError(t, err)
	assert.Equal(t, "garm-abc123", f.meta[OfflineMetadataKey])
	assert.Equal(t, "pool-1", f.meta["garm-pool-id"])
}

func staleVolume(f *fakeCloud, runner, server string, tagged bool) {
	f.exists, f.status, f.attached = true, "in-use", server
	f.meta = map[string]string{}
	if tagged {
		f.meta[OfflineMetadataKey] = runner
	}
}

func TestReapOfflineVolumes(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(*fakeCloud)
		inFlight  string
		host      string
		wantReap  bool
		wantError string
	}{
		{"leftover tagged volume on this host", func(f *fakeCloud) { staleVolume(f, "garm-old", offProvID, true) }, "", offProvID, true, ""},
		{"tagged but attached to another server", func(f *fakeCloud) { staleVolume(f, "garm-old", "other-server", true) }, "", offProvID, false, ""},
		{"attached to this host but not tagged", func(f *fakeCloud) { staleVolume(f, "", offProvID, false) }, "", offProvID, false, ""},
		{"tagged volume of a runner in flight", func(f *fakeCloud) { staleVolume(f, "garm-busy", offProvID, true) }, "garm-busy", offProvID, false, ""},
		{"no host id", func(f *fakeCloud) { staleVolume(f, "garm-old", offProvID, true) }, "", "", false, "empty host server id"},
		{"listing fails", func(f *fakeCloud) { staleVolume(f, "garm-old", offProvID, true); f.failList = true }, "", offProvID, false, "failed to list volumes"},
		{"listing unreadable", func(f *fakeCloud) { staleVolume(f, "garm-old", offProvID, true); f.badList = true }, "", offProvID, false, "unmarshal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCloud{}
			cli := setupOfflineCloud(t, f)
			tc.setup(f)
			if tc.inFlight != "" {
				offlineInFlight.Store(tc.inFlight, struct{}{})
				defer offlineInFlight.Delete(tc.inFlight)
			}

			err := cli.ReapOfflineVolumes(context.Background(), tc.host)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
			if tc.wantReap {
				assert.GreaterOrEqual(t, f.index("detach"), 0, "%v", f.log())
				assert.GreaterOrEqual(t, f.index("delete-volume"), 0, "%v", f.log())
				assert.False(t, f.exists)
			} else {
				assert.Equal(t, -1, f.index("delete-volume"), "volume must be left alone: %v", f.log())
				assert.Equal(t, -1, f.index("detach"), "%v", f.log())
			}
		})
	}
}

// A leftover volume is reaped before the new one is created, and a listing
// failure does not stop the create.
func TestCreateReapsLeftoverThenCreates(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	spec, _, _ := offlineFixture(f)
	staleVolume(f, "garm-old", offProvID, true)

	_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.NoError(t, err)
	log := f.log()
	require.GreaterOrEqual(t, f.index("delete-volume"), 0, "%v", log)
	assert.Less(t, f.index("delete-volume"), f.index("create-volume:garm-abc123:"+offSnapID+":pool-1"), "%v", log)

	f2 := &fakeCloud{failList: true}
	cli2 := setupOfflineCloud(t, f2)
	spec2, _, _ := offlineFixture(f2)
	_, err = cli2.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec2)
	require.NoError(t, err)
}

// A server that could not be deleted after a failed create is reported.
func TestCleanupServerErrorIsReported(t *testing.T) {
	f := &fakeCloud{srvStatus: "ERROR", failServerDelete: true}
	cli := setupOfflineCloud(t, f)
	spec, _, _ := offlineFixture(f)
	spec.AttachTimeout = 50 * time.Millisecond

	_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.Error(t, err)
	assert.ErrorContains(t, err, "did not reach ACTIVE")
	assert.ErrorContains(t, err, "cleanup: failed to delete server "+offSrvID)
}
