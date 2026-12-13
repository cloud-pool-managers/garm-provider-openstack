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

//go:build testing

package provider

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"

	"github.com/cloudbase/garm-provider-common/params"
	"github.com/gophercloud/gophercloud/v2/testhelper"
	thclient "github.com/gophercloud/gophercloud/v2/testhelper/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudbase/garm-provider-openstack/client"
	"github.com/cloudbase/garm-provider-openstack/config"
)

type noopEditor struct{}

func (noopEditor) Edit(context.Context, client.ReadWriterAt, int64, string) error { return nil }

// offlineProvider builds a provider over a fake Nova where only the lookups
// CreateInstance performs before the offline branch are answered. It returns
// the number of requests that reached /volumes and /servers.
func offlineProvider(t *testing.T, cfg config.Config) (*openstackProvider, params.BootstrapInstance, *int) {
	t.Helper()
	fakeServer := testhelper.SetupHTTP()
	t.Cleanup(fakeServer.Teardown)

	// The create takes per-volume locks in a private directory first.
	oldLockDir := client.OfflineLockDir
	client.OfflineLockDir = t.TempDir()
	t.Cleanup(func() { client.OfflineLockDir = oldLockDir })
	require.NoError(t, os.Chmod(client.OfflineLockDir, 0o700))

	cfg.Cloud = "mycloud"
	cfg.Credentials = config.Credentials{Clouds: "../testdata/clouds.yaml"}
	cfg.DefaultNetworkID = "test-network"
	cfg.ImageVisibility = "public"
	p := &openstackProvider{
		cfg:          &cfg,
		cli:          client.NewTestOpenStackClient(thclient.ServiceClient(fakeServer), "my-controller-id"),
		controllerID: "my-controller-id",
	}
	data := snapshotTestData(`{
		"network_id": "542b68dd-4b3d-459d-8531-34d5e779d4d6",
		"boot_from_volume": true,
		"boot_source_snapshot_id": "` + testSnapshotID + `",
		"offline_hostname": true
	}`)
	old := DefaultToolFetch
	DefaultToolFetch = func(params.OSType, params.OSArch, []params.RunnerApplicationDownload) (params.RunnerApplicationDownload, error) {
		return data.Tools[0], nil
	}
	t.Cleanup(func() { DefaultToolFetch = old })

	writes := 0
	fakeServer.Mux.HandleFunc("/flavors/detail", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		fmt.Fprint(w, `{"flavors":[{"id":"flavor-uuid","name":"m1.small","ram":1024,"vcpus":1,"disk":10}]}`)
	})
	fakeServer.Mux.HandleFunc("/networks/542b68dd-4b3d-459d-8531-34d5e779d4d6", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		fmt.Fprint(w, `{"network":{"id":"542b68dd-4b3d-459d-8531-34d5e779d4d6","name":"test-network"}}`)
	})
	fakeServer.Mux.HandleFunc("/images", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		fmt.Fprint(w, `{"images":[{"name":"win-2022","id":"aee1d242-730f-431f-88c1-87630c0f07ba","status":"ACTIVE","owner":"123456","visibility":"public"}]}`)
	})
	count := func(w http.ResponseWriter, r *http.Request) {
		writes++
		w.WriteHeader(http.StatusInternalServerError)
	}
	fakeServer.Mux.HandleFunc("/volumes", count)
	fakeServer.Mux.HandleFunc("/servers", count)
	return p, data, &writes
}

func withEditor(t *testing.T, e client.Editor) {
	t.Helper()
	old := OfflineEditor
	OfflineEditor = e
	t.Cleanup(func() { OfflineEditor = old })
}

func TestCreateInstanceOfflineRefusedWithoutEditor(t *testing.T) {
	p, data, writes := offlineProvider(t, config.Config{})
	withEditor(t, unimplementedEditor{})

	_, err := p.CreateInstance(context.Background(), data)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "this build has no disk editor")
	assert.Zero(t, *writes, "nothing may be created before the refusal")
}

func TestCreateInstanceOfflineNeedsOwnServerID(t *testing.T) {
	p, data, writes := offlineProvider(t, config.Config{ProviderServerID: "not-a-uuid"})
	withEditor(t, noopEditor{})

	_, err := p.CreateInstance(context.Background(), data)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "offline_hostname:")
	assert.Contains(t, err.Error(), "provider_server_id")
	assert.Zero(t, *writes, "no volume may exist when the provider cannot name its own server")
}

func TestCreateInstanceOfflineWrapsOrchestrationError(t *testing.T) {
	p, data, writes := offlineProvider(t, config.Config{ProviderServerID: "11111111-2222-3333-4444-555555555555"})
	withEditor(t, noopEditor{})

	_, err := p.CreateInstance(context.Background(), data)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create server with offline rename")
	assert.NotContains(t, err.Error(), "no disk editor")
	assert.Positive(t, *writes, "the orchestration was reached")
}
