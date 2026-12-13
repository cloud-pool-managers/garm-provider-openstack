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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/cloudbase/garm-provider-common/params"
	"github.com/gophercloud/gophercloud/v2/testhelper"
	thclient "github.com/gophercloud/gophercloud/v2/testhelper/client"
	"github.com/stretchr/testify/assert"

	"github.com/cloudbase/garm-provider-openstack/client"
	"github.com/cloudbase/garm-provider-openstack/config"
)

// TestCreateInstanceFromSnapshotRequestBody drives CreateInstance end to end
// against a fake Nova and checks the serialized request body: the root block
// device is sourced from the snapshot, imageRef is empty and volume_size is
// omitted (Nova then uses the snapshot's size).
func TestCreateInstanceFromSnapshotRequestBody(t *testing.T) {
	fakeServer := testhelper.SetupHTTP()
	defer fakeServer.Teardown()

	p := &openstackProvider{
		cfg: &config.Config{
			Cloud:            "mycloud",
			Credentials:      config.Credentials{Clouds: "../testdata/clouds.yaml"},
			DefaultNetworkID: "test-network",
			ImageVisibility:  "public",
		},
		cli:          client.NewTestOpenStackClient(thclient.ServiceClient(fakeServer), "my-controller-id"),
		controllerID: "my-controller-id",
	}
	data := snapshotTestData(`{
		"network_id": "542b68dd-4b3d-459d-8531-34d5e779d4d6",
		"storage_backend": "ceph",
		"boot_from_volume": true,
		"boot_source_snapshot_id": "` + testSnapshotID + `"
	}`)
	old := DefaultToolFetch
	DefaultToolFetch = func(params.OSType, params.OSArch, []params.RunnerApplicationDownload) (params.RunnerApplicationDownload, error) {
		return data.Tools[0], nil
	}
	defer func() { DefaultToolFetch = old }()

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

	var body []byte
	const srvJSON = `{"server":{"id":"d9072956-1560-487c-97f2-18bdf65ec749","name":"test-instance","tags":["garm-controller-id=my-controller-id"],"status":"ACTIVE"}}`
	fakeServer.Mux.HandleFunc("/servers", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "POST")
		body, _ = io.ReadAll(r.Body)
		w.Header().Add("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, srvJSON)
	})
	fakeServer.Mux.HandleFunc("/servers/d9072956-1560-487c-97f2-18bdf65ec749", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		fmt.Fprint(w, srvJSON)
	})

	_, err := p.CreateInstance(context.Background(), data)
	assert.NoError(t, err)

	var req struct {
		Server map[string]json.RawMessage `json:"server"`
	}
	if !assert.NoError(t, json.Unmarshal(body, &req), string(body)) {
		return
	}
	assert.JSONEq(t, `""`, string(req.Server["imageRef"]))
	var bdms []map[string]any
	if assert.NoError(t, json.Unmarshal(req.Server["block_device_mapping_v2"], &bdms)) && assert.Len(t, bdms, 1) {
		assert.Equal(t, "snapshot", bdms[0]["source_type"])
		assert.Equal(t, testSnapshotID, bdms[0]["uuid"])
		assert.Equal(t, "volume", bdms[0]["destination_type"])
		assert.Equal(t, "ceph", bdms[0]["volume_type"])
		assert.Equal(t, true, bdms[0]["delete_on_termination"])
		assert.NotContains(t, bdms[0], "volume_size")
	}
}
