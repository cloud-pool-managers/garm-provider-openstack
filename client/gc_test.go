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
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2/testhelper"
	thclient "github.com/gophercloud/gophercloud/v2/testhelper/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	gcHost  = "99999999-aaaa-bbbb-cccc-000000000001"
	gcOther = "99999999-aaaa-bbbb-cccc-000000000002"
)

// gcVol is one volume of the fake Cinder.
type gcVol struct {
	ID          string
	Status      string
	CreatedAt   string
	Meta        map[string]string
	Attachments []string
}

type gcCloud struct {
	mu      sync.Mutex
	vols    []gcVol
	deleted []string
	failDel bool
	failLst bool
	// fresh, when it holds a volume, is what GET /volumes/{id} answers instead
	// of the listed one: the volume changed after the list.
	fresh map[string]gcVol
	// gone volumes answer 404 to a read (deleted after the list).
	gone map[string]bool
	// onDelete runs when a delete is served.
	onDelete func()
}

func volID(n int) string { return fmt.Sprintf("%08d-2222-3333-4444-555555555555", n) }

// gcOldCinder is an old created_at in the layout Cinder reports (no zone).
func gcOldCinder() string {
	return time.Now().Add(-48 * time.Hour).UTC().Format("2006-01-02T15:04:05.000000")
}

func gcOld() string { return time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339) }

func bootMeta(name, host string) map[string]string {
	return map[string]string{BootMetadataKey: name, BootHostKey: host, BootCreatedKey: gcOld(), BootTimeoutKey: "1800"}
}

