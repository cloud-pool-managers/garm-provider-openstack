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
	"os"
	"path/filepath"
	"time"
)

// DefaultByIDDir is where udev names block devices after their serial.
const DefaultByIDDir = "/dev/disk/by-id"

// serialLen is how many characters of the volume id Nova gives the disk as
// its serial: the virtio serial field holds 20 bytes.
const serialLen = 20

// ByIDOpener opens the device of a volume through /dev/disk/by-id.
type ByIDOpener struct {
	// Dir is DefaultByIDDir when empty.
	Dir string
	// Timeout bounds the wait for the device to appear; DefaultDeviceTimeout
	// when zero.
	Timeout time.Duration
}

// deviceNames lists the by-id spellings of a volume's disk: virtio-blk
// (virtio-<serial>) and virtio-scsi / scsi (scsi-0QEMU_QEMU_HARDDISK_<serial>
// and scsi-SQEMU_QEMU_HARDDISK_<serial>).
func deviceNames(volumeID string) []string {
	serial := volumeID
	if len(serial) > serialLen {
		serial = serial[:serialLen]
	}
	return []string{
		"virtio-" + serial,
		"scsi-0QEMU_QEMU_HARDDISK_" + serial,
		"scsi-SQEMU_QEMU_HARDDISK_" + serial,
	}
}

// seekEnd sizes an opened device; a variable so a test can make it fail.
var seekEnd = func(f *os.File) (int64, error) { return f.Seek(0, io.SeekEnd) }

func (b ByIDOpener) Open(ctx context.Context, volumeID string, size int64) (Device, error) {
	dir := b.Dir
	if dir == "" {
		dir = DefaultByIDDir
	}
	timeout := b.Timeout
	if timeout <= 0 {
		timeout = DefaultDeviceTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		for _, name := range deviceNames(volumeID) {
			// The partition links (-part1) have another name; only the whole disk matches.
			path := filepath.Join(dir, name)
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				continue
			}
			got, serr := seekEnd(f)
			if serr != nil {
				f.Close()
				return nil, fmt.Errorf("cannot size %s: %w", path, serr)
			}
			if got != size {
				f.Close()
				return nil, fmt.Errorf("%s is %d bytes, volume is %d bytes: refusing to write to it", path, got, size)
			}
			return f, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("no device %v appeared in %s (is the udev rule installed and the garm user allowed to open it?): %w", deviceNames(volumeID), dir, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// DefaultMetadataURL is the OpenStack metadata service document of this instance.
const DefaultMetadataURL = "http://169.254.169.254/openstack/latest/meta_data.json"

// maxMetadataBytes bounds the metadata document read.
const maxMetadataBytes = 1 << 20

// MetadataAttempts and MetadataRetryDelay bound OwnServerIDRetry.
var (
	MetadataAttempts   = 4
	MetadataRetryDelay = 2 * time.Second
)

// OwnServerIDRetry is OwnServerID, retried when the metadata service fails: a
// single timeout must not silently demote a boot volume to the untagged,
// uncollectable kind. A configured id never needs the network and is not retried.
func OwnServerIDRetry(ctx context.Context, configured, metadataURL string) (string, error) {
	var err error
	for i := 0; i < MetadataAttempts; i++ {
		var id string
		id, err = OwnServerID(ctx, configured, metadataURL)
		if err == nil || configured != "" {
			return id, err
		}
		if i == MetadataAttempts-1 {
			break
		}
		select {
		case <-ctx.Done():
			return "", errors.Join(err, ctx.Err())
		case <-time.After(MetadataRetryDelay):
		}
	}
	return "", fmt.Errorf("after %d attempts: %w", MetadataAttempts, err)
}

// OwnServerID returns configured when set, else the `uuid` of the metadata
// service document at metadataURL (DefaultMetadataURL when empty). It refuses
// when neither answers: the volume must never be attached to a guessed server.
func OwnServerID(ctx context.Context, configured, metadataURL string) (string, error) {
	if configured != "" {
		if !IsUUID(configured) {
			return "", fmt.Errorf("provider_server_id %q is not a UUID", configured)
		}
		return configured, nil
	}
	if metadataURL == "" {
		metadataURL = DefaultMetadataURL
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("provider_server_id is not set and the metadata service is unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("provider_server_id is not set and the metadata service answered HTTP %d", resp.StatusCode)
	}
	var doc struct {
		UUID string `json:"uuid"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMetadataBytes)).Decode(&doc); err != nil {
		return "", fmt.Errorf("unreadable metadata document: %w", err)
	}
	if !IsUUID(doc.UUID) {
		return "", fmt.Errorf("metadata document has no valid uuid")
	}
	return doc.UUID, nil
}
