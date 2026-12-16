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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConnectIgnoresMissingCACert reproduces the defect: a clouds.yaml entry
// whose cacert file does not exist stopped the client ("error parsing CA Cert")
// because clientconfig.NewServiceClient loads it. osvm authenticates through
// AuthenticatedClient, which does not, and so must connect.
func TestConnectIgnoresMissingCACert(t *testing.T) {
	var ks *httptest.Server
	ks = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/auth/tokens") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Subject-Token", "tok")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":{"expires_at":"2099-01-01T00:00:00.000000Z","methods":["password"],
"user":{"id":"u","name":"u"},"project":{"id":"p","name":"p"},
"catalog":[{"type":"compute","name":"nova","id":"c","endpoints":[
{"id":"e","interface":"public","region":"R1","region_id":"R1","url":"%s/compute/v2.1"},
{"id":"f","interface":"public","region":"R2","region_id":"R2","url":"%s/other/v2.1"}]}]}}`, ks.URL, ks.URL)
	}))
	defer ks.Close()

	dir := t.TempDir()
	missing := filepath.Join(dir, "no-such-ca.pem")
	yaml := fmt.Sprintf(`clouds:
  c:
    auth:
      auth_url: %s/v3
      username: u
      password: p
      project_name: p
      user_domain_name: Default
      project_domain_name: Default
    region_name: R2
    identity_api_version: 3
    cacert: %s
`, ks.URL, missing)
	f := filepath.Join(dir, "clouds.yaml")
	if err := os.WriteFile(f, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("the CA file must not exist")
	}
	t.Setenv("OS_CLIENT_CONFIG_FILE", f)
	t.Setenv("OS_CLOUD", "")

	c, err := connect(context.Background(), "c")
	if err != nil {
		t.Fatalf("a missing cacert stopped the client: %v", err)
	}
	// The entry's region is honoured.
	if want := ks.URL + "/other/v2.1/"; c.Endpoint != want {
		t.Fatalf("endpoint = %q, want %q", c.Endpoint, want)
	}
}

// TestConnectRefusesFailedAuthentication: a rejected login is an error, not a
// client built on a half-open provider.
func TestConnectRefusesFailedAuthentication(t *testing.T) {
	ks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	defer ks.Close()
	dir := t.TempDir()
	f := filepath.Join(dir, "clouds.yaml")
	yaml := fmt.Sprintf("clouds:\n  c:\n    auth:\n      auth_url: %s/v3\n      username: u\n      password: p\n      project_name: p\n      user_domain_name: Default\n      project_domain_name: Default\n    identity_api_version: 3\n", ks.URL)
	if err := os.WriteFile(f, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OS_CLIENT_CONFIG_FILE", f)
	t.Setenv("OS_CLOUD", "")
	if c, err := connect(context.Background(), "c"); err == nil || c != nil {
		t.Fatalf("connect = %v, %v; want an error and no client", c, err)
	}
}
