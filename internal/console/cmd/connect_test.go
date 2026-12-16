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

package main

import (
	"bytes"
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// clearOS empties every OS_* variable, so nothing of the developer's
// environment reaches clientconfig; t.Setenv restores them afterwards.
func clearOS(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "OS_") {
			t.Setenv(k, "")
		}
	}
}

// fakeCloud starts a Keystone v3 whose catalog holds a compute endpoint in R1
// (first) and in R2, and returns its URL.
func fakeCloud(t *testing.T, tls bool) *httptest.Server {
	t.Helper()
	var ks *httptest.Server
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/auth/tokens") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Subject-Token", "tok")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":{"expires_at":"2099-01-01T00:00:00.000000Z","methods":["password"],
"user":{"id":"u","name":"u"},"project":{"id":"p","name":"p"},
"catalog":[{"type":"compute","name":"nova","id":"c","endpoints":[
{"id":"e","interface":"public","region":"R1","region_id":"R1","url":"%s/r1/v2.1"},
{"id":"f","interface":"public","region":"R2","region_id":"R2","url":"%s/r2/v2.1"}]}]}}`, ks.URL, ks.URL)
	})
	if tls {
		ks = httptest.NewTLSServer(h)
	} else {
		ks = httptest.NewServer(h)
	}
	t.Cleanup(ks.Close)
	return ks
}

// cloudsYAML writes a clouds.yaml with one entry "c" and points clientconfig at
// it. extra is appended to the entry (two-space indented lines).
func cloudsYAML(t *testing.T, authURL, extra string) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "clouds.yaml")
	y := fmt.Sprintf(`clouds:
  c:
    auth:
      auth_url: %s/v3
      username: u
      password: p
      project_name: p
      user_domain_name: Default
      project_domain_name: Default
    identity_api_version: 3
%s`, authURL, extra)
	if err := os.WriteFile(f, []byte(y), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OS_CLIENT_CONFIG_FILE", f)
}

// writeCA writes the TLS server's certificate as a PEM CA file: the httptest
// certificate is self-signed and is not in the system roots, so it verifies
// only when the file is honoured.
func writeCA(t *testing.T, ks *httptest.Server) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ca.pem")
	b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ks.Certificate().Raw})
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func missingPath(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "no-such-ca.pem")
	if _, err := os.Stat(p); err == nil {
		t.Fatal("the CA file must not exist")
	}
	return p
}

func TestConnectMissingEntryCACertWarnsAndConnects(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, false)
	p := missingPath(t)
	cloudsYAML(t, ks.URL, "    region_name: R2\n    cacert: "+p+"\n")
	var w bytes.Buffer
	c, err := connect(context.Background(), "c", &w)
	if err != nil {
		t.Fatalf("a missing cacert stopped the client: %v", err)
	}
	if want := "console: warning: cacert " + p + " not found; using the system roots\n"; w.String() != want {
		t.Fatalf("warning = %q, want exactly %q", w.String(), want)
	}
	if want := ks.URL + "/r2/v2.1/"; c.Endpoint != want {
		t.Fatalf("endpoint = %q, want %q", c.Endpoint, want)
	}
}

func TestConnectMissingEnvCACertWarnsAndConnects(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, false)
	p := missingPath(t)
	cloudsYAML(t, ks.URL, "")
	t.Setenv("OS_CACERT", p)
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err != nil {
		t.Fatalf("a missing OS_CACERT stopped the client: %v", err)
	}
	if !strings.Contains(w.String(), "cacert "+p+" not found") {
		t.Fatalf("no warning: %q", w.String())
	}
}

// A missing CA is dropped, not trusted blindly: against a TLS server whose
// certificate is not in the system roots the connection must still fail.
func TestConnectMissingCACertKeepsVerificationOn(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, true)
	cloudsYAML(t, ks.URL, "    cacert: "+missingPath(t)+"\n")
	var w bytes.Buffer
	_, err := connect(context.Background(), "c", &w)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("err = %v, want a certificate verification error", err)
	}
}

func TestConnectUsesAnExistingCACert(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, true)
	cloudsYAML(t, ks.URL, "    cacert: "+writeCA(t, ks)+"\n")
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err != nil {
		t.Fatalf("an existing cacert was not used: %v", err)
	}
	if w.Len() != 0 {
		t.Fatalf("unexpected warning %q", w.String())
	}
}

func TestConnectUsesAnExistingEnvCACert(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, true)
	cloudsYAML(t, ks.URL, "")
	t.Setenv("OS_CACERT", writeCA(t, ks))
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err != nil {
		t.Fatalf("an existing OS_CACERT was not used: %v", err)
	}
	if w.Len() != 0 {
		t.Fatalf("unexpected warning %q", w.String())
	}
}

func TestConnectMalformedCACertFails(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, false)
	bad := filepath.Join(t.TempDir(), "bad.pem")
	if err := os.WriteFile(bad, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	cloudsYAML(t, ks.URL, "    cacert: "+bad+"\n")
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err == nil {
		t.Fatal("a malformed cacert must fail")
	}
	if w.Len() != 0 {
		t.Fatalf("a file that exists got a warning: %q", w.String())
	}
}

func TestConnectRegion(t *testing.T) {
	cases := []struct {
		name, entry, env, want string
	}{
		// clientconfig (requests.go:875-883) lets the entry override OS_REGION_NAME.
		{"the entry overrides the environment", "    region_name: R2\n", "R1", "/r2/v2.1/"},
		{"entry", "    region_name: R2\n", "", "/r2/v2.1/"},
		{"environment alone", "", "R2", "/r2/v2.1/"},
		{"empty region takes the first endpoint", "", "", "/r1/v2.1/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearOS(t)
			ks := fakeCloud(t, false)
			cloudsYAML(t, ks.URL, tc.entry)
			t.Setenv("OS_REGION_NAME", tc.env)
			c, err := connect(context.Background(), "c", &bytes.Buffer{})
			if err != nil {
				t.Fatal(err)
			}
			if want := ks.URL + tc.want; c.Endpoint != want {
				t.Fatalf("endpoint = %q, want %q", c.Endpoint, want)
			}
		})
	}
}

func TestConnectRefusesFailedAuthentication(t *testing.T) {
	clearOS(t)
	ks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	defer ks.Close()
	cloudsYAML(t, ks.URL, "")
	if c, err := connect(context.Background(), "c", &bytes.Buffer{}); err == nil || c != nil {
		t.Fatalf("connect = %v, %v; want an error and no client", c, err)
	}
}

func TestConnectReportsAnUnreadableCloudsYAML(t *testing.T) {
	clearOS(t)
	f := filepath.Join(t.TempDir(), "clouds.yaml")
	if err := os.WriteFile(f, []byte("clouds: [unclosed"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OS_CLIENT_CONFIG_FILE", f)
	_, err := connect(context.Background(), "c", &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "unable to load clouds.yaml") {
		t.Fatalf("err = %v, want the clouds.yaml load error", err)
	}
}

func TestConnectFailsWhenOSCACertCannotBeUnset(t *testing.T) {
	clearOS(t)
	cloudsYAML(t, fakeCloud(t, false).URL, "") // everything else would succeed
	t.Setenv("OS_CACERT", missingPath(t))
	old := unsetenv
	unsetenv = func(string) error { return fmt.Errorf("boom") }
	defer func() { unsetenv = old }()
	if c, err := connect(context.Background(), "c", &bytes.Buffer{}); err == nil || c != nil || err.Error() != "boom" {
		t.Fatalf("connect = %v, %v; want the unset error", c, err)
	}
}
