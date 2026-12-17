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
	"log"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudbase/garm-provider-openstack/client"
	"github.com/cloudbase/garm-provider-openstack/config"
)

func TestRunSetupWithoutCollectorFails(t *testing.T) {
	setups := 0
	var out bytes.Buffer
	var err error
	require.NotPanics(t, func() {
		err = Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`), &out, setupWith(nil, "h", nil, &setups))
	})
	require.ErrorContains(t, err, "no collector")
	assert.Empty(t, out.String())
}

func TestOpenStackSetupStepsFail(t *testing.T) {
	ctx := context.Background()
	okCfg := func(string) (*config.Config, error) { return &config.Config{}, nil }
	okCli := func(context.Context, *config.Config, string) (*client.OpenstackClient, error) {
		return &client.OpenstackClient{}, nil
	}
	okHost := func(context.Context, string, string) (string, error) { return "host-1", nil }

	var err error
	require.NotPanics(t, func() {
		_, _, err = openStackSetup(ctx, "f", "c",
			func(string) (*config.Config, error) { return nil, errors.New("cfg boom") }, okCli, okHost)
	}, "a failed config load must be refused, not dereferenced")
	require.ErrorContains(t, err, "error loading config")
	require.ErrorContains(t, err, "cfg boom")

	_, _, err = openStackSetup(ctx, "f", "c", okCfg,
		func(context.Context, *config.Config, string) (*client.OpenstackClient, error) {
			return nil, errors.New("cli boom")
		}, okHost)
	require.ErrorContains(t, err, "failed to get client")
	require.ErrorContains(t, err, "cli boom")

	_, _, err = openStackSetup(ctx, "f", "c", okCfg, okCli,
		func(context.Context, string, string) (string, error) { return "", errors.New("host boom") })
	require.ErrorContains(t, err, "cannot name the GARM host")
	require.ErrorContains(t, err, "host boom")

	col, host, err := openStackSetup(ctx, "f", "c", okCfg, okCli, okHost)
	require.NoError(t, err)
	assert.NotNil(t, col)
	assert.Equal(t, "host-1", host)
}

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

const snapField = `"snapshot_time":"2026-01-01T00:00:00Z"`

// The tests run at 2026-01-01T00:00:00Z.
func init() {
	Now = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
}

var goodEnv = map[string]string{"GARM_PROVIDER_CONFIG_FILE": "/etc/c.toml", "GARM_CONTROLLER_ID": "ctl"}

func setupWith(c Collector, host string, err error, setups *int) Setup {
	return func(context.Context, string, string) (Collector, string, error) {
		*setups++
		return c, host, err
	}
}

func TestParseRequest(t *testing.T) {
	ok := map[string]int{
		`{"known_instances":["a","b"],"snapshot_time":"2026-01-01T00:00:00Z"}`:           2,
		`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`:                  0,
		"  {\"known_instances\":[\"a\"],\"snapshot_time\":\"2026-01-01T00:00:00Z\"}\n\n": 1,
		// GARM's contract lets the request grow: unknown fields are ignored.
		`{"known_instances":["a"],"extra":{"x":[1]},"snapshot_time":"2026-01-01T00:00:00Z"}`: 1,
		`{"known_instances":[],"extra":1,"snapshot_time":"2026-01-01T00:00:00Z"}`:            0,
	}
	for in, n := range ok {
		req, err := ParseRequest(strings.NewReader(in))
		require.NoError(t, err, in)
		assert.Len(t, req.KnownInstances, n, in)
	}
	bad := map[string][2]string{
		"empty":            {``, "stdin is empty"},
		"blank":            {" \n", "stdin is empty"},
		"not json":         {`garbage`, "invalid stdin"},
		"missing list":     {`{` + snapField + `}`, "missing or null"},
		"null list":        {`{"known_instances":null,` + snapField + `}`, "missing or null"},
		"wrong type":       {`{"known_instances":"a",` + snapField + `}`, "cannot unmarshal"},
		"duplicate list":   {`{"known_instances":["a"],"known_instances":[],` + snapField + `}`, `duplicate key "known_instances"`},
		"duplicate (case)": {`{"known_instances":["a"],"Known_Instances":[],` + snapField + `}`, "duplicate key"},
		"duplicate snap":   {`{"known_instances":[],` + snapField + `,` + snapField + `}`, `duplicate key "snapshot_time"`},
		"duplicate extra":  {`{"known_instances":[],"x":1,"x":2,` + snapField + `}`, `duplicate key "x"`},
		// encoding/json folds U+017F to "s" and U+212A to "k": a second spelling
		// of a real key must be refused, not matched by a lower-casing here.
		"fold long s":      {"{\"known_inſtanceſ\":[\"a\"],\"known_instances\":[]," + snapField + `}`, "non-ASCII key"},
		"fold long s snap": {"{\"known_instances\":[],\"ſnapshot_time\":\"2026-01-01T00:00:00Z\"," + snapField + `}`, "non-ASCII key"},
		"fold kelvin":      {"{\"known_instances\":[],\"K\":1," + snapField + `}`, "non-ASCII key"},
		"non-ASCII alone":  {"{\"known_instances\":[],\"é\":1," + snapField + `}`, "non-ASCII key"},
		"trailing object":  {`{"known_instances":[],` + snapField + `}{"known_instances":[],` + snapField + `}`, "trailing data"},
		"trailing garbage": {`{"known_instances":[],` + snapField + `} x`, "trailing data"},
		"empty name":       {`{"known_instances":[""],` + snapField + `}`, "empty or too long"},
		"long name":        {`{"known_instances":["` + strings.Repeat("a", MaxName+1) + `"],` + snapField + `}`, "empty or too long"},
		"array":            {`[]`, "invalid stdin"},
		"no snapshot":      {`{"known_instances":[]}`, "snapshot_time is missing"},
		"empty snapshot":   {`{"known_instances":[],"snapshot_time":""}`, "snapshot_time is missing"},
		"null snapshot":    {`{"known_instances":[],"snapshot_time":null}`, "snapshot_time is missing"},
		"numeric snapshot": {`{"known_instances":[],"snapshot_time":1767225600}`, "cannot unmarshal"},
		"bad snapshot":     {`{"known_instances":[],"snapshot_time":"yesterday"}`, "not RFC 3339"},
		"date only":        {`{"known_instances":[],"snapshot_time":"2026-01-01"}`, "not RFC 3339"},
		"future snapshot":  {`{"known_instances":[],"snapshot_time":"2026-01-01T00:10:01Z"}`, "in the future"},
	}
	for name, tc := range bad {
		_, err := ParseRequest(strings.NewReader(tc[0]))
		assert.ErrorContains(t, err, tc[1], name)
	}
	// Only an object is scanned for duplicate keys; anything else, and any
	// malformed document, is the decoder's to refuse, with its own message.
	for _, in := range []string{`["a","b","a","b"]`, `{"a":1,"b"`, `{1:2}`, `{"a":`} {
		_, err := ParseRequest(strings.NewReader(in))
		if assert.Error(t, err, in) {
			assert.NotContains(t, err.Error(), "duplicate", in)
		}
	}
	_, err := ParseRequest(errReader{})
	assert.ErrorContains(t, err, "failed to read stdin")
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestParseRequestBounds(t *testing.T) {
	// Exactly at the limit is read (and refused as invalid JSON padding is fine).
	pad := strings.Repeat(" ", MaxStdin-len(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`))
	_, err := ParseRequest(strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}` + pad))
	require.NoError(t, err)
	_, err = ParseRequest(strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}` + pad + " "))
	assert.ErrorContains(t, err, "larger than")

	names := strings.Repeat(`"a",`, MaxKnown) + `"a"`
	_, err = ParseRequest(strings.NewReader(`{"known_instances":[` + names + `],` + snapField + `}`))
	assert.ErrorContains(t, err, "more than")
	names = strings.Repeat(`"a",`, MaxKnown-1) + `"a"`
	_, err = ParseRequest(strings.NewReader(`{"known_instances":[` + names + `],` + snapField + `}`))
	assert.NoError(t, err)
}

