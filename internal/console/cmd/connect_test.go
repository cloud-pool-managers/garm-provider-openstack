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
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// clearOS isolates the test from the machine: every OS_* variable is emptied,
// HOME and XDG_CONFIG_HOME point at an empty temp directory and the working
// directory is an empty one, so neither the developer's environment nor a
// secure.yaml / clouds-public.yaml of the current directory or of
// ~/.config/openstack reaches clientconfig (clouds.yaml is always named by
// OS_CLIENT_CONFIG_FILE, which each test sets). t.Setenv and t.Chdir restore
// everything afterwards. clientconfig also looks in /etc/openstack and asks
// os/user (not $HOME, with cgo) for the home directory: a file it would then
// read outside the temp directories makes the test skip, loudly, rather than
// depend on the machine.
func clearOS(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "OS_") {
			t.Setenv(k, "")
		}
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	dirs := []string{"/etc/openstack"}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		dirs = append(dirs, filepath.Join(u.HomeDir, ".config", "openstack"))
	}
	for _, d := range dirs {
		for _, n := range []string{"clouds-public.yaml", "clouds-public.yml", "secure.yaml", "secure.yml"} {
			if _, err := os.Stat(filepath.Join(d, n)); err == nil {
				// In CI a skip is invisible (no -v): there it is a failure.
				if os.Getenv("CI") != "" {
					t.Fatalf("%s exists on this CI machine and clientconfig would read it", filepath.Join(d, n))
				}
				t.Skipf("%s exists on this machine and clientconfig would read it", filepath.Join(d, n))
			}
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
	if want := "console: warning: cacert " + p + " not found; ignoring it\n"; w.String() != want {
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

// GetCloudFromYAML sets Verify to true when the entry has none
// (requests.go:307-310) and the entry overrides OS_INSECURE (:797-801), so
// OS_INSECURE alone must not turn verification off.
func TestConnectOSInsecureDoesNotDisableVerification(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, true)
	cloudsYAML(t, ks.URL, "")
	t.Setenv("OS_INSECURE", "true")
	_, err := connect(context.Background(), "c", &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("err = %v, want a certificate verification error", err)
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

// home points gophercloud (user.Current) and our seam at a temp directory.
func home(t *testing.T) string {
	t.Helper()
	h := t.TempDir()
	t.Setenv("HOME", h)
	old := homeDir
	homeDir = func() (string, error) { return h, nil }
	t.Cleanup(func() { homeDir = old })
	return h
}

// The wrapper resolves ~/ through homeDir, so an existing file there is kept
// and a missing one is blanked with the warning. gophercloud's own expansion
// (internal/util.go:90-102) is its code and is not exercised here.
func TestMissingCAKeepsAnExistingTildeCACert(t *testing.T) {
	clearOS(t)
	h := home(t)
	if err := os.WriteFile(filepath.Join(h, "ca.pem"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cloudsYAML(t, "http://unused", "    cacert: ~/ca.pem\n")
	var w bytes.Buffer
	clouds, err := missingCA{cloud: "c", warn: &w, seen: map[string]bool{}}.LoadCloudsYAML()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := clouds["c"].CACertFile, filepath.Join(h, "ca.pem"); got != want {
		t.Fatalf("CACertFile = %q, want it expanded to %q", got, want)
	}
	if w.Len() != 0 {
		t.Fatalf("unexpected warning %q", w.String())
	}
}

func TestMissingCABlanksAMissingTildeCACert(t *testing.T) {
	clearOS(t)
	home(t)
	cloudsYAML(t, "http://unused", "    cacert: ~/nope.pem\n")
	var w bytes.Buffer
	clouds, err := missingCA{cloud: "c", warn: &w, seen: map[string]bool{}}.LoadCloudsYAML()
	if err != nil {
		t.Fatal(err)
	}
	if got := clouds["c"].CACertFile; got != "" {
		t.Fatalf("CACertFile = %q, want it blanked", got)
	}
	if want := "console: warning: cacert ~/nope.pem not found; ignoring it\n"; w.String() != want {
		t.Fatalf("warning = %q, want %q", w.String(), want)
	}
}

func TestConnectMissingTildeCACertWarns(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, false)
	home(t)
	cloudsYAML(t, ks.URL, "    cacert: ~/nope.pem\n")
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err != nil {
		t.Fatal(err)
	}
	if want := "console: warning: cacert ~/nope.pem not found; ignoring it\n"; w.String() != want {
		t.Fatalf("warning = %q, want %q", w.String(), want)
	}
}

func TestAbsentTilde(t *testing.T) {
	h := home(t)
	if err := os.WriteFile(filepath.Join(h, "~x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(h) // "~x" is literal: a file of that name in the cwd
	if absent("~") {
		t.Fatal(`"~" is the home directory, which exists`)
	}
	if absent("~/") {
		t.Fatal(`"~/" is the home directory, which exists`)
	}
	if !absent("~/nope") {
		t.Fatal(`"~/nope" does not exist`)
	}
	if absent("~x") {
		t.Fatal(`"~x" stays literal and exists in the cwd`)
	}
	if !absent("~y") {
		t.Fatal(`"~y" stays literal and does not exist`)
	}
	homeDir = func() (string, error) { return "", fmt.Errorf("no user") }
	if absent("~/nope") {
		t.Fatal("an unresolvable home must not claim absence")
	}
}

func TestHomeDirFollowsTheUserLookup(t *testing.T) {
	old := currentUser
	defer func() { currentUser = old }()
	currentUser = func() (*user.User, error) { return &user.User{HomeDir: "/h"}, nil }
	if h, err := homeDir(); err != nil || h != "/h" {
		t.Fatalf("homeDir = %q, %v; want /h", h, err)
	}
	currentUser = func() (*user.User, error) { return &user.User{HomeDir: "/x"}, fmt.Errorf("no such user") }
	if h, err := homeDir(); err == nil || err.Error() != "no such user" || h != "" {
		t.Fatalf("homeDir = %q, %v; want the lookup error", h, err)
	}
}

// Base64 holds "/", so Stat of a short inline PEM is a plain ENOENT on every
// system (a long one is ENAMETOOLONG only on some): it must still not be absent.
func TestAbsentInlinePEM(t *testing.T) {
	pem := "-----BEGIN CERTIFICATE-----\nAAAA/BBBB\n-----END CERTIFICATE-----\n"
	if _, err := os.Stat(pem); !os.IsNotExist(err) {
		t.Fatalf("precondition: Stat(pem) = %v, want ENOENT", err)
	}
	if absent(pem) {
		t.Fatal("an inline PEM is contents, not a missing path")
	}
}

// An inline PEM is not a file: it must neither warn nor be dropped.
func TestConnectUsesAnInlinePEMCACert(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, true)
	b, err := os.ReadFile(writeCA(t, ks))
	if err != nil {
		t.Fatal(err)
	}
	pemText := string(b)
	indented := "    cacert: |\n      " + strings.ReplaceAll(strings.TrimSpace(pemText), "\n", "\n      ") + "\n"
	for _, where := range []string{"entry", "env"} {
		t.Run(where, func(t *testing.T) {
			clearOS(t)
			if where == "entry" {
				cloudsYAML(t, ks.URL, indented)
			} else {
				cloudsYAML(t, ks.URL, "")
				t.Setenv("OS_CACERT", pemText)
			}
			var w bytes.Buffer
			if _, err := connect(context.Background(), "c", &w); err != nil {
				t.Fatalf("an inline PEM was not used: %v", err)
			}
			if w.Len() != 0 {
				t.Fatalf("unexpected warning %q", w.String())
			}
		})
	}
}

// The entry's missing cacert is ignored; OS_CACERT then supplies the CA
// (requests.go:757-763), so the warning must not claim the system roots.
func TestConnectMissingEntryCACertFallsBackToEnvCACert(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, true)
	p := missingPath(t)
	cloudsYAML(t, ks.URL, "    cacert: "+p+"\n")
	t.Setenv("OS_CACERT", writeCA(t, ks))
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err != nil {
		t.Fatalf("OS_CACERT was not used: %v", err)
	}
	if want := "console: warning: cacert " + p + " not found; ignoring it\n"; w.String() != want {
		t.Fatalf("warning = %q, want %q", w.String(), want)
	}
}

// secure.yaml is merged after clouds.yaml (requests.go:266-295) and is found in
// the working directory first (utils.go:137-148).
func TestConnectMissingSecureYAMLCACertWarnsAndConnects(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, false)
	h := home(t)
	cloudsYAML(t, ks.URL, "")
	p := missingPath(t)
	if err := os.WriteFile(filepath.Join(h, "secure.yaml"), []byte("clouds:\n  c:\n    cacert: "+p+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(h)
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err != nil {
		t.Fatalf("a missing cacert of secure.yaml stopped the client: %v", err)
	}
	if want := "console: warning: cacert " + p + " not found; ignoring it\n"; w.String() != want {
		t.Fatalf("warning = %q, want %q", w.String(), want)
	}
}

func TestConnectMissingPublicYAMLCACertWarnsAndConnects(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, false)
	h := home(t)
	p := missingPath(t)
	cloudsYAML(t, ks.URL, "    profile: pub\n")
	if err := os.WriteFile(filepath.Join(h, "clouds-public.yaml"), []byte("public-clouds:\n  pub:\n    cacert: "+p+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(h)
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err != nil {
		t.Fatalf("a missing cacert of clouds-public.yaml stopped the client: %v", err)
	}
	if want := "console: warning: cacert " + p + " not found; ignoring it\n"; w.String() != want {
		t.Fatalf("warning = %q, want %q", w.String(), want)
	}
}

func TestConnectReportsAnUnreadableSecureAndPublicYAML(t *testing.T) {
	for _, tc := range []struct{ file, entry, want string }{
		{"secure.yaml", "", "unable to load secure.yaml"},
		{"clouds-public.yaml", "    profile: pub\n", "unable to load clouds-public.yaml"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			clearOS(t)
			ks := fakeCloud(t, false)
			h := home(t)
			cloudsYAML(t, ks.URL, tc.entry)
			if err := os.WriteFile(filepath.Join(h, tc.file), []byte("clouds: [unclosed"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Chdir(h)
			_, err := connect(context.Background(), "c", &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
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

// Only the selected cloud's missing cacert is reported: another entry of the
// same clouds.yaml, secure.yaml or clouds-public.yaml stays silent.
func TestConnectWarnsOnlyForTheSelectedCloud(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, false)
	h := home(t)
	own, other := missingPath(t), missingPath(t)
	cloudsYAML(t, ks.URL, "    cacert: "+own+"\n    profile: pub\n")
	f := os.Getenv("OS_CLIENT_CONFIG_FILE")
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	extra := "  d:\n    auth:\n      auth_url: http://unused/v3\n    cacert: " + other + "\n"
	if err := os.WriteFile(f, append(b, extra...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h, "secure.yaml"), []byte("clouds:\n  d:\n    cacert: "+other+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h, "clouds-public.yaml"), []byte("public-clouds:\n  pub: {}\n  unrelated:\n    cacert: "+other+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(h)
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err != nil {
		t.Fatal(err)
	}
	if want := "console: warning: cacert " + own + " not found; ignoring it\n"; w.String() != want {
		t.Fatalf("warning = %q, want exactly %q", w.String(), want)
	}
}

// With no missing cacert on the selected cloud, a missing one elsewhere in the
// files must print nothing at all.
func TestConnectNoWarningWhenOnlyAnotherCloudHasAMissingCACert(t *testing.T) {
	clearOS(t)
	ks := fakeCloud(t, false)
	cloudsYAML(t, ks.URL, "")
	f := os.Getenv("OS_CLIENT_CONFIG_FILE")
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, append(b, "  d:\n    cacert: "+missingPath(t)+"\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err != nil {
		t.Fatal(err)
	}
	if w.Len() != 0 {
		t.Fatalf("warning for an unselected cloud: %q", w.String())
	}
}

// End to end: a cacert given as ~/ca.pem, existing under the (seamed) home
// directory, is used against a TLS server that only it can verify. gophercloud
// would expand "~" through os/user (internal/util.go:90-102), which may name
// another home than the one tested for existence; the wrapper therefore hands
// it the expanded path.
func TestConnectUsesATildeCACert(t *testing.T) {
	clearOS(t)
	h := home(t)
	ks := fakeCloud(t, true)
	b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ks.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(h, "ca.pem"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	cloudsYAML(t, ks.URL, "    cacert: ~/ca.pem\n")
	var w bytes.Buffer
	if _, err := connect(context.Background(), "c", &w); err != nil {
		t.Fatalf("a ~ cacert was not used: %v", err)
	}
	if w.Len() != 0 {
		t.Fatalf("unexpected warning %q", w.String())
	}
}
