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
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
)

const (
	// MaxGCReapPerCall bounds the volumes one GarbageCollect call deletes.
	MaxGCReapPerCall = 10

	// gcMinAgeFloor is the youngest age at which a boot volume is ever reaped.
	gcMinAgeFloor = 30 * time.Minute
	// gcAgeMargin is added to twice the stamped create timeout.
	gcAgeMargin = 15 * time.Minute
	// gcMaxStampedTimeout caps the create timeout read from the volume: anyone
	// in the project can write metadata, so the stamp must not push the floor
	// out forever (nor, read as negative, pull it in).
	gcMaxStampedTimeout = 24 * time.Hour
)

// GCOptions configures one GarbageCollect pass.
type GCOptions struct {
	// HostServerID is the Nova server id of this GARM host; only volumes
	// stamped with it are considered.
	HostServerID string
	// ControllerID is the GARM controller id; a volume stamped with another one
	// is never reaped.
	ControllerID string
	// Known holds the runner names GARM still knows; a volume of one of them
	// is never reaped.
	Known map[string]struct{}
	// SnapshotTime is when GARM read the runner list. A volume created at or
	// after it belongs to a runner GARM could not know yet and is never
	// reaped. It is required.
	SnapshotTime time.Time
	// DryRun lists what would be reaped and deletes nothing.
	DryRun bool
	// Now overrides the clock (tests).
	Now func() time.Time
}

// GCReaped describes one reaped (or, in a dry run, reapable) resource.
type GCReaped struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// GCResult is the answer of a GarbageCollect pass.
type GCResult struct {
	Reaped []GCReaped `json:"reaped"`
	// Skipped counts the volumes stamped for this host, of a runner GARM does
	// not know, that were left alone (state, age, lock or the per-call bound).
	Skipped int `json:"skipped"`
	// Failed lists the volumes whose lock, read or delete failed. The pass ran,
	// so this is not an error of the command.
	Failed []GCFailed `json:"failed"`
	// DeleteAttempts counts the deletes tried and DeleteFailures those that
	// failed; they are not part of the JSON answer.
	DeleteAttempts int `json:"-"`
	DeleteFailures int `json:"-"`
}

// GCFailed describes a volume the pass could not reap.
type GCFailed struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Error string `json:"error"`
}

// ControllerIDKey is the volume metadata key under which the provider stamps
// the GARM controller id (the provider package's controllerIDTagName).
const ControllerIDKey = "garm-controller-id"

// gcTag returns the runner name and the host stamp of a volume tagged by this
// provider, and which tag it is. A volume with neither tag is not ours.
func gcTag(v volumes.Volume) (name, host string, boot, tagged bool) {
	if n, ok := v.Metadata[BootMetadataKey]; ok {
		return n, v.Metadata[BootHostKey], true, true
	}
	if n, ok := v.Metadata[OfflineMetadataKey]; ok {
		return n, v.Metadata[OfflineHostKey], false, true
	}
	return "", "", false, false
}

// gcAgeFloor is the youngest age at which v may be reaped.
func gcAgeFloor(v volumes.Volume, boot bool) time.Duration {
	if !boot {
		return offlineAgeFloor(DefaultVolumeTimeout, DefaultAttachTimeout)
	}
	floor := gcMinAgeFloor
	if secs, err := strconv.ParseInt(v.Metadata[BootTimeoutKey], 10, 64); err == nil && secs > 0 {
		t := time.Duration(secs) * time.Second
		if secs > int64(gcMaxStampedTimeout/time.Second) {
			t = gcMaxStampedTimeout
		}
		if f := 2*t + gcAgeMargin; f > floor {
			floor = f
		}
	}
	return floor
}

// gcCreated is the creation time of v: the stamp when it parses, otherwise
// the one Cinder reports.
func gcCreated(v volumes.Volume, boot bool) time.Time {
	key := OfflineCreatedKey
	if boot {
		key = BootCreatedKey
	}
	created := v.CreatedAt
	// Anyone can write the stamp, so the later of the two is trusted: a stamp
	// cannot make a volume look older than Cinder says it is.
	t, err := time.Parse(time.RFC3339, v.Metadata[key])
	if err == nil {
		if t.After(created) {
			created = t
		}
	}
	return created
}

// gcCandidate decides the tag, host and name rules. It reports whether v is a
// volume of this host for a runner GARM does not know; everything else is
// not ours (or is live) and is not even counted as skipped.
func gcCandidate(v volumes.Volume, opts GCOptions) (boot, ok bool) {
	name, host, boot, tagged := gcTag(v)
	if !tagged || host == "" || host != opts.HostServerID {
		return false, false
	}
	// A volume stamped for another controller is that controller's. One with no
	// stamp (made before the provider stamped it) keeps the rules above.
	if id, stamped := v.Metadata[ControllerIDKey]; stamped && id != opts.ControllerID {
		return false, false
	}
	if _, known := opts.Known[name]; known {
		return false, false
	}
	return boot, true
}

