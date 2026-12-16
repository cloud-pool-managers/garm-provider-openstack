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

package gccmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudbase/garm-provider-openstack/client"
)

type fakeCollector struct {
	calls int
	opts  client.GCOptions
	res   client.GCResult
	err   error
}

func (f *fakeCollector) GarbageCollect(_ context.Context, o client.GCOptions) (client.GCResult, error) {
	f.calls++
	f.opts = o
	return f.res, f.err
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

var goodEnv = map[string]string{"GARM_PROVIDER_CONFIG_FILE": "/etc/c.toml", "GARM_CONTROLLER_ID": "ctl"}

func setupWith(c Collector, host string, err error, setups *int) Setup {
	return func(context.Context, string, string) (Collector, string, error) {
		*setups++
		return c, host, err
	}
}

func TestParseRequest(t *testing.T) {
	ok := map[string]int{
		`{"known_instances":["a","b"]}`:       2,
		`{"known_instances":[]}`:              0,
		"  {\"known_instances\":[\"a\"]}\n\n": 1,
	}
	for in, n := range ok {
		req, err := ParseRequest(strings.NewReader(in))
		require.NoError(t, err, in)
		assert.Len(t, req.KnownInstances, n, in)
	}
	bad := map[string]string{
		"empty":            ``,
		"blank":            " \n",
		"not json":         `garbage`,
		"missing list":     `{}`,
		"null list":        `{"known_instances":null}`,
		"wrong type":       `{"known_instances":"a"}`,
		"unknown field":    `{"known_instances":[],"extra":1}`,
		"trailing object":  `{"known_instances":[]}{"known_instances":[]}`,
		"trailing garbage": `{"known_instances":[]} x`,
		"empty name":       `{"known_instances":[""]}`,
		"long name":        `{"known_instances":["` + strings.Repeat("a", MaxName+1) + `"]}`,
		"array":            `[]`,
	}
	for name, in := range bad {
		_, err := ParseRequest(strings.NewReader(in))
		assert.Error(t, err, name)
	}
	_, err := ParseRequest(nil)
	assert.Error(t, err)
	_, err = ParseRequest(errReader{})
	assert.ErrorContains(t, err, "failed to read stdin")
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestParseRequestBounds(t *testing.T) {
	// Exactly at the limit is read (and refused as invalid JSON padding is fine).
	pad := strings.Repeat(" ", MaxStdin-len(`{"known_instances":[]}`))
	_, err := ParseRequest(strings.NewReader(`{"known_instances":[]}` + pad))
	require.NoError(t, err)
	_, err = ParseRequest(strings.NewReader(`{"known_instances":[]}` + pad + " "))
	assert.ErrorContains(t, err, "larger than")

	names := strings.Repeat(`"a",`, MaxKnown) + `"a"`
	_, err = ParseRequest(strings.NewReader(`{"known_instances":[` + names + `]}`))
	assert.ErrorContains(t, err, "more than")
	names = strings.Repeat(`"a",`, MaxKnown-1) + `"a"`
	_, err = ParseRequest(strings.NewReader(`{"known_instances":[` + names + `]}`))
	assert.NoError(t, err)
}

func TestRunReportsTheResult(t *testing.T) {
	col := &fakeCollector{res: client.GCResult{Reaped: []client.GCReaped{{Kind: "volume", ID: "v", Name: "n", Reason: "r"}}, Skipped: 2}}
	var out bytes.Buffer
	setups := 0
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":["a","b"]}`), &out, setupWith(col, "host", nil, &setups))
	require.NoError(t, err)
	assert.JSONEq(t, `{"reaped":[{"kind":"volume","id":"v","name":"n","reason":"r"}],"skipped":2}`, out.String())
	assert.Equal(t, "host", col.opts.HostServerID)
	assert.Equal(t, map[string]struct{}{"a": {}, "b": {}}, col.opts.Known)
	assert.False(t, col.opts.DryRun)
}

func TestRunEmptyResultIsAnEmptyArray(t *testing.T) {
	var out bytes.Buffer
	setups := 0
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[]}`), &out, setupWith(&fakeCollector{}, "h", nil, &setups))
	require.NoError(t, err)
	assert.JSONEq(t, `{"reaped":[],"skipped":0}`, out.String())
}

func TestRunDryRunSwitch(t *testing.T) {
	for v, want := range map[string]bool{"1": true, " 1 ": true, "": false, "0": false, "true": false} {
		col := &fakeCollector{}
		setups := 0
		e := map[string]string{DryRunEnv: v}
		for k, x := range goodEnv {
			e[k] = x
		}
		require.NoError(t, Run(context.Background(), env(e), strings.NewReader(`{"known_instances":[]}`), &bytes.Buffer{}, setupWith(col, "h", nil, &setups)))
		assert.Equal(t, want, col.opts.DryRun, "%q", v)
	}
}

// A bad request or environment reaps nothing: OpenStack is never reached.
func TestRunRefusesBeforeTouchingOpenStack(t *testing.T) {
	cases := map[string]struct {
		env   map[string]string
		stdin string
	}{
		"no config file":  {map[string]string{"GARM_CONTROLLER_ID": "c"}, `{"known_instances":[]}`},
		"no controller":   {map[string]string{"GARM_PROVIDER_CONFIG_FILE": "f"}, `{"known_instances":[]}`},
		"empty stdin":     {goodEnv, ``},
		"missing list":    {goodEnv, `{}`},
		"invalid json":    {goodEnv, `{`},
		"unknown field":   {goodEnv, `{"known_instances":[],"x":1}`},
		"oversized stdin": {goodEnv, strings.Repeat(" ", MaxStdin+1)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			col := &fakeCollector{}
			setups := 0
			var out bytes.Buffer
			err := Run(context.Background(), env(tc.env), strings.NewReader(tc.stdin), &out, setupWith(col, "h", nil, &setups))
			require.Error(t, err)
			assert.Zero(t, setups)
			assert.Zero(t, col.calls)
			assert.Empty(t, out.String())
		})
	}
}

func TestRunSetupFailureReapsNothing(t *testing.T) {
	setups := 0
	var out bytes.Buffer
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[]}`), &out, setupWith(nil, "", errors.New("no host"), &setups))
	require.ErrorContains(t, err, "no host")
	assert.Empty(t, out.String())
}