// known_instances is bounded while it is scanned, before the decoder builds the
// slice: a request of tiny names at the stdin cap is refused without allocating
// it, and a long name is refused by the scan too.
func TestKnownInstancesBoundedBeforeDecode(t *testing.T) {
	n := (MaxStdin - 200) / 4
	body := `{"known_instances":[` + strings.Repeat(`"a",`, n) + `"a"],` + snapField + `}`
	require.LessOrEqual(t, len(body), MaxStdin)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := ParseRequest(strings.NewReader(body))
	runtime.ReadMemStats(&after)
	assert.ErrorContains(t, err, "more than")
	// The input itself is read once (about MaxStdin, with the growth of the
	// buffer); the former decode-then-count path measured 240 MiB at the cap.
	alloc := after.TotalAlloc - before.TotalAlloc
	t.Logf("TotalAlloc for a %d byte request: %d MiB", len(body), alloc>>20)
	assert.Less(t, alloc, uint64(100<<20))

	long := strings.Repeat("x", MaxName+1)
	_, err = ParseRequest(strings.NewReader(`{"known_instances":["` + long + `"],` + snapField + `}`))
	assert.ErrorContains(t, err, "empty or too long")
	_, err = ParseRequest(strings.NewReader(`{"known_instances":["` + long[1:] + `"],` + snapField + `}`))
	assert.NoError(t, err)
	// Each malformed shape has its own refusal, so each guard of the scan is
	// pinned by its message.
	for in, want := range map[string]string{
		`{"known_instances":["a",{"b":1}],` + snapField + `}`: "is not a string",
		`{"known_instances":["a",1],` + snapField + `}`:       "is not a string",
		`{"known_instances":["a",null],` + snapField + `}`:    "is not a string",
		`{"known_instances":{"a":1},` + snapField + `}`:       "is not an array",
		`{"known_instances":["a"`:                             "known_instances: ",
		`{"known_instances":`:                                 "known_instances: ",
		`{"known_instances":["a" "b"],` + snapField + `}`:     "known_instances: ",
		`{"x":{"a":1,"b"`:                                     "unexpected",
		`{"x":`:                                               "unexpected",
		`{1:2}`:                                               "object key: ",
		`{"known_instances":["a"}`:                            "known_instances: ",
	} {
		_, err = ParseRequest(strings.NewReader(in))
		assert.ErrorContains(t, err, want, in)
	}
	// A scalar or null is consumed and refused by the decoder, with its message.
	_, err = ParseRequest(strings.NewReader(`{"known_instances":7,` + snapField + `}`))
	assert.ErrorContains(t, err, "cannot unmarshal")
	// A repeated key after a null list is still found.
	_, err = ParseRequest(strings.NewReader(`{"known_instances":null,"known_instances":["a"],` + snapField + `}`))
	assert.ErrorContains(t, err, "duplicate key")
}

