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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gophercloud/gophercloud/v2"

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

// logger records writes to two streams in one order.
type logger struct {
	log *[]string
	tag string
}

func (l logger) Write(p []byte) (int, error) {
	*l.log = append(*l.log, l.tag+":"+string(p))
	return len(p), nil
}

// run announces on stderr before the output and again after its last line, so
// a forged announce in the guest's text is never the last word.
func TestRunAnnouncesBeforeAndAfterTheOutput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, `{"server":{"id":"`+id+`","name":"n"}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"output":"boot ok\n"}`)
	}))
	defer srv.Close()
	c := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{HTTPClient: *srv.Client()},
		Endpoint:       srv.URL + "/",
	}
	var log []string
	if err := run(context.Background(), c, id, 5, logger{&log, "out"}, logger{&log, "err"}); err != nil {
		t.Fatal(err)
	}
	ann := "err:console: a genuine marker in the output reads " + fmt.Sprintf("%q", console.UnterminatedMarker) + "\n"
	want := []string{ann, "out:boot ok\n", ann}
	if strings.Join(log, "|") != strings.Join(want, "|") {
		t.Fatalf("writes = %q, want %q", log, want)
	}
}

const id = "11111111-1111-4111-8111-111111111111"

func TestAnnounceNamesTheMarker(t *testing.T) {
	var w bytes.Buffer
	announce(&w)
	if !strings.Contains(w.String(), console.UnterminatedMarker) || !strings.HasSuffix(w.String(), "\n") {
		t.Fatalf("got %q", w.String())
	}
}
