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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/gophercloud/gophercloud/v2/testhelper"
	"github.com/gophercloud/gophercloud/v2/testhelper/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	offVolID    = "11111111-2222-3333-4444-555555555555"
	offSrvID    = "d9072956-1560-487c-97f2-18bdf65ec749"
	offProvID   = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	offSnapID   = "99999999-8888-7777-6666-555555555555"
	offDiskSize = int64(2) << 30
)

// fakeCloud is a stateful Cinder + Nova. Every request is appended to events.
type fakeCloud struct {
	mu        sync.Mutex
	events    []string
	status    string // volume status
	attached  string // server the volume is attached to
	exists    bool
	srvBody   map[string]any
	srvStatus string

	failCreateStatus string // volume status after create ("error")
	failAttach       bool
	stuckAttach      bool // attach never reaches in-use
	failServer       bool
	failCreate       bool
	failDetach       bool
	stuckDetachOnce  bool        // the first detach leaves the volume in-use
	volSize          int         // GiB reported by Cinder; 0 means 2
	getFail          map[int]int // 1-based GET /volumes/{id} call number -> HTTP status to answer
	getCalls         int
	meta             map[string]string // metadata of the volume, as created
	failList         bool              // GET /volumes/detail answers 500
	badList          bool              // GET /volumes/detail answers 200 with an unreadable body
	failServerDelete bool              // server deletion answers 500
	listQueries      []string          // raw query of every GET /volumes/detail
	extraLeftovers   int               // additional old tagged available volumes in the listing
	volImageID       string            // imageRef of the last volume create request
	volReqSize       int               // size of the last volume create request
	onCreateServer   func()            // runs while a server create is handled
}

func (f *fakeCloud) add(e string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func (f *fakeCloud) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *fakeCloud) index(e string) int {
	for i, x := range f.log() {
		if x == e {
			return i
		}
	}
	return -1
}