func setupGC(t *testing.T, g *gcCloud) *OpenstackClient {
	t.Helper()
	statusPollInterval = time.Millisecond
	t.Cleanup(func() { statusPollInterval = 5 * time.Second })
	// A volume that is never deletable must not hold the test for 5 minutes.
	wasCleanup := cleanupTimeout
	cleanupTimeout = 300 * time.Millisecond
	t.Cleanup(func() { cleanupTimeout = wasCleanup })
	was := OfflineLockDir
	OfflineLockDir = t.TempDir()
	require.NoError(t, os.Chmod(OfflineLockDir, 0o700))
	t.Cleanup(func() { OfflineLockDir = was })
	fs := testhelper.SetupHTTP()
	t.Cleanup(fs.Teardown)

	body := func(v gcVol) string {
		att := []string{}
		for _, a := range v.Attachments {
			att = append(att, fmt.Sprintf(`{"server_id":%q}`, a))
		}
		meta, _ := json.Marshal(v.Meta)
		created := v.CreatedAt
		return fmt.Sprintf(`{"id":%q,"status":%q,"size":2,"created_at":%q,"metadata":%s,"attachments":[%s]}`,
			v.ID, v.Status, created, meta, strings.Join(att, ","))
	}
	fs.Mux.HandleFunc("GET /volumes/detail", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.failLst {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var items []string
		for _, v := range g.vols {
			items = append(items, body(v))
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"volumes":[%s]}`, strings.Join(items, ","))
	})
	fs.Mux.HandleFunc("GET /volumes/{id}", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, v := range g.vols {
			if v.ID == r.PathValue("id") {
				if g.gone[v.ID] {
					break
				}
				if f, ok := g.fresh[v.ID]; ok {
					v = f
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"volume":%s}`, body(v))
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
	fs.Mux.HandleFunc("DELETE /volumes/{id}", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.onDelete != nil {
			g.onDelete()
		}
		if g.failDel {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		// Cinder refuses to delete a volume that is creating, downloading,
		// deleting or attached; the answer is a 400.
		for _, v := range g.vols {
			if v.ID == r.PathValue("id") && v.Status != "available" && !strings.HasPrefix(v.Status, "error") {
				g.deleted = append(g.deleted, r.PathValue("id"))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		g.deleted = append(g.deleted, r.PathValue("id"))
		w.WriteHeader(http.StatusAccepted)
	})
	sc := thclient.ServiceClient(fs)
	return &OpenstackClient{compute: sc, volume: sc, controllerID: "my-controller-id"}
}

// gcSnap is a snapshot time after every volume the fakes hold.
func gcSnap() time.Time { return time.Now().Add(time.Hour) }

func gcRun(t *testing.T, g *gcCloud, known ...string) (GCResult, error, *OpenstackClient) {
	t.Helper()
	cli := setupGC(t, g)
	k := map[string]struct{}{}
	for _, n := range known {
		k[n] = struct{}{}
	}
	res, err := cli.GarbageCollect(context.Background(), GCOptions{HostServerID: gcHost, ControllerID: gcCtl, Known: k, SnapshotTime: gcSnap()})
	return res, err, cli
}

const gcCtl = "ctl-1"

func withController(m map[string]string, id string) map[string]string {
	m[ControllerIDKey] = id
	return m
}

// A volume stamped for another GARM controller is not ours; unstamped ones
// keep the host rules.
func TestGarbageCollectControllerStamp(t *testing.T) {
	g := &gcCloud{vols: []gcVol{
		{ID: volID(1), Status: "available", Meta: withController(bootMeta("garm-a", gcHost), gcCtl)},
		{ID: volID(2), Status: "available", Meta: withController(bootMeta("garm-b", gcHost), "another-controller")},
		{ID: volID(3), Status: "available", Meta: bootMeta("garm-c", gcHost)},
		{ID: volID(4), Status: "available", Meta: withController(bootMeta("garm-d", gcHost), "")},
	}}
	res, err, _ := gcRun(t, g)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{volID(1), volID(3)}, g.deleted)
	assert.Len(t, res.Reaped, 2)
	assert.Zero(t, res.Skipped, "another controller's volumes are not even counted")
}

// The list is stale once the lock is held: a volume that became in use meanwhile
// is left alone.
func TestGarbageCollectRechecksUnderTheLock(t *testing.T) {
	g := &gcCloud{
		vols: []gcVol{
			{ID: volID(1), Status: "available", Meta: bootMeta("garm-a", gcHost)},
			{ID: volID(2), Status: "available", Meta: bootMeta("garm-b", gcHost)},
			{ID: volID(3), Status: "available", Meta: bootMeta("garm-c", gcHost)},
		},
		fresh: map[string]gcVol{
			volID(1): {ID: volID(1), Status: "in-use", Meta: bootMeta("garm-a", gcHost), Attachments: []string{"srv"}},
			volID(2): {ID: volID(2), Status: "available", Meta: bootMeta("garm-b", gcHost), Attachments: []string{"srv"}},
			volID(3): {ID: volID(3), Status: "available", Meta: bootMeta("garm-c", "someone-else")},
		},
	}
	res, err, _ := gcRun(t, g)
	require.NoError(t, err)
	assert.Empty(t, g.deleted)
	assert.Empty(t, res.Reaped)
	assert.Equal(t, 3, res.Skipped)
}

// A volume deleted between the list and the lock is not an error.
func TestGarbageCollectVolumeGoneAfterTheList(t *testing.T) {
	g := &gcCloud{vols: []gcVol{{ID: volID(1), Status: "available", Meta: bootMeta("garm-a", gcHost)}}}
	g.gone = map[string]bool{volID(1): true}
	res, err, _ := gcRun(t, g)
	require.NoError(t, err)
	assert.Empty(t, g.deleted)
	assert.Empty(t, res.Reaped)
	assert.Empty(t, res.Failed)
}

// Attempts, not successes, are bounded: failing deletes use the budget too.
func TestGarbageCollectBoundsAttempts(t *testing.T) {
	g := &gcCloud{failDel: true}
	for i := 1; i <= MaxGCReapPerCall+2; i++ {
		g.vols = append(g.vols, gcVol{ID: volID(i), Status: "available", Meta: bootMeta(fmt.Sprintf("garm-%d", i), gcHost)})
	}
	res, err, _ := gcRun(t, g)
	require.NoError(t, err)
	assert.Empty(t, res.Reaped)
	assert.Len(t, res.Failed, MaxGCReapPerCall)
	assert.Equal(t, 2, res.Skipped)
}

// Once ctx is done no further delete starts; what was done is reported.
func TestGarbageCollectStopsWhenContextEnds(t *testing.T) {
	g := &gcCloud{vols: []gcVol{
		{ID: volID(1), Status: "available", Meta: bootMeta("garm-a", gcHost)},
		{ID: volID(2), Status: "available", Meta: bootMeta("garm-b", gcHost)},
	}}
	cli := setupGC(t, g)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// ctx ends while the first delete is in flight: that delete finishes, no
	// other one starts.
	g.onDelete = cancel
	res, err := cli.GarbageCollect(ctx, GCOptions{HostServerID: gcHost, ControllerID: gcCtl, SnapshotTime: gcSnap()})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{volID(1)}, g.deleted)
	require.Len(t, res.Reaped, 1)
	assert.Equal(t, volID(1), res.Reaped[0].ID)
}

func TestGarbageCollectReapsAnOrphanBootVolume(t *testing.T) {
	g := &gcCloud{vols: []gcVol{{ID: volID(1), Status: "available", Meta: bootMeta("garm-gone", gcHost)}}}
	res, err, _ := gcRun(t, g, "garm-live")
	require.NoError(t, err)
	assert.Equal(t, []string{volID(1)}, g.deleted)
	require.Len(t, res.Reaped, 1)
	assert.Equal(t, "volume", res.Reaped[0].Kind)
	assert.Equal(t, volID(1), res.Reaped[0].ID)
	assert.Equal(t, "garm-gone", res.Reaped[0].Name)
	assert.Contains(t, res.Reaped[0].Reason, "garm-gone")
	assert.Zero(t, res.Skipped)
}

func TestGarbageCollectReapsAnErrorVolumeAndAnOfflineOne(t *testing.T) {
	off := map[string]string{OfflineMetadataKey: "garm-off", OfflineHostKey: gcHost, OfflineCreatedKey: gcOld()}
	g := &gcCloud{vols: []gcVol{
		{ID: volID(1), Status: "error_deleting", Meta: bootMeta("garm-a", gcHost)},
		{ID: volID(2), Status: "available", Meta: off},
	}}
	res, err, _ := gcRun(t, g)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{volID(1), volID(2)}, g.deleted)
	assert.Len(t, res.Reaped, 2)
}