// gcDeletable reports whether the state and the age allow reaping v.
func gcDeletable(v volumes.Volume, boot bool, now, snapshot time.Time) bool {
	if v.Status != "available" && !strings.HasPrefix(v.Status, "error") {
		return false
	}
	if len(v.Attachments) > 0 {
		return false
	}
	created := gcCreated(v, boot)
	// A volume created at or after GARM's snapshot belongs to a runner GARM
	// could not list yet.
	if created.IsZero() || !created.Before(snapshot) {
		return false
	}
	return now.Sub(created) >= gcAgeFloor(v, boot)
}

// GarbageCollect deletes the boot and offline volumes this host leaked. A
// volume is reaped only when it carries a garm-boot (or garm-offline) tag AND
// a host stamp equal to opts.HostServerID, its runner is not in opts.Known, it
// is available or in error with nothing attached, it is older than its age
// floor, and its lock can be taken. Untagged volumes are never touched. At
// most MaxGCReapPerCall volumes are handled per call.
func (o *OpenstackClient) GarbageCollect(ctx context.Context, opts GCOptions) (GCResult, error) {
	res := GCResult{Reaped: []GCReaped{}, Failed: []GCFailed{}}
	if opts.HostServerID == "" {
		return res, errors.New("garbage collect: empty host server id")
	}
	if opts.SnapshotTime.IsZero() {
		return res, errors.New("garbage collect: no snapshot time")
	}
	if err := prepareLockDir(OfflineLockDir); err != nil {
		return res, fmt.Errorf("garbage collect: %w", err)
	}
	pages, err := volumes.List(o.volume, volumes.ListOpts{}).AllPages(ctx)
	var vols []volumes.Volume
	if err == nil {
		vols, err = volumes.ExtractVolumes(pages)
	}
	if err != nil {
		return res, fmt.Errorf("garbage collect: failed to list volumes: %w", err)
	}
	now := time.Now()
	if opts.Now != nil {
		now = opts.Now()
	}
	attempted := 0
	for _, v := range vols {
		boot, ok := gcCandidate(v, opts)
		if !ok {
			continue
		}
		// A delete already in flight finishes (discardVolume outlives ctx), but
		// no new one starts once ctx is done.
		if cerr := ctx.Err(); cerr != nil {
			return res, fmt.Errorf("garbage collect: stopped: %w", cerr)
		}
		// Attempts, not successes, are bounded: a failing delete costs as much.
		if attempted >= MaxGCReapPerCall || !gcDeletable(v, boot, now, opts.SnapshotTime) {
			res.Skipped++
			continue
		}
		name, _, _, _ := gcTag(v)
		lk, lerr := lockVolume(OfflineLockDir, v.ID)
		if errors.Is(lerr, ErrVolumeLocked) {
			res.Skipped++ // a create is working on it
			continue
		}
		if lerr != nil {
			res.Failed = append(res.Failed, GCFailed{ID: v.ID, Name: name, Error: lerr.Error()})
			continue
		}
		// The list is stale by now: read the volume again under the lock and
		// decide again, so one that became in use is left alone.
		fresh, gerr := volumes.Get(ctx, o.volume, v.ID).Extract()
		if gerr != nil {
			lk.Release()
			if gophercloud.ResponseCodeIs(gerr, http.StatusNotFound) {
				continue // already gone
			}
			res.Failed = append(res.Failed, GCFailed{ID: v.ID, Name: name, Error: fmt.Sprintf("failed to read volume: %v", gerr)})
			continue
		}
		boot, ok = gcCandidate(*fresh, opts)
		if !ok || !gcDeletable(*fresh, boot, now, opts.SnapshotTime) {
			lk.Release()
			res.Skipped++
			continue
		}
		attempted++
		reason := fmt.Sprintf("orphan volume of unknown runner %q, %s, older than %s", name, fresh.Status, gcAgeFloor(*fresh, boot))
		if opts.DryRun {
			reason = "dry-run: " + reason
		} else {
			res.DeleteAttempts++
			if derr := o.discardVolume(ctx, v.ID, false); derr != nil {
				lk.Release()
				res.DeleteFailures++
				res.Failed = append(res.Failed, GCFailed{ID: v.ID, Name: name, Error: derr.Error()})
				continue
			}
		}
		lk.Release()
		res.Reaped = append(res.Reaped, GCReaped{Kind: "volume", ID: v.ID, Name: name, Reason: reason})
	}
	return res, nil
}
