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
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudbase/garm-provider-openstack/client"
	"github.com/cloudbase/garm-provider-openstack/internal/gccmd"
)

// The test binary doubles as the provider: with GARM_TEST_RUN_MAIN=1 it runs
// main(), so main's own dispatch can be asserted end to end.
func TestMain(m *testing.M) {
	if os.Getenv("GARM_TEST_RUN_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runMain(t *testing.T, command, stdin string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = []string{
		"GARM_TEST_RUN_MAIN=1",
		"GARM_COMMAND=" + command,
		"GARM_CONTROLLER_ID=ctl",
		"GARM_PROVIDER_CONFIG_FILE=/nonexistent/garm-provider.toml",
		"GARM_INTERFACE_VERSION=v0.1.1",
	}
	cmd.Stdin = strings.NewReader(stdin)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		require.True(t, ok, err)
		code = ee.ExitCode()
	}
	return out.String(), code
}

func TestMainDispatch(t *testing.T) {
	// GarbageCollect is answered by main itself, before the dispatcher.
	out, code := runMain(t, "GarbageCollect", "not json")
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "failed to run command")
	assert.Contains(t, out, "invalid stdin", "the message is gccmd's, not the dispatcher's")
	assert.NotContains(t, out, "execution environment", "GarbageCollect must not fall through to the dispatcher")

	// Any other command goes on to the dispatcher, which cannot start here.
	out, code = runMain(t, "CreateInstance", "{}")
	assert.NotZero(t, code, out)
	assert.NotContains(t, out, "failed to run command")
}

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
	assert.JSONEq(t, `{"reaped":[],"skipped":0,"failed":[]}`, out.String())
	assert.Equal(t, 1, setups)

	out.Reset()
	handled, code = runGC(context.Background(), env("GarbageCollect"), strings.NewReader(`not json`), &out, &errOut, setup)
	assert.True(t, handled)
	assert.Equal(t, 1, code)
	assert.Empty(t, out.String())
	assert.Contains(t, errOut.String(), "failed to run command")
	assert.Equal(t, 1, setups, "a bad request reaps nothing and never reaches OpenStack")
}