// Every refusal: the volume stays and the counter says why it was a candidate.
func TestGarbageCollectRefusals(t *testing.T) {
	recent := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	recentMeta := bootMeta("garm-new", gcHost)
	recentMeta[BootCreatedKey] = recent
	hugeStamp := bootMeta("garm-huge", gcHost)
	hugeStamp[BootTimeoutKey] = "999999999999"
	hugeStamp[BootCreatedKey] = time.Now().Add(-25 * time.Hour).UTC().Format(time.RFC3339)
	noStamp := bootMeta("garm-nostamp", gcHost)
	delete(noStamp, BootCreatedKey)
	noHost := bootMeta("garm-nohost", gcHost)
	delete(noHost, BootHostKey)
	bothNoBootHost := bootMeta("garm-both", gcOther)
	bothNoBootHost[OfflineMetadataKey] = "garm-both"
	bothNoBootHost[OfflineHostKey] = gcHost
	offYoung := map[string]string{OfflineMetadataKey: "garm-offy", OfflineHostKey: gcHost, OfflineCreatedKey: time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)}

	cases := []struct {
		name    string
		vol     gcVol
		skipped int
	}{
		{"untagged", gcVol{Status: "available", CreatedAt: gcOldCinder(), Meta: map[string]string{"owner": "someone"}}, 0},
		{"no metadata at all", gcVol{Status: "available", CreatedAt: gcOldCinder()}, 0},
		{"other host", gcVol{Status: "available", Meta: bootMeta("garm-x", gcOther)}, 0},
		{"no host stamp", gcVol{Status: "available", Meta: noHost}, 0},
		{"boot tag decides over an offline tag", gcVol{Status: "available", Meta: bothNoBootHost}, 0},
		{"known runner", gcVol{Status: "available", Meta: bootMeta("garm-live", gcHost)}, 0},
		{"creating", gcVol{Status: "creating", Meta: bootMeta("garm-a", gcHost)}, 1},
		{"downloading", gcVol{Status: "downloading", Meta: bootMeta("garm-a", gcHost)}, 1},
		{"deleting", gcVol{Status: "deleting", Meta: bootMeta("garm-a", gcHost)}, 1},
		{"in-use", gcVol{Status: "in-use", Attachments: []string{gcHost}, Meta: bootMeta("garm-a", gcHost)}, 1},
		{"available but attached", gcVol{Status: "available", Attachments: []string{gcOther}, Meta: bootMeta("garm-a", gcHost)}, 1},
		{"too young", gcVol{Status: "available", Meta: recentMeta}, 1},
		{"stamp capped at 24h keeps a young volume", gcVol{Status: "available", Meta: hugeStamp}, 1},
		{"offline floor", gcVol{Status: "available", Meta: offYoung}, 1},
		{"no creation time", gcVol{Status: "available", Meta: noStamp}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.vol.ID = volID(1)
			g := &gcCloud{vols: []gcVol{tc.vol}}
			res, err, _ := gcRun(t, g, "garm-live")
			require.NoError(t, err)
			assert.Empty(t, g.deleted)
			assert.Empty(t, res.Reaped)
			assert.Equal(t, tc.skipped, res.Skipped)
		})
	}
}

