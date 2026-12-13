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

package provider

import (
	"encoding/json"
	"testing"

	"github.com/cloudbase/garm-provider-common/params"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOfflineHostnameExtraSpec(t *testing.T) {
	raw := json.RawMessage(`{"offline_hostname":true,"boot_from_volume":true,"boot_source_snapshot_id":"99999999-8888-7777-6666-555555555555"}`)
	es, err := extraSpecsFromBootstrapData(params.BootstrapInstance{ExtraSpecs: raw})
	require.NoError(t, err)
	require.NotNil(t, es.OfflineHostname)

	m := &machineSpec{}
	m.MergeExtraSpecs(es)
	assert.True(t, m.OfflineHostname)

	// absent: the default stays off
	es, err = extraSpecsFromBootstrapData(params.BootstrapInstance{ExtraSpecs: json.RawMessage(`{}`)})
	require.NoError(t, err)
	m = &machineSpec{}
	m.MergeExtraSpecs(es)
	assert.False(t, m.OfflineHostname)

	// the schema is strict: a mistyped value is refused
	_, err = extraSpecsFromBootstrapData(params.BootstrapInstance{ExtraSpecs: json.RawMessage(`{"offline_hostname":"yes"}`)})
	require.Error(t, err)
}

func TestOfflineHostnameValidation(t *testing.T) {
	m := &machineSpec{NetworkID: "net", OfflineHostname: true}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "offline_hostname requires boot_from_volume")

	m.BootFromVolume, m.BootDiskSize = true, 50
	err = m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "offline_hostname requires boot_source_snapshot_id")

	m.BootSourceSnapshotID = "99999999-8888-7777-6666-555555555555"
	err = m.Validate()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "offline_hostname", "the offline checks pass; the next error is about another field")
}
