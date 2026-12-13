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

//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package client

import (
	"context"
	"testing"

	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Without flock the offline create is refused before it touches the cloud.
func TestOfflineCreateIsRefusedWithoutFlock(t *testing.T) {
	f := &fakeCloud{}
	cli := setupOfflineCloud(t, f)
	spec, _, _ := offlineFixture(f)

	_, err := cli.CreateServerFromOfflineEditedVolume(context.Background(), servers.CreateOpts{Name: "garm-abc123", FlavorRef: "fl"}, spec)
	require.ErrorIs(t, err, ErrOfflineUnsupported)
	assert.Empty(t, f.log(), "nothing may be created")
}

func TestLockStubsRefuse(t *testing.T) {
	assert.ErrorIs(t, prepareLockDir("x"), ErrOfflineUnsupported)
	_, err := openLockFile("x")
	assert.ErrorIs(t, err, ErrOfflineUnsupported)
	assert.ErrorIs(t, tryFlock(nil), ErrOfflineUnsupported)
}
