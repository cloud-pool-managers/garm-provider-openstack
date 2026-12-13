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
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/volumeattach"
	"github.com/gophercloud/gophercloud/v2/pagination"
)

// Default bounds of the offline edit. Every wait is bounded; the sum is the
// worst case added to a create.
const (
	DefaultVolumeTimeout = 10 * time.Minute
	DefaultAttachTimeout = 2 * time.Minute
	DefaultDeviceTimeout = 60 * time.Second
	cleanupTimeout       = 5 * time.Minute
)

// Editor rewrites the runner's identity inside a not yet booted disk. dev is
// the whole block device, size its length in bytes. It must leave the disk
// unchanged when it returns an error that it could not recover from; the
// caller discards the volume on any error.
type Editor interface {
	Edit(ctx context.Context, dev ReadWriterAt, size int64, runnerName string) error
}

// ReadWriterAt is a random access disk.
type ReadWriterAt interface {
	io.ReaderAt
	io.WriterAt
}

// Device is an opened block device of this host.
type Device interface {
	ReadWriterAt
	// Sync flushes the writes to the disk (fsync).
	Sync() error
	Close() error
}

// DeviceOpener finds the block device of an attached volume on this host.
type DeviceOpener interface {
	// Open waits (bounded by ctx) for the device of volumeID and opens it
	// read-write. It refuses a device whose size is not size bytes.
	Open(ctx context.Context, volumeID string, size int64) (Device, error)
}

// OfflineSpec describes one offline edited root volume.
type OfflineSpec struct {
	RunnerName string
	SnapshotID string
	// SizeGB is the size of the new volume; 0 lets Cinder use the snapshot's.
	SizeGB     int
	VolumeType string
	Metadata   map[string]string
	// ProviderServerID is the Nova server the volume is attached to while it
	// is edited: the server this provider runs on.
	ProviderServerID string
	Editor           Editor
	Devices          DeviceOpener

	// Zero values keep the Default* bounds.
	VolumeTimeout time.Duration
	AttachTimeout time.Duration
}

func (s *OfflineSpec) validate() error {
	switch {
	case s.RunnerName == "":
		return errors.New("offline edit: empty runner name")
	case !IsUUID(s.SnapshotID):
		return errors.New("offline edit: snapshot id is not a UUID")
	case s.ProviderServerID == "":
		return errors.New("offline edit: provider server id is unknown (set provider_server_id in the provider config or run on an instance with a metadata service)")
	case s.Editor == nil:
		return errors.New("offline edit: no editor")
	case s.Devices == nil:
		return errors.New("offline edit: no device opener")
	}
	return nil
}

func (s *OfflineSpec) bounds() (vol, attach time.Duration) {
	vol, attach = s.VolumeTimeout, s.AttachTimeout
	if vol <= 0 {
		vol = DefaultVolumeTimeout
	}
	if attach <= 0 {
		attach = DefaultAttachTimeout
	}
	return vol, attach
}

// CreateServerFromOfflineEditedVolume clones the snapshot into a new volume,
// attaches it to the provider's own server, lets the Editor rewrite it,
// detaches it and boots createOpts' server from it. The volume is deleted on
// every failure after it exists. createOpts.BlockDevice is replaced.
func (o *OpenstackClient) CreateServerFromOfflineEditedVolume(ctx context.Context, createOpts servers.CreateOpts, spec OfflineSpec, opts ...CreateOption) (ServerWithExt, error) {
	if err := spec.validate(); err != nil {
		return ServerWithExt{}, err
	}
	// A volume left behind by a killed process or a lost reply is found by its
	// metadata and removed first. A failure to do so is reported only if the
	// create itself fails: it must not stop a runner from being created.
	offlineInFlight.Store(spec.RunnerName, struct{}{})
	defer offlineInFlight.Delete(spec.RunnerName)
	reapErr := o.ReapOfflineVolumes(ctx, spec.ProviderServerID)

	volID, err := o.prepareOfflineVolume(ctx, spec)
	err = withReapError(err, reapErr)
	if err != nil {
		return ServerWithExt{}, err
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
		if cerr := o.discardVolume(ctx, volID, false); cerr != nil {
			err = errors.Join(err, cerr)
		}
		return srv, err
	}
	return srv, nil
}