// The snapshot may be ahead of this host's clock by up to MaxSnapshotSkew, no
// more, and is handed to the collector as parsed.
func TestSnapshotSkewBoundary(t *testing.T) {
	for in, ok := range map[string]bool{
		"2026-01-01T00:05:00Z":      true, // exactly the skew
		"2026-01-01T00:05:01Z":      false,
		"2026-01-01T00:00:00Z":      true,
		"2026-01-01T01:05:00+01:00": true, // same instant as 00:05:00Z
		"2026-01-01T01:05:01+01:00": false,
	} {
		_, err := ParseRequest(strings.NewReader(`{"known_instances":[],"snapshot_time":"` + in + `"}`))
		if ok {
			assert.NoError(t, err, in)
		} else {
			assert.ErrorContains(t, err, "in the future", in)
		}
	}
}

func TestParseRequestWithoutReader(t *testing.T) {
	var err error
	require.NotPanics(t, func() { _, err = ParseRequest(nil) })
	assert.ErrorContains(t, err, "stdin is missing")
}

func TestRunPassesTheSnapshotToTheCollector(t *testing.T) {
	col := &fakeCollector{}
	setups := 0
	require.NoError(t, Run(context.Background(), env(goodEnv),
		strings.NewReader(`{"known_instances":[],"snapshot_time":"2025-12-31T23:00:00+01:00"}`), &bytes.Buffer{}, setupWith(col, "h", nil, &setups)))
	assert.True(t, col.opts.SnapshotTime.Equal(time.Date(2025, 12, 31, 22, 0, 0, 0, time.UTC)), col.opts.SnapshotTime.String())

	// A request without the snapshot never reaches OpenStack.
	setups = 0
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[]}`), &bytes.Buffer{}, setupWith(col, "h", nil, &setups))
	require.ErrorContains(t, err, "snapshot_time")
	assert.Zero(t, setups)
}

func TestRunReportsTheResult(t *testing.T) {
	col := &fakeCollector{res: client.GCResult{Reaped: []client.GCReaped{{Kind: "volume", ID: "v", Name: "n", Reason: "r"}}, Skipped: 2}}
	var out bytes.Buffer
	setups := 0
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":["a","b"],"snapshot_time":"2026-01-01T00:00:00Z"}`), &out, setupWith(col, "host", nil, &setups))
	require.NoError(t, err)
	assert.JSONEq(t, `{"reaped":[{"kind":"volume","id":"v","name":"n","reason":"r"}],"skipped":2,"failed":[]}`, out.String())
	assert.Equal(t, "host", col.opts.HostServerID)
	assert.Equal(t, goodEnv["GARM_CONTROLLER_ID"], col.opts.ControllerID)
	assert.Equal(t, map[string]struct{}{"a": {}, "b": {}}, col.opts.Known)
	assert.False(t, col.opts.DryRun)
}

