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

//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package client

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Environment of the helper process: the test binary re-executes itself, which
// is what makes the second party a real process with its own file descriptions.
const (
	helperModeEnv = "GARM_OFFLINE_TEST_HELPER"
	helperDirEnv  = "GARM_OFFLINE_TEST_DIR"
	helperURLEnv  = "GARM_OFFLINE_TEST_URL"
	helperVolEnv  = "GARM_OFFLINE_TEST_VOL"
)

// TestOfflineLockHelper is not a test: it is the body of the helper process.
// "hold" takes the lock of a volume and keeps it until stdin closes; "reap"
// runs the reaper against the parent's fake cloud and exits.
func TestOfflineLockHelper(t *testing.T) {
	mode := os.Getenv(helperModeEnv)
	if mode == "" {
		t.Skip("only runs as the helper process of another test")
	}
	OfflineLockDir = os.Getenv(helperDirEnv)
	statusPollInterval = time.Millisecond
	switch mode {
	case "hold":
		lk, err := lockVolume(OfflineLockDir, os.Getenv(helperVolEnv))
		if err != nil {
			fmt.Println("error:", err)
			os.Exit(2)
		}
		fmt.Println("locked")
		_, _ = bufio.NewReader(os.Stdin).ReadByte()
		lk.Release()
		os.Exit(0)
	case "reap":
		sc := &gophercloud.ServiceClient{ProviderClient: &gophercloud.ProviderClient{TokenID: "t"}, Endpoint: os.Getenv(helperURLEnv)}
		cli := &OpenstackClient{compute: sc, volume: sc, controllerID: "my-controller-id"}
		if err := cli.ReapOfflineVolumes(context.Background(), offProvID); err != nil {
			fmt.Println("error:", err)
			os.Exit(2)
		}
		fmt.Println("reaped-call-done")
		os.Exit(0)
	}
	os.Exit(3)
}

func helperCmd(t *testing.T, mode string, cli *OpenstackClient) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestOfflineLockHelper$", "-test.v")
	cmd.Env = append(os.Environ(),
		helperModeEnv+"="+mode,
		helperDirEnv+"="+OfflineLockDir,
		helperURLEnv+"="+cli.compute.Endpoint,
		helperVolEnv+"="+offVolID,
	)
	return cmd
}

// runReapProcess runs the reaper in a second process and waits for it.
func runReapProcess(t *testing.T, cli *OpenstackClient) {
	t.Helper()
	out, err := helperCmd(t, "reap", cli).CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "reaped-call-done", "the helper did not run: %s", out)
}

// The lock a process holds is honoured by the reaper of another process, and
// is free again once its holder released it.
func TestReaperProcessSkipsAVolumeThisProcessHolds(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	makeLeftover(f)

	lk, err := lockVolume(OfflineLockDir, offVolID)
	require.NoError(t, err)
	runReapProcess(t, cli)
	assert.Equal(t, -1, f.index("delete-volume"), "the second process touched a locked volume: %v", f.log())
	assert.True(t, volumeExists(f))

	lk.Release()
	runReapProcess(t, cli)
	assert.GreaterOrEqual(t, f.index("delete-volume"), 0, "an unlocked leftover must be reaped: %v", f.log())
	assert.False(t, volumeExists(f))
}

// The fake is served by other goroutines: its fields are read and written
// under its mutex.
func makeLeftover(f *fakeCloud) {
	f.mu.Lock()
	defer f.mu.Unlock()
	leftover(f, "available")
}

func volumeExists(f *fakeCloud) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exists
}

