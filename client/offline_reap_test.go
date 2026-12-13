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
	"errors"
	"fmt"
	"path/filepath"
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
	spec.Metadata[OfflineHostKey] = "someone-else"

	_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.NoError(t, err)
	assert.Equal(t, "garm-abc123", f.meta[OfflineMetadataKey])
	assert.Equal(t, "pool-1", f.meta["garm-pool-id"])
	assert.Equal(t, offProvID, f.meta[OfflineHostKey], "stamped with the provider's server id, whatever a user property says")
}

func volumeExists(f *fakeCloud) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exists
}

const oldStamp = "2020-01-01T00:00:00Z"

// staleVolume makes the fake hold an old, in-use volume attached to server.
func staleVolume(f *fakeCloud, runner, server string, tagged bool) {
	f.exists, f.status, f.attached = true, "in-use", server
	f.meta = map[string]string{}
	// An old stamp without the tag: only the tag check can save an untagged one.
	f.meta[OfflineCreatedKey] = oldStamp
	if tagged {
		f.meta[OfflineMetadataKey] = runner
		f.meta[OfflineHostKey] = offProvID
	}
}

// leftover makes the fake hold an old tagged volume in the given state, not attached.
func leftover(f *fakeCloud, status string) {
	staleVolume(f, "garm-old", "", true)
	f.status = status
}

func TestReapOfflineVolumes(t *testing.T) {
	young := time.Now().UTC().Format(time.RFC3339)
	cases := []struct {
		name       string
		setup      func(*fakeCloud)
		lock       bool // another holder owns the volume's lock
		host       string
		wantReap   bool
		wantDetach bool
		wantError  string
	}{
		{"leftover tagged volume on this host", func(f *fakeCloud) { staleVolume(f, "garm-old", offProvID, true) }, false, offProvID, true, true, ""},
		{"tagged but attached to another server", func(f *fakeCloud) { staleVolume(f, "garm-old", "other-server", true) }, false, offProvID, false, false, ""},
		{"attached to this host but not tagged", func(f *fakeCloud) { staleVolume(f, "", offProvID, false) }, false, offProvID, false, false, ""},
		{"tagged volume whose lock another process holds", func(f *fakeCloud) { staleVolume(f, "garm-busy", offProvID, true) }, true, offProvID, false, false, ""},
		{"lost reply: tagged available volume", func(f *fakeCloud) { leftover(f, "available") }, false, offProvID, true, false, ""},
		{"lost reply: tagged volume in error", func(f *fakeCloud) { leftover(f, "error") }, false, offProvID, true, false, ""},
		{"tagged available volume whose lock is held", func(f *fakeCloud) { leftover(f, "available") }, true, offProvID, false, false, ""},
		{"tagged volume still being created", func(f *fakeCloud) { leftover(f, "creating") }, false, offProvID, false, false, ""},
		{"tagged volume being deleted", func(f *fakeCloud) { leftover(f, "deleting") }, false, offProvID, false, false, ""},
		{"untagged available volume", func(f *fakeCloud) { leftover(f, "available"); delete(f.meta, OfflineMetadataKey) }, false, offProvID, false, false, ""},
		{"younger than the age floor", func(f *fakeCloud) { leftover(f, "available"); f.meta[OfflineCreatedKey] = young }, false, offProvID, false, false, ""},
		{"no creation time", func(f *fakeCloud) { leftover(f, "available"); delete(f.meta, OfflineCreatedKey) }, false, offProvID, false, false, ""},
		{"unreadable creation time", func(f *fakeCloud) { leftover(f, "available"); f.meta[OfflineCreatedKey] = "yesterday" }, false, offProvID, false, false, ""},
		{"foreign host: old available volume stamped by another host", func(f *fakeCloud) { leftover(f, "available"); f.meta[OfflineHostKey] = "other-garm-host" }, false, offProvID, false, false, ""},
		{"foreign host: in-use on this host but stamped by another", func(f *fakeCloud) {
			staleVolume(f, "garm-old", offProvID, true)
			f.meta[OfflineHostKey] = "other-garm-host"
		}, false, offProvID, false, false, ""},
		{"volume without a host stamp", func(f *fakeCloud) { leftover(f, "available"); delete(f.meta, OfflineHostKey) }, false, offProvID, false, false, ""},
		{"empty host stamp", func(f *fakeCloud) { leftover(f, "available"); f.meta[OfflineHostKey] = "" }, false, offProvID, false, false, ""},
		{"no host id", func(f *fakeCloud) { staleVolume(f, "garm-old", offProvID, true) }, false, "", false, false, "empty host server id"},
		{"listing fails", func(f *fakeCloud) { staleVolume(f, "garm-old", offProvID, true); f.failList = true }, false, offProvID, false, false, "failed to list volumes"},
		{"listing unreadable", func(f *fakeCloud) { staleVolume(f, "garm-old", offProvID, true); f.badList = true }, false, offProvID, false, false, "unmarshal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCloud{}
			cli := setupOfflineCloud(t, f)
			tc.setup(f)
			if tc.lock {
				lk, err := lockVolume(OfflineLockDir, offVolID)
				require.NoError(t, err)
				defer lk.Release()
			}

			err := cli.ReapOfflineVolumes(context.Background(), tc.host)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
			if tc.wantReap {
				assert.GreaterOrEqual(t, f.index("delete-volume"), 0, "%v", f.log())
				assert.False(t, f.exists)
				assert.NoFileExists(t, filepath.Join(OfflineLockDir, offVolID+".lock"), "the lock file must be removed after a reap")
			} else {
				assert.Equal(t, -1, f.index("delete-volume"), "volume must be left alone: %v", f.log())
			}
			assert.Equal(t, tc.wantDetach, f.index("detach") >= 0, "%v", f.log())
		})
	}
}

