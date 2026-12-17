// Copyright 2025 Cloudbase Solutions SRL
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

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/cloudbase/garm-provider-openstack/client"
	"github.com/cloudbase/garm-provider-openstack/internal/gccmd"
)

type fakeCollector struct{ calls int }

func (f *fakeCollector) GarbageCollect(context.Context, client.GCOptions) (client.GCResult, error) {
	f.calls++
	return client.GCResult{}, nil
}

func TestRunGCOnlyAnswersGarbageCollect(t *testing.T) {
	setups := 0
	setup := func(context.Context, string, string) (gccmd.Collector, string, error) {
		setups++
		return &fakeCollector{}, "host", nil
	}
	env := func(cmd string) func(string) string {
		m := map[string]string{"GARM_COMMAND": cmd, "GARM_PROVIDER_CONFIG_FILE": "/c", "GARM_CONTROLLER_ID": "x"}
		return func(k string) string { return m[k] }
	}

	for _, cmd := range []string{"", "CreateInstance", "ListInstances", "garbagecollect"} {
		var out, errOut bytes.Buffer
		handled, code := runGC(context.Background(), env(cmd), strings.NewReader("{}"), &out, &errOut, setup)
		assert.False(t, handled, cmd)
		assert.Zero(t, code, cmd)
		assert.Empty(t, out.String(), cmd)
	}
	assert.Zero(t, setups, "another command must not reach OpenStack")

	var out, errOut bytes.Buffer
	handled, code := runGC(context.Background(), env("GarbageCollect"), strings.NewReader(`{"known_instances":["a"],"snapshot_time":"2026-01-01T00:00:00Z"}`), &out, &errOut, setup)
	assert.True(t, handled)
	assert.Zero(t, code)
	assert.JSONEq(t, `{"reaped":[],"skipped":0}`, out.String())
	assert.Equal(t, 1, setups)

	out.Reset()
	handled, code = runGC(context.Background(), env("GarbageCollect"), strings.NewReader(`not json`), &out, &errOut, setup)
	assert.True(t, handled)
	assert.Equal(t, 1, code)
	assert.Empty(t, out.String())
	assert.Contains(t, errOut.String(), "failed to run command")
	assert.Equal(t, 1, setups, "a bad request reaps nothing and never reaches OpenStack")
}