func TestRunEmptyResultIsAnEmptyArray(t *testing.T) {
	var out bytes.Buffer
	setups := 0
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`), &out, setupWith(&fakeCollector{}, "h", nil, &setups))
	require.NoError(t, err)
	assert.JSONEq(t, `{"reaped":[],"skipped":0,"failed":[]}`, out.String())
}

// Every failed volume is logged on stderr, because GARM ignores "failed"; and
// when every delete that was tried failed the exit is non-zero with the full
// result written, while a partial failure or a dry run stays zero.
func TestRunLogsFailuresAndFailsWhenEveryDeleteFailed(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	stdin := `{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`
	run := func(res client.GCResult) (string, error) {
		var out bytes.Buffer
		setups := 0
		err := Run(context.Background(), env(goodEnv), strings.NewReader(stdin), &out, setupWith(&fakeCollector{res: res}, "h", nil, &setups))
		return out.String(), err
	}
	failed := []client.GCFailed{{ID: "v2", Name: "n2", Error: "boom"}}

	out, err := run(client.GCResult{Failed: failed, DeleteAttempts: 1, DeleteFailures: 1})
	require.ErrorContains(t, err, "all 1 delete(s) failed")
	assert.JSONEq(t, `{"reaped":[],"skipped":0,"failed":[{"id":"v2","name":"n2","error":"boom"}]}`, out)
	assert.Contains(t, logs.String(), `volume "v2"`)
	assert.Contains(t, logs.String(), "boom")

	// A Cinder error with a newline cannot forge a second log line.
	logs.Reset()
	_, err = run(client.GCResult{Failed: []client.GCFailed{{ID: "v3", Name: "n3", Error: "bad\n2026/01/01 forged line"}}, DeleteAttempts: 1, DeleteFailures: 1})
	require.Error(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "\n"), logs.String())
	assert.Contains(t, logs.String(), `bad\n2026/01/01 forged line`)

	// One delete worked: partial failure, exit zero.
	_, err = run(client.GCResult{Failed: failed, Reaped: []client.GCReaped{{ID: "v1"}}, DeleteAttempts: 2, DeleteFailures: 1})
	require.NoError(t, err)
	// A lock failure is not a delete attempt: nothing was tried, exit zero.
	_, err = run(client.GCResult{Failed: failed})
	require.NoError(t, err)
	// Nothing failed: zero.
	_, err = run(client.GCResult{DeleteAttempts: 1})
	require.NoError(t, err)
}

// A pass that ran but could not reap some volumes exits zero and lists them.
func TestRunFailedVolumesAreReportedWithExitZero(t *testing.T) {
	col := &fakeCollector{res: client.GCResult{
		Reaped: []client.GCReaped{{Kind: "volume", ID: "v1", Name: "n1", Reason: "r"}},
		Failed: []client.GCFailed{{ID: "v2", Name: "n2", Error: "boom"}},
	}}
	var out bytes.Buffer
	setups := 0
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`), &out, setupWith(col, "h", nil, &setups))
	require.NoError(t, err)
	assert.JSONEq(t, `{"reaped":[{"kind":"volume","id":"v1","name":"n1","reason":"r"}],"skipped":0,"failed":[{"id":"v2","name":"n2","error":"boom"}]}`, out.String())

	// Nothing reaped and only failures: the pass still ran.
	col = &fakeCollector{res: client.GCResult{Failed: []client.GCFailed{{ID: "v2", Name: "n2", Error: "boom"}}}, err: errors.New("stopped")}
	out.Reset()
	err = Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`), &out, setupWith(col, "h", nil, &setups))
	require.ErrorContains(t, err, "stopped")
	assert.Contains(t, out.String(), `"id":"v2"`)
}

func TestRunDryRunSwitch(t *testing.T) {
	for v, want := range map[string]bool{"1": true, " 1 ": true, "": false, "0": false, "true": false} {
		col := &fakeCollector{}
		setups := 0
		e := map[string]string{DryRunEnv: v}
		for k, x := range goodEnv {
			e[k] = x
		}
		require.NoError(t, Run(context.Background(), env(e), strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`), &bytes.Buffer{}, setupWith(col, "h", nil, &setups)))
		assert.Equal(t, want, col.opts.DryRun, "%q", v)
	}
}

