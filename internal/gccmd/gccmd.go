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

// Package gccmd implements the GarbageCollect command that GARM sends to an
// external provider: the runner names GARM still knows arrive on stdin and the
// volumes this provider leaked are reaped.
package gccmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"github.com/cloudbase/garm-provider-openstack/client"
	"github.com/cloudbase/garm-provider-openstack/config"
)

const (
	// Command is the value of GARM_COMMAND that selects this package.
	Command = "GarbageCollect"
	// DryRunEnv, set to 1, lists what would be reaped and deletes nothing.
	DryRunEnv = "GARM_PROVIDER_GC_DRY_RUN"

	// MaxStdin bounds the request read from stdin: 16 MiB holds MaxKnown names
	// of MaxName bytes each (about 13 MB with their JSON framing).
	MaxStdin = 16 << 20
	// MaxKnown bounds the number of runner names in a request.
	MaxKnown = 50000
	// MaxName bounds the length of one runner name.
	MaxName = 256
)

// Request is the stdin of the command.
type Request struct {
	KnownInstances []string `json:"known_instances"`
	// SnapshotTime is when GARM read its database (RFC 3339). A runner created
	// after it is absent from KnownInstances while alive, so nothing created
	// after it may be reaped.
	SnapshotTime string `json:"snapshot_time"`

	// snapshot is SnapshotTime, parsed by ParseRequest.
	snapshot time.Time
}

// MaxSnapshotSkew is how far in the future snapshot_time may be (clock skew
// between GARM and this host).
const MaxSnapshotSkew = 5 * time.Minute

// Now is the clock of ParseRequest (tests).
var Now = time.Now

// ParseRequest decodes and validates the stdin of the command. Anything but a
// single JSON object with a known_instances array is refused: with a missing
// list every volume would look unknown.
func ParseRequest(r io.Reader) (Request, error) {
	if r == nil {
		return Request{}, errors.New("stdin is missing")
	}
	data, err := io.ReadAll(io.LimitReader(r, MaxStdin+1))
	if err != nil {
		return Request{}, fmt.Errorf("failed to read stdin: %w", err)
	}
	if len(data) > MaxStdin {
		return Request{}, fmt.Errorf("stdin is larger than %d bytes", MaxStdin)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return Request{}, errors.New("stdin is empty")
	}
	if err := refuseDuplicateKeys(data); err != nil {
		return Request{}, fmt.Errorf("invalid stdin: %w", err)
	}
	// Unknown fields are ignored: GARM's contract lets the request grow.
	dec := json.NewDecoder(bytes.NewReader(data))
	var req Request
	if err := dec.Decode(&req); err != nil {
		return Request{}, fmt.Errorf("invalid stdin: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Request{}, errors.New("invalid stdin: trailing data")
	}
	if req.KnownInstances == nil {
		return Request{}, errors.New("invalid stdin: known_instances is missing or null")
	}
	if req.SnapshotTime == "" {
		return Request{}, errors.New("invalid stdin: snapshot_time is missing")
	}
	snap, err := time.Parse(time.RFC3339, req.SnapshotTime)
	if err != nil {
		return Request{}, fmt.Errorf("invalid stdin: snapshot_time is not RFC 3339: %w", err)
	}
	if snap.After(Now().Add(MaxSnapshotSkew)) {
		return Request{}, errors.New("invalid stdin: snapshot_time is in the future")
	}
	req.snapshot = snap
	if len(req.KnownInstances) > MaxKnown {
		return Request{}, fmt.Errorf("invalid stdin: more than %d known instances", MaxKnown)
	}
	for _, n := range req.KnownInstances {
		if n == "" || len(n) > MaxName {
			return Request{}, errors.New("invalid stdin: a known instance name is empty or too long")
		}
	}
	return req, nil
}

// refuseDuplicateKeys refuses a top-level object that repeats a key: the
// decoder would keep the last one silently, so two known_instances could hide
// the one a reader of the request believes in. encoding/json also matches keys
// without regard to case, so the comparison does too. A document that is not an
// object, or one that is malformed, is left to the real decoder to refuse: a
// token or value error here ends the scan at once (the loop returns nil on any
// error, so it never depends on More to stop) and the real decoder reports it,
// without a second place that judges syntax.
//
// The same walk bounds known_instances token by token: more than MaxKnown
// names, or a name longer than MaxName, is refused before the real decoder
// builds the slice, so a request packed with tiny names never allocates it.
func refuseDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, _ := dec.Token()
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil
	}
	seen := map[string]struct{}{}
	for dec.More() {
		kt, _ := dec.Token()
		key, ok := kt.(string)
		if !ok {
			return nil // a token error leaves nil: the decoder reports it
		}
		// encoding/json folds case with Unicode rules (U+017F matches "s", U+212A
		// matches "k"); the request has only ASCII keys, so any other byte is
		// refused rather than folded here a second way.
		for i := 0; i < len(key); i++ {
			if key[i] >= 0x80 {
				return fmt.Errorf("non-ASCII key %q", key)
			}
		}
		folded := strings.ToLower(key)
		if _, dup := seen[folded]; dup {
			return fmt.Errorf("duplicate key %q", key)
		}
		seen[folded] = struct{}{}
		if folded == "known_instances" {
			stop, err := boundKnown(dec)
			if err != nil || stop {
				return err
			}
			continue
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil
		}
	}
	return nil
}

