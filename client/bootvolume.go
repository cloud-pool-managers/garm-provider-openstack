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
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
)

// Volume metadata set, in the create request itself, on every boot volume the
// provider creates. BootMetadataKey holds the runner name, BootCreatedKey the
// creation time (RFC 3339, UTC), BootHostKey the Nova server id of the GARM
// host (only that host reaps the volume) and BootTimeoutKey the create timeout
// in seconds, from which the garbage collector derives the age floor.
const (
	BootMetadataKey = "garm-boot"
	BootCreatedKey  = "garm-boot-created"
	BootHostKey     = "garm-boot-host"
	BootTimeoutKey  = "garm-boot-timeout"

	// DefaultBootVolumeTimeout bounds the wait for the volume to become
	// available when the pool sets no create_timeout_seconds. It is larger than
	// the ~183 s that Nova itself waits.
	DefaultBootVolumeTimeout = 5 * time.Minute
)

// BootVolumeSpec describes the root volume the provider creates itself.
type BootVolumeSpec struct {
	RunnerName string
	// Exactly one of SnapshotID and ImageID is set.
	SnapshotID string
	ImageID    string
	// SizeGB is the size of the volume; 0 lets Cinder use the snapshot's.
	SizeGB     int
	VolumeType string
	Metadata   map[string]string
	// ProviderServerID is the Nova server id of this GARM host, stamped on the
	// volume.
	ProviderServerID string
	// VolumeTimeout bounds the wait for "available"; zero means
	// DefaultBootVolumeTimeout. Timeout is the pool's create timeout, recorded
	// on the volume (zero: not recorded).
	VolumeTimeout time.Duration
	Timeout       time.Duration
}

// CheckBootLocks reports whether the lock directory of the boot volumes is
// usable on this host (flock available, directory private to this user). The
// provider falls back to the volume Nova builds when it is not.
func CheckBootLocks() error { return prepareLockDir(OfflineLockDir) }

func (s *BootVolumeSpec) validate() error {
	switch {
	case s.RunnerName == "":
		return errors.New("boot volume: empty runner name")
	case (s.SnapshotID == "") == (s.ImageID == ""):
		return errors.New("boot volume: exactly one of snapshot id and image id is required")
	case s.SnapshotID != "" && !IsUUID(s.SnapshotID):
		return errors.New("boot volume: snapshot id is not a UUID")
	case s.ProviderServerID == "":
		return errors.New("boot volume: provider server id is unknown")
	}
	return nil
}

// CreateServerFromOwnVolume creates the root volume itself (tagged in the
// create request), waits for it to be available within spec.VolumeTimeout,
// holds the volume's flock until the server create returned, and boots
// createOpts' server from it with delete_on_termination. On any failure after
// the volume exists it is deleted in-path; a volume still in "creating" cannot
// be deleted: it is logged and left in place. Volumes from an image carry no
// availability zone (Cinder picks its default).
// createOpts.BlockDevice and ImageRef are replaced.
func (o *OpenstackClient) CreateServerFromOwnVolume(ctx context.Context, createOpts servers.CreateOpts, spec BootVolumeSpec, opts ...CreateOption) (ServerWithExt, error) {
	if err := spec.validate(); err != nil {
		return ServerWithExt{}, err
	}
	// Fail before anything exists in the cloud when the lock directory is unusable.
	if err := prepareLockDir(OfflineLockDir); err != nil {
		return ServerWithExt{}, err
	}
	timeout := spec.VolumeTimeout
	if timeout <= 0 {
		timeout = DefaultBootVolumeTimeout
	}

	meta := map[string]string{}
	for k, v := range spec.Metadata {
		meta[k] = v
	}
	// Set last: a user property must not be able to hide the volume from the collector.
	meta[BootMetadataKey] = spec.RunnerName
	meta[BootCreatedKey] = time.Now().UTC().Format(time.RFC3339)
	meta[BootHostKey] = spec.ProviderServerID
	if spec.Timeout > 0 {
		meta[BootTimeoutKey] = strconv.FormatInt(int64(spec.Timeout/time.Second), 10)
	}
	vol, err := volumes.Create(ctx, o.volume, volumes.CreateOpts{
		Name:       spec.RunnerName,
		Size:       spec.SizeGB,
		SnapshotID: spec.SnapshotID,
		ImageID:    spec.ImageID,
		VolumeType: spec.VolumeType,
		Metadata:   meta,
	}, nil).Extract()
	if err != nil {
		return ServerWithExt{}, fmt.Errorf("failed to create boot volume: %w", err)
	}
	volID := vol.ID
	// From here the collector skips the volume; the instants before this line
	// are covered by its age floor.
	lk, err := lockVolume(OfflineLockDir, volID)
	defer lk.Release()
	if err != nil {
		return ServerWithExt{}, errors.Join(fmt.Errorf("failed to lock volume %s: %w", volID, err), o.discardBootVolume(ctx, volID))
	}

	if err := o.waitVolumeStatus(ctx, volID, "available", timeout); err != nil {
		return ServerWithExt{}, errors.Join(fmt.Errorf("boot volume did not become available: %w", err), o.discardBootVolume(ctx, volID))
	}

	createOpts.ImageRef = ""
	createOpts.BlockDevice = []servers.BlockDevice{{
		BootIndex:           0,
		DeleteOnTermination: true,
		DestinationType:     servers.DestinationVolume,
		SourceType:          servers.SourceVolume,
		UUID:                volID,
	}}
	srv, err := o.CreateServerFromVolume(ctx, createOpts, spec.RunnerName, opts...)
	if err != nil {
		// CreateServerFromVolume deleted the server (and so its volume, when
		// Nova had accepted it); a volume that was never consumed is still ours.
		return srv, errors.Join(err, o.discardBootVolume(ctx, volID))
	}
	return srv, nil
}

// discardBootVolume deletes a boot volume left by a failed create. A volume
// that is still being created cannot be deleted: it is logged and left to the
// garbage collector (which only reaps it once it is available or in error).
func (o *OpenstackClient) discardBootVolume(ctx context.Context, volID string) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	v, err := volumes.Get(cctx, o.volume, volID).Extract()
	if err == nil && (v.Status == "creating" || v.Status == "downloading") {
		offlineLog("garm-provider-openstack: boot volume %s is still %q and cannot be deleted; it is left in place (it will be reaped by GarbageCollect, once deployed, when it is available or in error)", volID, v.Status)
		return nil
	}
	// A failed read falls through: discardVolume reads again and reports it.
	return o.discardVolume(ctx, volID, false)
}