// A bad request or environment reaps nothing: OpenStack is never reached.
func TestRunRefusesBeforeTouchingOpenStack(t *testing.T) {
	cases := map[string]struct {
		env   map[string]string
		stdin string
	}{
		"no config file":  {map[string]string{"GARM_CONTROLLER_ID": "c"}, `{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`},
		"no controller":   {map[string]string{"GARM_PROVIDER_CONFIG_FILE": "f"}, `{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`},
		"empty stdin":     {goodEnv, ``},
		"missing list":    {goodEnv, `{}`},
		"invalid json":    {goodEnv, `{`},
		"duplicate list":  {goodEnv, `{"known_instances":["a"],"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`},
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
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`), &out, setupWith(nil, "", errors.New("no host"), &setups))
	require.ErrorContains(t, err, "no host")
	assert.Empty(t, out.String())
}

func TestRunFailureWithoutResultWritesNothing(t *testing.T) {
	col := &fakeCollector{err: errors.New("list failed")}
	setups := 0
	var out bytes.Buffer
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`), &out, setupWith(col, "h", nil, &setups))
	require.ErrorContains(t, err, "list failed")
	assert.Empty(t, out.String())
}

// The collector stopped part-way (for example ctx ended): the partial result is
// written AND the exit is non-zero.
func TestRunPartialFailureWritesTheResultAndFails(t *testing.T) {
	col := &fakeCollector{res: client.GCResult{Reaped: []client.GCReaped{{Kind: "volume", ID: "v"}}}, err: errors.New("one delete failed")}
	setups := 0
	var out bytes.Buffer
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`), &out, setupWith(col, "h", nil, &setups))
	require.ErrorContains(t, err, "one delete failed")
	assert.Contains(t, out.String(), `"id":"v"`)

	col = &fakeCollector{res: client.GCResult{Skipped: 1}, err: errors.New("lock failed")}
	out.Reset()
	err = Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`), &out, setupWith(col, "h", nil, &setups))
	require.Error(t, err)
	assert.Contains(t, out.String(), `"skipped":1`)
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed pipe") }

func TestRunStdoutFailure(t *testing.T) {
	setups := 0
	err := Run(context.Background(), env(goodEnv), strings.NewReader(`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`), failWriter{}, setupWith(&fakeCollector{}, "h", nil, &setups))
	assert.ErrorContains(t, err, "failed to write the result")
}

func FuzzParseRequest(f *testing.F) {
	for _, s := range []string{
		`{"known_instances":["a"],"snapshot_time":"2026-01-01T00:00:00Z"}`, `{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00Z"}`, `{}`, ``, `null`, `[]`,
		`{"known_instances":null}`, `{"known_instances":[""]}`, `{"known_instances":["a"]} x`,
		`{"known_instances":["\u0000"],"x":1}`, `{"known_instances":[1]}`,
		`{"known_instances":[],"snapshot_time":"2999-01-01T00:00:00Z"}`,
		`{"known_instances":[],"snapshot_time":"2026-01-01T00:00:00+01:00"}`,
		`{"known_instances":[],"known_instances":["a"],"snapshot_time":"2026-01-01T00:00:00Z"}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		req, err := ParseRequest(bytes.NewReader(data))
		if err != nil {
			return
		}
		// An accepted request always carries a parsed snapshot, never in the
		// future beyond the allowed skew: nothing could otherwise be spared.
		if req.snapshot.IsZero() || req.SnapshotTime == "" {
			t.Fatalf("accepted a request without a snapshot: %q", data)
		}
		if parsed, perr := time.Parse(time.RFC3339, req.SnapshotTime); perr != nil || !parsed.Equal(req.snapshot) {
			t.Fatalf("snapshot %v does not match %q", req.snapshot, req.SnapshotTime)
		}
		if req.snapshot.After(Now().Add(MaxSnapshotSkew)) {
			t.Fatalf("accepted a snapshot in the future: %v", req.snapshot)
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