// boundKnown consumes the value of known_instances token by token and refuses
// one with more than MaxKnown elements or a string element longer than MaxName.
// stop is true when the value is not a plain array of tokens (or a token error
// occurred): the scan ends and the real decoder judges the document.
func boundKnown(dec *json.Decoder) (stop bool, err error) {
	tok, terr := dec.Token()
	if terr != nil {
		return true, nil
	}
	d, isDelim := tok.(json.Delim)
	if !isDelim {
		return false, nil // null or a scalar: consumed, the decoder refuses it
	}
	if d != '[' {
		return true, nil
	}
	n := 0
	for dec.More() {
		tok, terr := dec.Token()
		if terr != nil {
			return true, nil
		}
		n++
		if n > MaxKnown {
			return true, fmt.Errorf("more than %d known instances", MaxKnown)
		}
		switch v := tok.(type) {
		case string:
			if len(v) > MaxName {
				return true, errors.New("a known instance name is empty or too long")
			}
		case json.Delim:
			return true, nil // a nested value: the decoder refuses it
		}
	}
	if _, terr := dec.Token(); terr != nil { // the closing bracket
		return true, nil
	}
	return false, nil
}

// Collector is what Run needs from the OpenStack side.
type Collector interface {
	GarbageCollect(ctx context.Context, opts client.GCOptions) (client.GCResult, error)
}

// Setup builds the collector and finds the id of this GARM host.
type Setup func(ctx context.Context, configFile, controllerID string) (Collector, string, error)

// OpenStackSetup is the production Setup.
func OpenStackSetup(ctx context.Context, configFile, controllerID string) (Collector, string, error) {
	return openStackSetup(ctx, configFile, controllerID, config.NewConfig, client.NewClient, client.OwnServerID)
}

// openStackSetup is OpenStackSetup with its three steps as parameters, so that
// each failure can be exercised without a cloud.
func openStackSetup(
	ctx context.Context, configFile, controllerID string,
	newConfig func(string) (*config.Config, error),
	newClient func(context.Context, *config.Config, string) (*client.OpenstackClient, error),
	ownServerID func(context.Context, string, string) (string, error),
) (Collector, string, error) {
	conf, err := newConfig(configFile)
	if err != nil {
		return nil, "", fmt.Errorf("error loading config: %w", err)
	}
	cli, err := newClient(ctx, conf, controllerID)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get client: %w", err)
	}
	host, err := ownServerID(ctx, conf.ProviderServerID, conf.MetadataURL)
	if err != nil {
		return nil, "", fmt.Errorf("cannot name the GARM host server (set provider_server_id): %w", err)
	}
	return cli, host, nil
}

// Run executes one GarbageCollect pass. getenv reads the environment, stdin
// and stdout are the command's. It returns an error (so a non-zero exit) when
// the request is unusable or the pass failed; the request is validated before
// anything touches OpenStack, so a bad request reaps nothing. The result is
// written to stdout whenever the pass ran; volumes that could not be reaped are
// listed in its "failed" array and the exit status stays zero, unless at least
// one delete was tried and every one of them failed. Each failure is also
// logged on stderr, which GARM keeps only when the exit status is non-zero.
func Run(ctx context.Context, getenv func(string) string, stdin io.Reader, stdout io.Writer, setup Setup) error {
	configFile := getenv("GARM_PROVIDER_CONFIG_FILE")
	controllerID := getenv("GARM_CONTROLLER_ID")
	if configFile == "" {
		return errors.New("GARM_PROVIDER_CONFIG_FILE is not set")
	}
	if controllerID == "" {
		return errors.New("GARM_CONTROLLER_ID is not set")
	}
	req, err := ParseRequest(stdin)
	if err != nil {
		return err
	}
	known := make(map[string]struct{}, len(req.KnownInstances))
	for _, n := range req.KnownInstances {
		known[n] = struct{}{}
	}
	col, host, err := setup(ctx, configFile, controllerID)
	if err != nil {
		return err
	}
	if col == nil {
		return errors.New("setup returned no collector")
	}
	res, gcErr := col.GarbageCollect(ctx, client.GCOptions{
		HostServerID: host,
		ControllerID: controllerID,
		Known:        known,
		SnapshotTime: req.snapshot,
		DryRun:       strings.TrimSpace(getenv(DryRunEnv)) == "1",
	})
	if res.Reaped == nil {
		res.Reaped = []client.GCReaped{}
	}
	if res.Failed == nil {
		res.Failed = []client.GCFailed{}
	}
	if gcErr != nil && len(res.Reaped) == 0 && res.Skipped == 0 && len(res.Failed) == 0 {
		return gcErr
	}
	// GARM ignores "failed" and discards stderr on exit 0, so these lines
	// surface only when every attempt failed (non-zero exit); a partial
	// failure is visible only in the stdout JSON and in the next pass.
	for _, f := range res.Failed {
		log.Printf("garbage collect: volume %q (runner %q) not reaped: %q", f.ID, f.Name, f.Error)
	}
	if err := json.NewEncoder(stdout).Encode(res); err != nil {
		return fmt.Errorf("failed to write the result: %w", err)
	}
	if gcErr == nil && res.DeleteAttempts > 0 && res.DeleteFailures == res.DeleteAttempts {
		// Every delete that was tried failed: a non-zero exit is the only thing
		// GARM reads, so it warns. The result above is complete.
		return fmt.Errorf("garbage collect: all %d delete(s) failed", res.DeleteAttempts)
	}
	return gcErr
}