func setupOfflineCloud(t *testing.T, f *fakeCloud) *OpenstackClient {
	t.Helper()
	statusPollInterval = time.Millisecond
	t.Cleanup(func() { statusPollInterval = 5 * time.Second })
	cleanupWas := cleanupTimeout
	cleanupTimeout = 3 * time.Second
	t.Cleanup(func() { cleanupTimeout = cleanupWas })
	lockDir := OfflineLockDir
	OfflineLockDir = t.TempDir()
	if err := os.Chmod(OfflineLockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { OfflineLockDir = lockDir })
	fs := testhelper.SetupHTTP()
	t.Cleanup(fs.Teardown)
	if f.srvStatus == "" {
		f.srvStatus = "ACTIVE"
	}

	json200 := func(w http.ResponseWriter, code int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		fmt.Fprint(w, body)
	}
	fs.Mux.HandleFunc("POST /volumes", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Volume struct {
				Name       string            `json:"name"`
				SnapshotID string            `json:"snapshot_id"`
				Metadata   map[string]string `json:"metadata"`
				ImageID    string            `json:"imageRef"`
				Size       int               `json:"size"`
			} `json:"volume"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.volImageID, f.volReqSize = req.Volume.ImageID, req.Volume.Size
		if f.failCreate {
			f.events = append(f.events, "create-volume-refused")
			f.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.exists = true
		f.status = "available"
		if f.failCreateStatus != "" {
			f.status = f.failCreateStatus
		}
		f.events = append(f.events, "create-volume:"+req.Volume.Name+":"+req.Volume.SnapshotID+":"+req.Volume.Metadata["garm-pool-id"])
		f.meta = req.Volume.Metadata
		f.mu.Unlock()
		json200(w, http.StatusAccepted, fmt.Sprintf(`{"volume":{"id":%q,"status":"creating","size":2}}`, offVolID))
	})
	fs.Mux.HandleFunc("GET /volumes/detail", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failList {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if f.badList {
			json200(w, http.StatusOK, `{"volumes":"not-a-list"}`)
			return
		}
		f.listQueries = append(f.listQueries, r.URL.RawQuery)
		var entries []string
		for i := 0; i < f.extraLeftovers; i++ {
			entries = append(entries, fmt.Sprintf(`{"id":"%08d-2222-3333-4444-555555555555","status":"available","size":2,"metadata":{%q:"old",%q:"2020-01-01T00:00:00Z",%q:%q},"attachments":[]}`, i+1, OfflineMetadataKey, OfflineCreatedKey, OfflineHostKey, offProvID))
		}
		if f.exists {
			meta, _ := json.Marshal(f.meta)
			att := "[]"
			if f.attached != "" {
				att = fmt.Sprintf(`[{"server_id":%q}]`, f.attached)
			}
			entries = append(entries, fmt.Sprintf(`{"id":%q,"status":%q,"size":2,"metadata":%s,"attachments":%s}`, offVolID, f.status, meta, att))
		}
		json200(w, http.StatusOK, `{"volumes":[`+strings.Join(entries, ",")+`]}`)
	})
	fs.Mux.HandleFunc("GET /volumes/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.getCalls++
		if code, ok := f.getFail[f.getCalls]; ok {
			w.WriteHeader(code)
			return
		}
		if !f.exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		att := "[]"
		if f.attached != "" {
			att = fmt.Sprintf(`[{"server_id":%q}]`, f.attached)
		}
		size := f.volSize
		if size == 0 {
			size = 2
		}
		json200(w, http.StatusOK, fmt.Sprintf(`{"volume":{"id":%q,"status":%q,"size":%d,"attachments":%s}}`, offVolID, f.status, size, att))
	})
	fs.Mux.HandleFunc("DELETE /volumes/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.events = append(f.events, "delete-volume")
		f.exists = false
		w.WriteHeader(http.StatusAccepted)
	})
	fs.Mux.HandleFunc("POST /servers/{sid}/os-volume_attachments", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.events = append(f.events, "attach:"+r.PathValue("sid"))
		if f.failAttach {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.attached = r.PathValue("sid")
		f.status = "in-use"
		if f.stuckAttach {
			f.status = "attaching"
		}
		json200(w, http.StatusOK, fmt.Sprintf(`{"volumeAttachment":{"volumeId":%q,"serverId":%q}}`, offVolID, r.PathValue("sid")))
	})
	fs.Mux.HandleFunc("DELETE /servers/{sid}/os-volume_attachments/{vid}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.events = append(f.events, "detach")
		if f.failDetach {
			f.failDetach = false // only the first detach; the cleanup one succeeds
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if f.stuckDetachOnce {
			f.stuckDetachOnce = false
			w.WriteHeader(http.StatusAccepted)
			return
		}
		f.attached = ""
		f.status = "available"
		w.WriteHeader(http.StatusAccepted)
	})
	fs.Mux.HandleFunc("POST /servers", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.events = append(f.events, "create-server")
		f.srvBody = body
		if f.onCreateServer != nil {
			f.onCreateServer()
		}
		if f.failServer {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		json200(w, http.StatusAccepted, fmt.Sprintf(`{"server":{"id":%q}}`, offSrvID))
	})
	fs.Mux.HandleFunc("GET /servers/{sid}", func(w http.ResponseWriter, r *http.Request) {
		json200(w, http.StatusOK, fmt.Sprintf(`{"server":{"id":%q,"status":%q,"tags":["garm-controller-id=my-controller-id"]}}`, offSrvID, f.srvStatus))
	})
	fs.Mux.HandleFunc("DELETE /servers/{sid}", func(w http.ResponseWriter, r *http.Request) {
		f.add("delete-server")
		if f.failServerDelete {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	fs.Mux.HandleFunc("POST /servers/{sid}/action", func(w http.ResponseWriter, r *http.Request) {
		f.add("delete-server")
		if f.failServerDelete {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	sc := client.ServiceClient(fs)
	return &OpenstackClient{compute: sc, volume: sc, controllerID: "my-controller-id"}
}

type memDisk struct {
	buf       []byte
	syncErr   error
	synced    bool
	closed    bool
	writeSeen bool
}

func (d *memDisk) ReadAt(p []byte, off int64) (int, error) { return copy(p, d.buf[off:]), nil }
func (d *memDisk) WriteAt(p []byte, off int64) (int, error) {
	d.writeSeen = true
	return copy(d.buf[off:], p), nil
}
func (d *memDisk) Sync() error  { d.synced = true; return d.syncErr }
func (d *memDisk) Close() error { d.closed = true; return nil }

type fakeOpener struct {
	f       *fakeCloud
	disk    *memDisk
	err     error
	gotID   string
	gotSize int64
}

func (o *fakeOpener) Open(_ context.Context, id string, size int64) (Device, error) {
	o.gotID, o.gotSize = id, size
	if o.err != nil {
		return nil, o.err
	}
	return o.disk, nil
}

type fakeEditor struct {
	f        *fakeCloud
	err      error
	gotName  string
	gotSize  int64
	sawAttch bool
}

func (e *fakeEditor) Edit(_ context.Context, dev ReadWriterAt, size int64, name string) error {
	e.gotName, e.gotSize = name, size
	e.f.add("edit")
	if _, err := dev.WriteAt([]byte("RENAMED"), 0); err != nil {
		return err
	}
	return e.err
}

func offlineFixture(f *fakeCloud) (OfflineSpec, *fakeEditor, *fakeOpener) {
	ed := &fakeEditor{f: f}
	op := &fakeOpener{f: f, disk: &memDisk{buf: make([]byte, 64)}}
	return OfflineSpec{
		RunnerName:       "garm-abc123",
		SnapshotID:       offSnapID,
		VolumeType:       "ceph",
		Metadata:         map[string]string{"garm-pool-id": "pool-1"},
		ProviderServerID: offProvID,
		Editor:           ed,
		Devices:          op,
		VolumeTimeout:    2 * time.Second,
		AttachTimeout:    2 * time.Second,
	}, ed, op
}

func TestOfflineHappyPath(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	spec, ed, op := offlineFixture(f)

	srv, err := cli.CreateServerFromOfflineEditedVolume(context.Background(),
		servers.CreateOpts{Name: "garm-abc123", ImageRef: "must-be-cleared", FlavorRef: "fl"}, spec)
	require.NoError(t, err)
	assert.Equal(t, offSrvID, srv.ID)

	want := []string{
		"create-volume:garm-abc123:" + offSnapID + ":pool-1",
		"attach:" + offProvID,
		"edit",
		"detach",
		"create-server",
	}
	assert.Equal(t, want, f.log())

	assert.Equal(t, offVolID, op.gotID)
	assert.Equal(t, offDiskSize, op.gotSize)
	assert.Equal(t, offDiskSize, ed.gotSize)
	assert.Equal(t, "garm-abc123", ed.gotName)
	assert.True(t, op.disk.synced, "device was not fsynced")
	assert.True(t, op.disk.closed, "device was not closed")

	srvBody := f.srvBody["server"].(map[string]any)
	if v, ok := srvBody["imageRef"]; ok {
		assert.Equal(t, "", v, "imageRef must be cleared")
	}
	bdm := srvBody["block_device_mapping_v2"].([]any)
	require.Len(t, bdm, 1)
	b := bdm[0].(map[string]any)
	assert.Equal(t, "volume", b["source_type"])
	assert.Equal(t, "volume", b["destination_type"])
	assert.Equal(t, offVolID, b["uuid"])
	assert.Equal(t, true, b["delete_on_termination"])
	assert.EqualValues(t, 0, b["boot_index"])
}

func TestOfflineFailuresDiscardTheVolume(t *testing.T) {
	cases := []struct {
		name         string
		setup        func(*fakeCloud, *fakeEditor, *fakeOpener)
		wantDetach   bool
		wantInEvents []string
	}{
		{"volume goes to error", func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.failCreateStatus = "error" }, false, nil},
		{"attach refused", func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.failAttach = true }, false, []string{"attach:" + offProvID}},
		{"attach never completes", func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.stuckAttach = true }, true, nil},
		{"device does not appear", func(_ *fakeCloud, _ *fakeEditor, o *fakeOpener) { o.err = errors.New("no device") }, true, nil},
		{"editor fails", func(_ *fakeCloud, e *fakeEditor, _ *fakeOpener) { e.err = errors.New("no room") }, true, []string{"edit"}},
		{"fsync fails", func(_ *fakeCloud, _ *fakeEditor, o *fakeOpener) { o.disk.syncErr = errors.New("EIO") }, true, []string{"edit"}},
		{"server create fails", func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.failServer = true }, false, []string{"create-server"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCloud{}
			cli := setupOfflineCloud(t, f)
			spec, ed, op := offlineFixture(f)
			spec.AttachTimeout = 50 * time.Millisecond
			tc.setup(f, ed, op)

			_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(),
				servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
			require.Error(t, err)

			assert.False(t, f.exists, "volume leaked after failure: events %v", f.log())
			del := f.index("delete-volume")
			require.GreaterOrEqual(t, del, 0, "volume not deleted: %v", f.log())
			if tc.wantDetach {
				d := f.index("detach")
				require.GreaterOrEqual(t, d, 0, "volume not detached: %v", f.log())
				assert.Less(t, d, del, "volume deleted before being detached: %v", f.log())
			}
			for _, e := range tc.wantInEvents {
				assert.GreaterOrEqual(t, f.index(e), 0, "missing event %s in %v", e, f.log())
			}
			if tc.name == "device does not appear" || tc.name == "editor fails" || tc.name == "fsync fails" {
				assert.True(t, op.disk.closed || op.err != nil)
			}
			if tc.name != "server create fails" {
				assert.Equal(t, -1, f.index("create-server"), "server must not be created: %v", f.log())
			}
		})
	}
}

// Each failure must surface its own cause (not just "some error"), and the
// cleanup must leave no volume behind.
func TestOfflineFailureCauses(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(*fakeCloud, *fakeEditor, *fakeOpener)
		wantErr  string
		notErr   string
		noVolume bool // the volume never existed: nothing to delete
	}{
		{name: "create refused", setup: func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.failCreate = true },
			wantErr: "failed to create volume from snapshot", noVolume: true},
		{name: "wait read fails", setup: func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.getFail = map[int]int{1: 500} },
			wantErr: "could not read volume"},
		{name: "volume in error status", setup: func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.failCreateStatus = "error" },
			wantErr: "is in status error"},
		{name: "volume read fails", setup: func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.getFail = map[int]int{2: 500} },
			wantErr: "failed to read volume"},
		{name: "volume size zero", setup: func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.volSize = -1 },
			wantErr: "reports size"},
		{name: "attach refused", setup: func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.failAttach = true },
			wantErr: "failed to attach volume"},
		{name: "attach stuck", setup: func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.stuckAttach = true },
			wantErr: "did not become in-use"},
		{name: "device cannot be opened", setup: func(_ *fakeCloud, _ *fakeEditor, o *fakeOpener) { o.err = errors.New("no device") },
			wantErr: "failed to open the device"},
		{name: "editor fails", setup: func(_ *fakeCloud, e *fakeEditor, _ *fakeOpener) { e.err = errors.New("no room") },
			wantErr: "offline edit of volume"},
		{name: "fsync fails", setup: func(_ *fakeCloud, _ *fakeEditor, o *fakeOpener) { o.disk.syncErr = errors.New("EIO") },
			wantErr: "failed to fsync the device"},
		{name: "detach refused", setup: func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.failDetach = true },
			wantErr: "failed to detach volume"},
		{name: "detach never completes", setup: func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) { f.stuckDetachOnce = true },
			wantErr: "did not become available after detach"},
		{name: "cleanup read fails", setup: func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) {
			f.failCreateStatus = "error"
			f.getFail = map[int]int{2: 500}
		}, wantErr: "cleanup: failed to read volume"},
		{name: "volume already gone at cleanup", setup: func(f *fakeCloud, _ *fakeEditor, _ *fakeOpener) {
			f.failCreateStatus = "error"
			f.getFail = map[int]int{2: 404}
		}, wantErr: "is in status error", notErr: "cleanup"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCloud{}
			cli := setupOfflineCloud(t, f)
			spec, ed, op := offlineFixture(f)
			spec.AttachTimeout = 50 * time.Millisecond
			tc.setup(f, ed, op)

			_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(),
				servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			if tc.notErr != "" {
				assert.NotContains(t, err.Error(), tc.notErr)
			}
			assert.False(t, f.exists, "volume leaked: %v", f.log())
			if tc.noVolume {
				assert.Equal(t, -1, f.index("delete-volume"), "nothing to delete: %v", f.log())
			} else {
				assert.GreaterOrEqual(t, f.index("delete-volume"), 0, "volume not deleted: %v", f.log())
			}
			assert.Equal(t, -1, f.index("create-server"), "server must not be created: %v", f.log())
		})
	}
}

func TestOfflineValidation(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	base, _, _ := offlineFixture(f)
	mut := map[string]func(*OfflineSpec){
		"runner":   func(s *OfflineSpec) { s.RunnerName = "" },
		"snapshot": func(s *OfflineSpec) { s.SnapshotID = "nope" },
		"server":   func(s *OfflineSpec) { s.ProviderServerID = "" },
		"editor":   func(s *OfflineSpec) { s.Editor = nil },
		"devices":  func(s *OfflineSpec) { s.Devices = nil },
	}
	for name, m := range mut {
		t.Run(name, func(t *testing.T) {
			s := base
			m(&s)
			_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{}, s)
			require.Error(t, err)
			assert.Empty(t, f.log(), "nothing may be created when the spec is invalid")
		})
	}
}

func TestDeviceNames(t *testing.T) {
	got := deviceNames("11111111-2222-3333-4444-555555555555")
	assert.Equal(t, []string{
		"virtio-11111111-2222-3333-4",
		"scsi-0QEMU_QEMU_HARDDISK_11111111-2222-3333-4",
		"scsi-SQEMU_QEMU_HARDDISK_11111111-2222-3333-4",
	}, got)
	assert.Equal(t, []string{"virtio-abc", "scsi-0QEMU_QEMU_HARDDISK_abc", "scsi-SQEMU_QEMU_HARDDISK_abc"}, deviceNames("abc"))
}

func TestByIDOpener(t *testing.T) {
	dir := t.TempDir()
	name := deviceNames(offVolID)[0]
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), make([]byte, 4096), 0o600))
	// a partition link must never be taken for the disk
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+"-part1"), make([]byte, 10), 0o600))

	t.Run("matching size", func(t *testing.T) {
		d, err := ByIDOpener{Dir: dir, Timeout: time.Second}.Open(context.Background(), offVolID, 4096)
		require.NoError(t, err)
		_, err = d.WriteAt([]byte("x"), 0)
		require.NoError(t, err)
		require.NoError(t, d.Sync())
		require.NoError(t, d.Close())
	})
	t.Run("size mismatch refused", func(t *testing.T) {
		_, err := ByIDOpener{Dir: dir, Timeout: time.Second}.Open(context.Background(), offVolID, 8192)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing")
	})
	t.Run("seek failure refused", func(t *testing.T) {
		old := seekEnd
		seekEnd = func(*os.File) (int64, error) { return 0, errors.New("ESPIPE") }
		defer func() { seekEnd = old }()
		_, err := ByIDOpener{Dir: dir, Timeout: time.Second}.Open(context.Background(), offVolID, 4096)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot size")
	})
	t.Run("absent device times out", func(t *testing.T) {
		start := time.Now()
		_, err := ByIDOpener{Dir: t.TempDir(), Timeout: 200 * time.Millisecond}.Open(context.Background(), offVolID, 4096)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "udev")
		assert.Less(t, time.Since(start), 5*time.Second)
	})
	t.Run("scsi spelling", func(t *testing.T) {
		d2 := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(d2, deviceNames(offVolID)[2]), make([]byte, 512), 0o600))
		d, err := ByIDOpener{Dir: d2, Timeout: time.Second}.Open(context.Background(), offVolID, 512)
		require.NoError(t, err)
		require.NoError(t, d.Close())
	})
}

func TestOwnServerID(t *testing.T) {
	doc := func(code int, body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			io.WriteString(w, body)
		}))
	}
	ctx := context.Background()

	t.Run("configured wins and never asks the network", func(t *testing.T) {
		id, err := OwnServerID(ctx, offProvID, "http://127.0.0.1:1/unreachable")
		require.NoError(t, err)
		assert.Equal(t, offProvID, id)
	})
	t.Run("configured but not a UUID", func(t *testing.T) {
		_, err := OwnServerID(ctx, "my-server", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "provider_server_id")
	})
	t.Run("metadata uuid", func(t *testing.T) {
		s := doc(200, `{"uuid":"`+offProvID+`","name":"garm"}`)
		defer s.Close()
		id, err := OwnServerID(ctx, "", s.URL)
		require.NoError(t, err)
		assert.Equal(t, offProvID, id)
	})
	for name, c := range map[string]struct {
		s    *httptest.Server
		want string
	}{
		"404":         {doc(404, ""), "HTTP 404"},
		"no uuid":     {doc(200, `{"name":"x"}`), "no valid uuid"},
		"bad uuid":    {doc(200, `{"uuid":"zzz"}`), "no valid uuid"},
		"not json":    {doc(200, `<html>`), "unreadable metadata document"},
		"huge answer": {doc(200, `{"uuid":"`+strings.Repeat("a", 3<<20)+`"}`), "unreadable metadata document"},
	} {
		t.Run("refused: "+name, func(t *testing.T) {
			defer c.s.Close()
			_, err := OwnServerID(ctx, "", c.s.URL)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
		})
	}
	t.Run("refused: unreachable", func(t *testing.T) {
		s := doc(200, "")
		url := s.URL
		s.Close()
		_, err := OwnServerID(ctx, "", url)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unreachable")
	})
	t.Run("refused: malformed URL", func(t *testing.T) {
		_, err := OwnServerID(ctx, "", "http://[::1")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "unreachable")
	})
}
