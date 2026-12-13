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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// OfflineLockDir holds one lock file per volume being prepared for an offline
// edit. GARM starts one provider process per command, so the processes that
// create and reap volumes are different processes: only a lock the kernel
// owns can tell them apart. The directory must be private to the unit user
// (mode 0700); the systemd unit creates it with RuntimeDirectory=garm-offline.
var OfflineLockDir = "/run/garm-offline"

// ErrVolumeLocked is returned when another process holds the lock of a volume.
var ErrVolumeLocked = errors.New("volume is locked by another process")

// volumeLock is an exclusive advisory lock (flock) on the lock file of one
// volume. The kernel drops it when the process dies, SIGKILL included, which
// is what makes the volume of a crashed create reapable.
type volumeLock struct {
	f    *os.File
	path string
}

// afterLockHook runs between taking the flock and checking the file is still
// the one named by the path. A test seam: it simulates the previous holder
// unlinking the file in that window.
var afterLockHook func(path string)

// lockVolume takes the lock of volID without waiting. It returns
// ErrVolumeLocked when someone else holds it.
func lockVolume(dir, volID string) (*volumeLock, error) {
	if !IsUUID(volID) {
		return nil, fmt.Errorf("offline lock: volume id %q is not a UUID", volID)
	}
	if err := prepareLockDir(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, volID+".lock")
	f, err := openLockFile(path)
	if err != nil {
		return nil, fmt.Errorf("offline lock: failed to open %s: %w", path, err)
	}
	if err := tryFlock(f); err != nil {
		f.Close()
		return nil, err
	}
	if afterLockHook != nil {
		afterLockHook(path)
	}
	// The previous holder unlinks the file before it unlocks: a lock taken on
	// an unlinked file protects nothing, so it counts as held.
	if !sameLockFile(f, path) {
		f.Close()
		return nil, ErrVolumeLocked
	}
	return &volumeLock{f: f, path: path}, nil
}

// sameLockFile reports whether path still names the file f was opened on.
func sameLockFile(f *os.File, path string) bool {
	fi, ferr := f.Stat()
	pi, perr := os.Lstat(path)
	return ferr == nil && perr == nil && os.SameFile(fi, pi)
}

// prepareLockDir creates dir (mode 0700) when it is absent, and refuses one
// that is not a private directory of the current user.
func prepareLockDir(dir string) error {
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err = os.Mkdir(dir, 0o700); err != nil {
			return fmt.Errorf("offline lock: cannot create %s (the garm unit needs RuntimeDirectory=garm-offline): %w", dir, err)
		}
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return fmt.Errorf("offline lock: cannot read %s: %w", dir, err)
	}
	return checkLockDir(dir, fi)
}

// Release unlinks the lock file, then unlocks it. It is safe on a nil lock.
func (l *volumeLock) Release() {
	if l == nil {
		return
	}
	_ = os.Remove(l.path)
	_ = l.f.Close()
}
