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

//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package client

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A lock directory that cannot be prepared fails the lock, it is not ignored.
func TestLockVolumeRefusesAnUnusableDir(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))
	lk, err := lockVolume(dir, offVolID)
	require.Error(t, err)
	assert.Nil(t, lk)
	assert.NotErrorIs(t, err, ErrVolumeLocked)
	assert.NoFileExists(t, filepath.Join(dir, offVolID+".lock"))
}

// A directory that cannot even be inspected is refused with its name.
func TestPrepareLockDirRefusesAnUnreadablePath(t *testing.T) {
	file := filepath.Join(t.TempDir(), "plain")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	err := prepareLockDir(filepath.Join(file, "sub"))
	require.ErrorContains(t, err, "cannot read")
}

// The previous holder unlinks the file between our open and our flock: the
// lock we got protects nothing and must count as held.
func TestLockVolumeTreatsAnUnlinkedFileAsHeld(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	afterLockHook = func(path string) { require.NoError(t, os.Remove(path)) }
	t.Cleanup(func() { afterLockHook = nil })

	lk, err := lockVolume(dir, offVolID)
	assert.ErrorIs(t, err, ErrVolumeLocked)
	assert.Nil(t, lk)
}

func TestSameLockFileRefusesAMissingPathAndAClosedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	f, err := openLockFile(path)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	assert.False(t, sameLockFile(f, path), "path missing")
	require.NoError(t, f.Close())
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	assert.False(t, sameLockFile(f, path), "file closed")
}

// A flock failure other than "someone holds it" is an error of its own, not a
// held lock.
func TestTryFlockReportsAnUnexpectedError(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "x")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	err = tryFlock(f)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrVolumeLocked)
}

// A volume the reaper cannot read is an error, and the wait for it does not
// run to the cleanup timeout.
func TestReapReportsAnUnreadableLeftover(t *testing.T) {
	old := cleanupTimeout
	cleanupTimeout = 3 * time.Second
	t.Cleanup(func() { cleanupTimeout = old })

	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	leftover(f, "available")
	f.getFail = map[int]int{1: 500}

	start := time.Now()
	err := cli.ReapOfflineVolumes(context.Background(), offProvID)
	require.ErrorContains(t, err, "cleanup: failed to read volume")
	assert.Less(t, time.Since(start), 2*time.Second)
}