func TestRunFailureWithoutResultWritesNothing(t *testing.T) {
	col := &fakeCollector{err: errors.New("list failed")}
	setups := 0
	var out bytes.Buffer
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[]}`), &out, setupWith(col, "h", nil, &setups))
	require.ErrorContains(t, err, "list failed")
	assert.Empty(t, out.String())
}

// Some deletes failed but others went through: the result is written AND the
// exit is non-zero.
func TestRunPartialFailureWritesTheResultAndFails(t *testing.T) {
	col := &fakeCollector{res: client.GCResult{Reaped: []client.GCReaped{{Kind: "volume", ID: "v"}}}, err: errors.New("one delete failed")}
	setups := 0
	var out bytes.Buffer
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[]}`), &out, setupWith(col, "h", nil, &setups))
	require.ErrorContains(t, err, "one delete failed")
	assert.Contains(t, out.String(), `"id":"v"`)

	col = &fakeCollector{res: client.GCResult{Skipped: 1}, err: errors.New("lock failed")}
	out.Reset()
	err = Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[]}`), &out, setupWith(col, "h", nil, &setups))
	require.Error(t, err)
	assert.Contains(t, out.String(), `"skipped":1`)
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed pipe") }

func TestRunStdoutFailure(t *testing.T) {
	setups := 0
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[]}`), failWriter{}, setupWith(&fakeCollector{}, "h", nil, &setups))
	assert.ErrorContains(t, err, "failed to write the result")
}

func FuzzParseRequest(f *testing.F) {
	for _, s := range []string{
		`{"known_instances":["a"]}`, `{"known_instances":[]}`, `{}`, ``, `null`, `[]`,
		`{"known_instances":null}`, `{"known_instances":[""]}`, `{"known_instances":["a"]} x`,
		`{"known_instances":["\u0000"],"x":1}`, `{"known_instances":[1]}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		req, err := ParseRequest(bytes.NewReader(data))
		if err != nil {
			return
		}
		if req.KnownInstances == nil || len(req.KnownInstances) > MaxKnown || len(data) > MaxStdin {
			t.Fatalf("accepted an unbounded or missing list: %d names, %d bytes", len(req.KnownInstances), len(data))
		}
		for _, n := range req.KnownInstances {
			if n == "" || len(n) > MaxName {
				t.Fatalf("accepted name %q", n)
			}
		}
	})
}
