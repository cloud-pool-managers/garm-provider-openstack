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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func openLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
}

// tryFlock takes LOCK_EX|LOCK_NB. EWOULDBLOCK means another open file
// description holds it, in this process or in another one.
func tryFlock(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrVolumeLocked
	}
	if err != nil {
		return fmt.Errorf("offline lock: flock: %w", err)
	}
	return nil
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

// checkLockDir requires a real directory owned by the current user that
// nobody else can enter.
func checkLockDir(dir string, fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.IsDir():
		return fmt.Errorf("offline lock: %s is not a directory", dir)
	case !ok || int(st.Uid) != os.Geteuid():
		return fmt.Errorf("offline lock: %s is not owned by the user running garm", dir)
	case fi.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("offline lock: %s has mode %o, want 0700", dir, fi.Mode().Perm())
	}
	return nil
}