// OfflineMetadataKey is the volume metadata key set on every volume created
// for an offline edit; its value is the runner name.
const OfflineMetadataKey = "garm-offline"

// offlineInFlight holds the runner names whose offline volume this process is
// working on now, so the reaper never touches them.
var offlineInFlight sync.Map

// ReapOfflineVolumes detaches and deletes the volumes that are attached to
// hostServerID, carry OfflineMetadataKey and are not being worked on by this
// process: what a SIGKILL or a lost Cinder reply leaves. It touches no other
// volume.
func (o *OpenstackClient) ReapOfflineVolumes(ctx context.Context, hostServerID string) error {
	if hostServerID == "" {
		return errors.New("reap offline volumes: empty host server id")
	}
	var stale []volumes.Volume
	err := volumes.List(o.volume, volumes.ListOpts{Status: "in-use"}).EachPage(ctx, func(ctx context.Context, page pagination.Page) (bool, error) {
		vols, err := volumes.ExtractVolumes(page)
		if err != nil {
			return false, err
		}
		for _, v := range vols {
			runner, tagged := v.Metadata[OfflineMetadataKey]
			if !tagged {
				continue
			}
			if _, busy := offlineInFlight.Load(runner); busy {
				continue
			}
			for _, a := range v.Attachments {
				if a.ServerID == hostServerID {
					stale = append(stale, v)
					break
				}
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("reap offline volumes: failed to list volumes: %w", err)
	}
	var errs []error
	for _, v := range stale {
		if derr := o.discardVolume(ctx, v.ID, true); derr != nil {
			errs = append(errs, derr)
		}
	}
	return errors.Join(errs...)
}

// withReapError returns nil when err is nil (a reap failure never blocks a
// create) and otherwise joins the reap failure to err.
func withReapError(err, reapErr error) error {
	if err == nil {
		return nil
	}
	return errors.Join(err, reapErr)
}

func (o *OpenstackClient) prepareOfflineVolume(ctx context.Context, spec OfflineSpec) (volID string, err error) {
	volTimeout, attachTimeout := spec.bounds()
	attached := false
	defer func() {
		if err != nil && volID != "" {
			if cerr := o.discardVolume(ctx, volID, attached); cerr != nil {
				err = errors.Join(err, cerr)
			}
			volID = ""
		}
	}()

	meta := map[string]string{}
	for k, v := range spec.Metadata {
		meta[k] = v
	}
	// Set last: a user property must not be able to hide the volume from the reaper.
	meta[OfflineMetadataKey] = spec.RunnerName
	vol, cerr := volumes.Create(ctx, o.volume, volumes.CreateOpts{
		Name:       spec.RunnerName,
		Size:       spec.SizeGB,
		SnapshotID: spec.SnapshotID,
		VolumeType: spec.VolumeType,
		Metadata:   meta,
	}, nil).Extract()
	if cerr != nil {
		return "", fmt.Errorf("failed to create volume from snapshot: %w", cerr)
	}
	volID = vol.ID

	if err = o.waitVolumeStatus(ctx, volID, "available", volTimeout); err != nil {
		return volID, fmt.Errorf("volume did not become available: %w", err)
	}
	vol, err = volumes.Get(ctx, o.volume, volID).Extract()
	if err != nil {
		return volID, fmt.Errorf("failed to read volume: %w", err)
	}
	if vol.Size <= 0 {
		return volID, fmt.Errorf("volume %s reports size %d GiB", volID, vol.Size)
	}
	size := int64(vol.Size) << 30

	attached = true // from the request on: a half-done attach must be undone too
	if err = volumeattach.Create(ctx, o.compute, spec.ProviderServerID, volumeattach.CreateOpts{VolumeID: volID}).Err; err != nil {
		return volID, fmt.Errorf("failed to attach volume to %s: %w", spec.ProviderServerID, err)
	}
	if err = o.waitVolumeStatus(ctx, volID, "in-use", attachTimeout); err != nil {
		return volID, fmt.Errorf("volume did not become in-use: %w", err)
	}

	if err = o.editDevice(ctx, spec, volID, size); err != nil {
		return volID, err
	}

	if err = o.detach(ctx, spec.ProviderServerID, volID, attachTimeout); err != nil {
		return volID, err
	}
	attached = false
	return volID, nil
}

func (o *OpenstackClient) editDevice(ctx context.Context, spec OfflineSpec, volID string, size int64) (err error) {
	dev, err := spec.Devices.Open(ctx, volID, size)
	if err != nil {
		return fmt.Errorf("failed to open the device of volume %s: %w", volID, err)
	}
	defer func() {
		if cerr := dev.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close the device: %w", cerr)
		}
	}()
	if err = spec.Editor.Edit(ctx, dev, size, spec.RunnerName); err != nil {
		return fmt.Errorf("offline edit of volume %s failed: %w", volID, err)
	}
	if err = dev.Sync(); err != nil {
		return fmt.Errorf("failed to fsync the device: %w", err)
	}
	return nil
}

func (o *OpenstackClient) detach(ctx context.Context, serverID, volID string, timeout time.Duration) error {
	err := volumeattach.Delete(ctx, o.compute, serverID, volID).ExtractErr()
	if err != nil && !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
		return fmt.Errorf("failed to detach volume %s: %w", volID, err)
	}
	if err := o.waitVolumeStatus(ctx, volID, "available", timeout); err != nil {
		return fmt.Errorf("volume %s did not become available after detach: %w", volID, err)
	}
	return nil
}

// discardVolume detaches (when it may be attached) and deletes a volume. It
// outlives a cancelled ctx, and treats "already gone" as success.
func (o *OpenstackClient) discardVolume(ctx context.Context, volID string, maybeAttached bool) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	var errs []error
	if maybeAttached {
		// The attachment target is not kept; read it from the volume.
		vol, err := volumes.Get(cctx, o.volume, volID).Extract()
		if err == nil {
			for _, a := range vol.Attachments {
				if derr := o.detach(cctx, a.ServerID, volID, DefaultAttachTimeout); derr != nil {
					errs = append(errs, derr)
				}
			}
		} else if !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
			errs = append(errs, fmt.Errorf("cleanup: failed to read volume %s: %w", volID, err))
		}
	}
	// A volume still being consumed by a server in creation cannot be
	// deleted; wait for a deletable state, then delete.
	if err := o.waitVolumeDeletable(cctx, volID); err != nil {
		errs = append(errs, err)
	}
	if err := volumes.Delete(cctx, o.volume, volID, nil).ExtractErr(); err != nil && !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
		errs = append(errs, fmt.Errorf("cleanup: failed to delete volume %s: %w", volID, err))
	}
	return errors.Join(errs...)
}

func (o *OpenstackClient) waitVolumeDeletable(ctx context.Context, volID string) error {
	return waitFor(ctx, func(ctx context.Context) (bool, error) {
		v, err := volumes.Get(ctx, o.volume, volID).Extract()
		if err != nil {
			if gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
				return true, nil
			}
			return false, fmt.Errorf("cleanup: failed to read volume %s: %w", volID, err)
		}
		switch {
		case v.Status == "available" || strings.HasPrefix(v.Status, "error"):
			return true, nil
		}
		return false, nil
	})
}

func (o *OpenstackClient) waitVolumeStatus(ctx context.Context, id, status string, timeout time.Duration) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return waitFor(waitCtx, func(ctx context.Context) (bool, error) {
		v, err := volumes.Get(ctx, o.volume, id).Extract()
		if err != nil {
			return false, fmt.Errorf("could not read volume %s: %w", id, err)
		}
		if v.Status == status {
			return true, nil
		}
		if strings.HasPrefix(v.Status, "error") {
			return false, fmt.Errorf("volume %s is in status %s", id, v.Status)
		}
		return false, nil
	})
}