// The offline floor (25 minutes) is lower than the boot floor (30 minutes): an
// offline volume just past its own floor is reaped.
func TestGarbageCollectOfflineUsesItsOwnFloor(t *testing.T) {
	age := offlineAgeFloor(DefaultVolumeTimeout, DefaultAttachTimeout) + time.Minute
	require.Less(t, age, gcMinAgeFloor)
	m := map[string]string{OfflineMetadataKey: "garm-offm", OfflineHostKey: gcHost, OfflineCreatedKey: time.Now().Add(-age).UTC().Format(time.RFC3339)}
	g := &gcCloud{vols: []gcVol{{ID: volID(1), Status: "available", Meta: m}}}
	res, err, _ := gcRun(t, g)
	require.NoError(t, err)
	assert.Len(t, res.Reaped, 1)
}

// A volume created at or after GARM's snapshot is never reaped, whichever of
// the stamp and Cinder's created_at says so: its runner may be alive and absent
// from the list.
func TestGarbageCollectSparesVolumesCreatedAfterTheSnapshot(t *testing.T) {
	snapshot := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	before := snapshot.Add(-time.Hour).UTC().Format(time.RFC3339)
	after := snapshot.Add(time.Minute).UTC().Format(time.RFC3339)

	stampAfter := bootMeta("garm-a", gcHost)
	stampAfter[BootCreatedKey] = after
	stampExact := bootMeta("garm-b", gcHost)
	stampExact[BootCreatedKey] = snapshot.UTC().Format(time.RFC3339)
	cinderAfter := bootMeta("garm-c", gcHost)
	cinderAfter[BootCreatedKey] = before
	ok := bootMeta("garm-d", gcHost)
	ok[BootCreatedKey] = before

	g := &gcCloud{vols: []gcVol{
		{ID: volID(1), Status: "available", Meta: stampAfter},
		{ID: volID(2), Status: "available", Meta: stampExact},
		{ID: volID(3), Status: "available", CreatedAt: snapshot.Add(time.Minute).UTC().Format("2006-01-02T15:04:05.000000"), Meta: cinderAfter},
		{ID: volID(4), Status: "available", Meta: ok},
	}}
	cli := setupGC(t, g)
	res, err := cli.GarbageCollect(context.Background(), GCOptions{HostServerID: gcHost, SnapshotTime: snapshot})
	require.NoError(t, err)
	assert.Equal(t, []string{volID(4)}, g.deleted)
	assert.Len(t, res.Reaped, 1)
	assert.Equal(t, 3, res.Skipped)
}