// The other direction: a create in another process holds the lock, this
// process reaps and must leave the volume alone. The kernel then drops the lock
// of the SIGKILLed holder, whose volume becomes reapable.
func TestReaperSkipsAVolumeAnotherProcessHoldsAndTakesItOnceItDied(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	makeLeftover(f)

	cmd := helperCmd(t, "hold", cli)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	done := false
	defer func() {
		if !done {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	defer stdin.Close()

	r := bufio.NewReader(stdout)
	for {
		line, err := r.ReadString('\n')
		require.NoError(t, err, "the holder never locked the volume")
		if line == "locked\n" {
			break
		}
	}

	require.NoError(t, cli.ReapOfflineVolumes(context.Background(), offProvID))
	assert.Equal(t, -1, f.index("delete-volume"), "the reaper touched a volume another process holds: %v", f.log())
	assert.True(t, volumeExists(f))

	_, err = lockVolume(OfflineLockDir, offVolID)
	require.ErrorIs(t, err, ErrVolumeLocked)

	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	done = true

	require.NoError(t, cli.ReapOfflineVolumes(context.Background(), offProvID))
	assert.GreaterOrEqual(t, f.index("delete-volume"), 0, "the lock of a dead holder must be free: %v", f.log())
	assert.False(t, volumeExists(f))
}

func TestLockVolumeRefusesAnythingButAUUID(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	for _, id := range []string{"", "../escape", "not-a-uuid", offVolID + "/x"} {
		lk, err := lockVolume(dir, id)
		require.ErrorContains(t, err, "is not a UUID", "id %q", id)
		assert.Nil(t, lk)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "a refused id must not leave a file behind")

	lk, err := lockVolume(dir, offVolID)
	require.NoError(t, err)
	lk.Release()
}

func TestLockVolumeIsExclusiveAndReleaseFreesIt(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	a, err := lockVolume(dir, offVolID)
	require.NoError(t, err)
	b, err := lockVolume(dir, offVolID)
	require.ErrorIs(t, err, ErrVolumeLocked)
	assert.Nil(t, b)

	a.Release()
	assert.NoFileExists(t, filepath.Join(dir, offVolID+".lock"))
	c, err := lockVolume(dir, offVolID)
	require.NoError(t, err)
	c.Release()
}

func TestReleaseOfNilLockIsSafe(t *testing.T) {
	var lk *volumeLock
	assert.NotPanics(t, lk.Release)
}

// A lock taken on a file that was unlinked meanwhile protects nothing.
func TestSameLockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	f, err := openLockFile(path)
	require.NoError(t, err)
	defer f.Close()
	assert.True(t, sameLockFile(f, path))

	require.NoError(t, os.Remove(path))
	assert.False(t, sameLockFile(f, path), "unlinked")

	g, err := openLockFile(path)
	require.NoError(t, err)
	defer g.Close()
	assert.False(t, sameLockFile(f, path), "recreated: another file")
	assert.True(t, sameLockFile(g, path))

	require.NoError(t, f.Close())
	assert.False(t, sameLockFile(f, path), "closed")
}

// The lock path is never followed: a symlink planted there must not redirect
// the lock, or the file a create would truncate.
func TestLockVolumeDoesNotFollowASymlink(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(target, []byte("keep"), 0o600))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, offVolID+".lock")))

	_, err := lockVolume(dir, offVolID)
	require.ErrorContains(t, err, "failed to open")
	b, rerr := os.ReadFile(target)
	require.NoError(t, rerr)
	assert.Equal(t, "keep", string(b))
}

func TestPrepareLockDir(t *testing.T) {
	t.Run("created private when absent", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "garm-offline")
		require.NoError(t, prepareLockDir(dir))
		fi, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm())
	})
	t.Run("an existing private directory is accepted", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o700))
		require.NoError(t, prepareLockDir(dir))
	})
	t.Run("a directory others can enter is refused", func(t *testing.T) {
		for _, mode := range []os.FileMode{0o755, 0o710, 0o707} {
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, mode))
			require.ErrorContains(t, prepareLockDir(dir), "want 0700", "mode %o", mode)
		}
	})
	t.Run("a file is refused", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "f")
		require.NoError(t, os.WriteFile(p, nil, 0o600))
		require.ErrorContains(t, prepareLockDir(p), "is not a directory")
	})
	t.Run("a symlink to a private directory is refused", func(t *testing.T) {
		real := t.TempDir()
		require.NoError(t, os.Chmod(real, 0o700))
		link := filepath.Join(t.TempDir(), "link")
		require.NoError(t, os.Symlink(real, link))
		require.ErrorContains(t, prepareLockDir(link), "is not a directory")
	})
	t.Run("a missing parent names the systemd setting", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "no", "such", "garm-offline")
		require.ErrorContains(t, prepareLockDir(dir), "RuntimeDirectory=garm-offline")
	})
	t.Run("an unreadable parent is reported", func(t *testing.T) {
		parent := t.TempDir()
		dir := filepath.Join(parent, "d")
		require.NoError(t, os.Mkdir(dir, 0o700))
		require.NoError(t, os.Chmod(parent, 0))
		defer os.Chmod(parent, 0o700)
		if os.Geteuid() == 0 {
			t.Skip("root reads everything")
		}
		require.ErrorContains(t, prepareLockDir(dir), "cannot read")
	})
}
