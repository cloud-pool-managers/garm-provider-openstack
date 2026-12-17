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
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
)

// FuzzGCMetadata feeds the volume metadata the GC reads (anyone in the project
// can write it) to gcAgeFloor and gcCreated. Whatever it holds, the age floor
// stays within its bounds and the creation time is never earlier than the one
// Cinder reports.
func FuzzGCMetadata(f *testing.F) {
	f.Add("600", "2026-01-01T00:00:00Z", true)
	f.Add("-1", "garbage", true)
	f.Add("0", "", true)
	f.Add("9223372036854775807", "2999-01-01T00:00:00Z", true)
	f.Add("-9223372036854775808", "1970-01-01T00:00:00Z", true)
	f.Add("86401", "2026-01-01T00:00:00+01:00", false)
	f.Add("1e3", "2026-01-01", false)
	f.Fuzz(func(t *testing.T, timeout, created string, boot bool) {
		cinder := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		v := volumes.Volume{
			CreatedAt: cinder,
			Metadata: map[string]string{
				BootTimeoutKey:    timeout,
				BootCreatedKey:    created,
				OfflineCreatedKey: created,
			},
		}
		floor := gcAgeFloor(v, boot)
		if boot {
			if floor < gcMinAgeFloor || floor > 2*gcMaxStampedTimeout+gcAgeMargin {
				t.Fatalf("boot age floor %v out of [%v, %v] for timeout %q", floor, gcMinAgeFloor, 2*gcMaxStampedTimeout+gcAgeMargin, timeout)
			}
		} else if want := offlineAgeFloor(DefaultVolumeTimeout, DefaultAttachTimeout); floor != want {
			t.Fatalf("offline age floor %v, want the fixed %v", floor, want)
		}
		if got := gcCreated(v, boot); got.Before(cinder) {
			t.Fatalf("creation time %v is earlier than Cinder's %v for stamp %q", got, cinder, created)
		}
	})
}