// Cinder's created_at is used when the stamp is absent or unreadable.
func TestGarbageCollectFallsBackToCinderCreatedAt(t *testing.T) {
	m := bootMeta("garm-a", gcHost)
	m[BootCreatedKey] = "not a time"
	g := &gcCloud{vols: []gcVol{{ID: volID(1), Status: "available", CreatedAt: gcOldCinder(), Meta: m}}}
	res, err, _ := gcRun(t, g)
	require.NoError(t, err)
	assert.Len(t, res.Reaped, 1)
}

// The age floor follows the stamped create timeout.
func TestGarbageCollectAgeFloorFollowsTheStampedTimeout(t *testing.T) {
	// 2*7200s + 15min = 4h15 > 3h old.
	m := bootMeta("garm-a", gcHost)
	m[BootTimeoutKey] = "7200"
	m[BootCreatedKey] = time.Now().Add(-3 * time.Hour).UTC().Format(time.RFC3339)
	g := &gcCloud{vols: []gcVol{{ID: volID(1), Status: "available", Meta: m}}}
	res, err, _ := gcRun(t, g)
	require.NoError(t, err)
	assert.Empty(t, g.deleted)
	assert.Equal(t, 1, res.Skipped)

	// Unreadable, zero and negative stamps fall back to the 30 minute floor.
	for _, s := range []string{"", "x", "0", "-7200"} {
		m := bootMeta("garm-a", gcHost)
		m[BootTimeoutKey] = s
		m[BootCreatedKey] = time.Now().Add(-31 * time.Minute).UTC().Format(time.RFC3339)
		g := &gcCloud{vols: []gcVol{{ID: volID(1), Status: "available", Meta: m}}}
		res, err, _ := gcRun(t, g)
		require.NoError(t, err, s)
		assert.Len(t, res.Reaped, 1, "stamp %q", s)
	}
}

func TestGarbageCollectBoundsTheWorkPerCall(t *testing.T) {
	g := &gcCloud{}
	for i := 1; i <= MaxGCReapPerCall+3; i++ {
		g.vols = append(g.vols, gcVol{ID: volID(i), Status: "available", Meta: bootMeta(fmt.Sprintf("garm-%d", i), gcHost)})
	}
	res, err, _ := gcRun(t, g)
	require.NoError(t, err)
	assert.Len(t, g.deleted, MaxGCReapPerCall)
	assert.Len(t, res.Reaped, MaxGCReapPerCall)
	assert.Equal(t, 3, res.Skipped)
}

func TestGarbageCollectSkipsALockedVolume(t *testing.T) {
	g := &gcCloud{vols: []gcVol{{ID: volID(1), Status: "available", Meta: bootMeta("garm-a", gcHost)}}}
	cli := setupGC(t, g)
	held, err := lockVolume(OfflineLockDir, volID(1))
	require.NoError(t, err)
	res, err := cli.GarbageCollect(context.Background(), GCOptions{HostServerID: gcHost, SnapshotTime: gcSnap()})
	require.NoError(t, err)
	assert.Empty(t, g.deleted)
	assert.Equal(t, 1, res.Skipped)

	held.Release()
	res, err = cli.GarbageCollect(context.Background(), GCOptions{HostServerID: gcHost, SnapshotTime: gcSnap()})
	require.NoError(t, err)
	assert.Len(t, res.Reaped, 1)
}

func TestGarbageCollectDryRunDeletesNothing(t *testing.T) {
	g := &gcCloud{vols: []gcVol{{ID: volID(1), Status: "available", Meta: bootMeta("garm-a", gcHost)}}}
	cli := setupGC(t, g)
	res, err := cli.GarbageCollect(context.Background(), GCOptions{HostServerID: gcHost, DryRun: true, SnapshotTime: gcSnap()})
	require.NoError(t, err)
	assert.Empty(t, g.deleted)
	require.Len(t, res.Reaped, 1)
	assert.True(t, strings.HasPrefix(res.Reaped[0].Reason, "dry-run: "))
}