// The reaper lists every state: filtering by status would miss the volume of
// a create whose reply was lost.
func TestReapListsEveryState(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	require.NoError(t, cli.ReapOfflineVolumes(context.Background(), offProvID))
	require.Len(t, f.listQueries, 1)
	assert.NotContains(t, f.listQueries[0], "status")
}

// One call spends a bounded effort on leftovers.
func TestReapIsCappedPerCall(t *testing.T) {
	f := &fakeCloud{extraLeftovers: maxReapPerCall + 3}
	cli := setupOfflineCloud(t, f)
	require.NoError(t, cli.ReapOfflineVolumes(context.Background(), offProvID))
	n := 0
	for _, e := range f.log() {
		if e == "delete-volume" {
			n++
		}
	}
	assert.Equal(t, maxReapPerCall, n, "%v", f.log())
}

// A reap failure is logged even when the create succeeds.
func TestReapFailureIsLoggedWhenCreateSucceeds(t *testing.T) {
	f := &fakeCloud{failList: true}
	cli := setupOfflineCloud(t, f)
	spec, _, _ := offlineFixture(f)
	var logged []string
	old := offlineLog
	offlineLog = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	defer func() { offlineLog = old }()

	_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.NoError(t, err)
	require.Len(t, logged, 1)
	assert.Contains(t, logged[0], "failed to list volumes")
}

// A create whose lock directory is unusable fails before it touches the cloud.
func TestCreateRefusesAnUnusableLockDir(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	spec, _, _ := offlineFixture(f)
	OfflineLockDir = filepath.Join(t.TempDir(), "no", "parent")

	_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.ErrorContains(t, err, "RuntimeDirectory=garm-offline")
	assert.Empty(t, f.log(), "nothing may be created")
}

// The lock is held from the volume's creation to the hand-off to Nova, and
// released (file removed) afterwards, on success and on failure.
func TestCreateHoldsTheLockUntilHandOff(t *testing.T) {
	for _, failServer := range []bool{false, true} {
		f := &fakeCloud{failServer: failServer}
		cli := setupOfflineCloud(t, f)
		spec, ed, _ := offlineFixture(f)
		var heldDuringEdit bool
		spec.Editor = lockProbe{inner: ed, held: &heldDuringEdit}

		_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
		assert.Equal(t, failServer, err != nil)
		assert.True(t, heldDuringEdit, "the lock must be held while the volume is edited")
		assert.NoFileExists(t, filepath.Join(OfflineLockDir, offVolID+".lock"), "the lock must be released after the create (failServer=%v)", failServer)
	}
}

// A create that cannot take the lock of its own new volume deletes the volume
// and does not edit it.
func TestCreateFailsAndDiscardsWhenTheLockIsTaken(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	spec, ed, _ := offlineFixture(f)
	other, err := lockVolume(OfflineLockDir, offVolID)
	require.NoError(t, err)
	t.Cleanup(func() { other.Release() })

	_, err = cli.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.ErrorContains(t, err, "failed to lock volume "+offVolID)
	assert.ErrorIs(t, err, ErrVolumeLocked)
	assert.False(t, volumeExists(f), "the volume must be deleted")
	assert.Empty(t, ed.gotName, "nothing may be edited")
}

type lockProbe struct {
	inner Editor
	held  *bool
}

func (p lockProbe) Edit(ctx context.Context, dev ReadWriterAt, size int64, name string) error {
	_, err := lockVolume(OfflineLockDir, offVolID)
	*p.held = errors.Is(err, ErrVolumeLocked)
	return p.inner.Edit(ctx, dev, size, name)
}

func TestVolumeIsStampedWithItsCreationTime(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	spec, _, _ := offlineFixture(f)
	spec.Metadata[OfflineCreatedKey] = oldStamp // a user property must not backdate it

	before := time.Now().Add(-time.Second)
	_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.NoError(t, err)
	got, perr := time.Parse(time.RFC3339, f.meta[OfflineCreatedKey])
	require.NoError(t, perr)
	assert.True(t, got.After(before), "%v", got)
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
