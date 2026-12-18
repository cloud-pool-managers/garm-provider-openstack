//    Copyright 2026 Cloud Pool Managers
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
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudbase/garm-provider-openstack/internal/console"
)

// End to end: OS_CACERT=~/ca.pem, existing under the (seamed) home, is expanded
// by us and used against a TLS server that only it can verify.
func TestConnectUsesATildeOSCACERT(t *testing.T) {
	clearOS(t)
	h := home(t)
	ks := fakeCloud(t, true)
	b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ks.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(h, "ca.pem"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OS_CACERT", "~/ca.pem")
	cloudsYAML(t, ks.URL, "")
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err != nil {
		t.Fatalf("a ~ OS_CACERT was not used: %v", err)
	}
	if w.Len() != 0 {
		t.Fatalf("unexpected warning %q", w.String())
	}
	if got := os.Getenv("OS_CACERT"); got != filepath.Join(h, "ca.pem") {
		t.Fatalf("OS_CACERT = %q, want the expanded path", got)
	}
}

func TestConnectOSCACERTSetenvFailureIsReported(t *testing.T) {
	clearOS(t)
	h := home(t)
	if err := os.WriteFile(filepath.Join(h, "ca.pem"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OS_CACERT", "~/ca.pem")
	old := setenv
	setenv = func(string, string) error { return fmt.Errorf("boom") }
	defer func() { setenv = old }()
	if _, err := connect(context.Background(), "c", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want the setenv failure", err)
	}
}

func TestAnnounceNamesTheMarker(t *testing.T) {
	var w bytes.Buffer
	announce(&w)
	if !strings.Contains(w.String(), console.UnterminatedMarker) || !strings.HasSuffix(w.String(), "\n") {
		t.Fatalf("got %q", w.String())
	}
}