func TestGarbageCollectUsesTheInjectedClock(t *testing.T) {
	m := bootMeta("garm-a", gcHost)
	m[BootCreatedKey] = time.Now().UTC().Format(time.RFC3339)
	g := &gcCloud{vols: []gcVol{{ID: volID(1), Status: "available", Meta: m}}}
	cli := setupGC(t, g)
	res, err := cli.GarbageCollect(context.Background(), GCOptions{HostServerID: gcHost, SnapshotTime: gcSnap(), Now: func() time.Time { return time.Now().Add(48 * time.Hour) }})
	require.NoError(t, err)
	assert.Len(t, res.Reaped, 1)
}

func TestGarbageCollectFailures(t *testing.T) {
	t.Run("empty host id", func(t *testing.T) {
		g := &gcCloud{vols: []gcVol{{ID: volID(1), Status: "available", Meta: bootMeta("garm-a", "")}}}
		cli := setupGC(t, g)
		res, err := cli.GarbageCollect(context.Background(), GCOptions{SnapshotTime: gcSnap()})
		require.ErrorContains(t, err, "host")
		assert.Empty(t, g.deleted)
		assert.Empty(t, res.Reaped)
	})
	t.Run("list fails", func(t *testing.T) {
		g := &gcCloud{failLst: true}
		cli := setupGC(t, g)
		_, err := cli.GarbageCollect(context.Background(), GCOptions{HostServerID: gcHost, SnapshotTime: gcSnap()})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to list volumes")
	})
	t.Run("no snapshot time", func(t *testing.T) {
		g := &gcCloud{vols: []gcVol{{ID: volID(1), Status: "available", Meta: bootMeta("garm-a", gcHost)}}}
		cli := setupGC(t, g)
		res, err := cli.GarbageCollect(context.Background(), GCOptions{HostServerID: gcHost})
		require.ErrorContains(t, err, "no snapshot time")
		assert.Empty(t, g.deleted)
		assert.Empty(t, res.Reaped)
	})
	t.Run("delete fails", func(t *testing.T) {
		g := &gcCloud{failDel: true, vols: []gcVol{{ID: volID(1), Status: "available", Meta: bootMeta("garm-a", gcHost)}}}
		res, err, _ := gcRun(t, g)
		require.NoError(t, err, "the pass ran: the failure is in the result")
		assert.Empty(t, res.Reaped, "a volume that could not be deleted is not reported reaped")
		require.Len(t, res.Failed, 1)
		assert.Equal(t, volID(1), res.Failed[0].ID)
		assert.Equal(t, "garm-a", res.Failed[0].Name)
		assert.NotEmpty(t, res.Failed[0].Error)
		assert.Equal(t, 0, res.Skipped)
	})
	t.Run("unusable lock dir", func(t *testing.T) {
		// No volume at all: only the lock directory check can fail.
		g := &gcCloud{}
		cli := setupGC(t, g)
		require.NoError(t, os.Chmod(OfflineLockDir, 0o755))
		_, err := cli.GarbageCollect(context.Background(), GCOptions{HostServerID: gcHost, SnapshotTime: gcSnap()})
		require.Error(t, err)
		assert.Empty(t, g.deleted)
	})
	t.Run("bad volume id cannot be locked", func(t *testing.T) {
		g := &gcCloud{vols: []gcVol{{ID: "../etc/passwd", Status: "available", Meta: bootMeta("garm-a", gcHost)}}}
		res, err, _ := gcRun(t, g)
		require.NoError(t, err)
		assert.Empty(t, g.deleted)
		assert.Empty(t, res.Reaped)
		require.Len(t, res.Failed, 1)
		assert.Equal(t, "../etc/passwd", res.Failed[0].ID)
		assert.Equal(t, 0, res.Skipped)
	})
}
