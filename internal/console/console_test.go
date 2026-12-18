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

package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
)

type fakeNova struct {
	mu      sync.Mutex
	servers map[string]string // id -> name
	log     string
	reqs    []string
	actions []string // raw bodies of POST .../action

	filters []string // name filters received by the list

	failList   bool // answer the list with a 500
	badList    bool // answer the list with a body that does not decode
	failAction bool // answer the console action with a 500
}

func (f *fakeNova) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, r.Method+" "+r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/servers/detail" && f.failList:
		http.Error(w, `{"computeFault":{"message":"boom","code":500}}`, http.StatusInternalServerError)
	case r.Method == http.MethodGet && r.URL.Path == "/servers/detail" && f.badList:
		_, _ = io.WriteString(w, `{"servers":[{"id":5,"name":"s"}]}`)
	case r.Method == http.MethodPost && f.failAction:
		http.Error(w, `{"computeFault":{"message":"boom","code":500}}`, http.StatusInternalServerError)
	case r.Method == http.MethodGet && r.URL.Path == "/servers/detail":
		// Like Nova, the name filter is a regexp matching anywhere; a fake
		// that ignored the anchors would hide a substring match.
		list := []map[string]any{}
		filter := r.URL.Query().Get("name")
		f.filters = append(f.filters, filter)
		re, err := regexp.Compile(filter)
		if err != nil {
			http.Error(w, "bad filter", http.StatusBadRequest)
			return
		}
		for id, name := range f.servers {
			if re.MatchString(name) {
				list = append(list, map[string]any{"id": id, "name": name})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"servers": list})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/servers/"):
		id := strings.TrimPrefix(r.URL.Path, "/servers/")
		name, ok := f.servers[id]
		if !ok {
			http.Error(w, `{"itemNotFound":{"message":"x","code":404}}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"server": map[string]any{"id": id, "name": name}})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/action"):
		b, _ := io.ReadAll(r.Body)
		f.actions = append(f.actions, string(b))
		_ = json.NewEncoder(w).Encode(map[string]any{"output": f.log})
	default:
		http.Error(w, "unexpected", http.StatusTeapot)
	}
}

func newFake(t *testing.T, servers map[string]string, log string) (*fakeNova, *gophercloud.ServiceClient) {
	t.Helper()
	f := &fakeNova{servers: servers, log: log}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{HTTPClient: *srv.Client()},
		Endpoint:       srv.URL + "/",
	}
	return f, c
}

const (
	idA = "11111111-1111-4111-8111-111111111111"
	idB = "22222222-2222-4222-8222-222222222222"
)

func TestResolve(t *testing.T) {
	f, c := newFake(t, map[string]string{idA: "garm-win-a", idB: "garm-win-ab"}, "")
	ctx := context.Background()

	if id, err := Resolve(ctx, c, "garm-win-a"); err != nil || id != idA {
		t.Fatalf("exact name among a longer one: id=%q err=%v", id, err)
	}
	if _, err := Resolve(ctx, c, "absent"); err == nil || !strings.Contains(err.Error(), "no server") {
		t.Fatalf("0 matches: err=%v", err)
	}
	if id, err := Resolve(ctx, c, idB); err != nil || id != idB {
		t.Fatalf("by id: id=%q err=%v", id, err)
	}
	if _, err := Resolve(ctx, c, "33333333-3333-4333-8333-333333333333"); err == nil {
		t.Fatal("unknown id accepted")
	}
	for _, r := range f.reqs {
		if !strings.HasPrefix(r, "GET ") {
			t.Fatalf("resolution sent %q", r)
		}
	}

	_, c2 := newFake(t, map[string]string{idA: "dup", idB: "dup"}, "")
	_, err := Resolve(ctx, c2, "dup")
	if err == nil || !strings.Contains(err.Error(), "2 servers") || !strings.Contains(err.Error(), idA) {
		t.Fatalf("many matches: err=%v", err)
	}
}

func TestRunPrintsTailAndOnlyShowsConsole(t *testing.T) {
	f, c := newFake(t, map[string]string{idA: "garm-win-a"}, "l1\nl2\nl3\nl4\n")
	var out bytes.Buffer
	if err := Run(context.Background(), c, "garm-win-a", 2, &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "l3\nl4\n" {
		t.Fatalf("out=%q", out.String())
	}
	if len(f.actions) != 1 {
		t.Fatalf("actions=%v", f.actions)
	}
	var body map[string]map[string]any
	if err := json.Unmarshal([]byte(f.actions[0]), &body); err != nil {
		t.Fatal(err)
	}
	got, ok := body["os-getConsoleOutput"]
	if !ok || len(body) != 1 || got["length"] != float64(2) {
		t.Fatalf("action body %s", f.actions[0])
	}
	for _, r := range f.reqs {
		if r != "GET /servers/detail" && r != "POST /servers/"+idA+"/action" {
			t.Fatalf("unexpected request %q", r)
		}
	}
}

func TestRunEmptyLog(t *testing.T) {
	_, c := newFake(t, map[string]string{idA: "s"}, "")
	var out bytes.Buffer
	if err := Run(context.Background(), c, "s", 5, &out); err != nil || !strings.Contains(out.String(), "empty") {
		t.Fatalf("out=%q err=%v", out.String(), err)
	}
}

func TestBoundsAndNameRefusedBeforeAnyRequest(t *testing.T) {
	f, c := newFake(t, map[string]string{idA: "s"}, "x")
	ctx := context.Background()
	for _, n := range []int{0, -1, MaxLines + 1} {
		if err := Run(ctx, c, "s", n, io.Discard); err == nil {
			t.Errorf("lines=%d accepted", n)
		}
	}
	for _, name := range []string{"", "a b", "a;b", "a\nb", "a/b", "a$", "^a", "é", strings.Repeat("a", MaxNameLen+1)} {
		if err := Run(ctx, c, name, 10, io.Discard); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	if len(f.reqs) != 0 {
		t.Fatalf("requests sent for refused input: %v", f.reqs)
	}
	for _, n := range []int{1, DefaultLines, MaxLines} {
		if err := ValidateLines(n); err != nil {
			t.Errorf("lines=%d refused: %v", n, err)
		}
	}
	if err := ValidateName(strings.Repeat("a", MaxNameLen)); err != nil {
		t.Error(err)
	}
}

func TestSanitize(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain", "boot ok\n\tx", "boot ok\n\tx"},
		{"crlf", "a\r\nb\rc", "a\nbc"},
		{"sgr", "\x1b[31mred\x1b[0m", "red"},
		{"csi with params", "a\x1b[2J\x1b[1;1Hb\x1b[?25l", "ab"},
		{"osc bel", "a\x1b]0;evil title\x07b", "ab"},
		{"osc st", "a\x1b]52;c;ZGF0YQ==\x1b\\b", "ab"},
		{"dcs unterminated at LF keeps later lines", "a\x1bPsecret\nline2\nline3\n", "a" + UnterminatedMarker + "\nline2\nline3\n"},
		{"osc unterminated at LF keeps later lines", "a\x1b]0;title\nline2\n", "a" + UnterminatedMarker + "\nline2\n"},
		{"apc unterminated at EOF", "a\x1b_secret", "a" + UnterminatedMarker},
		{"sos and pm unterminated", "\x1bXx\n\x1b^y\nz", UnterminatedMarker + "\n" + UnterminatedMarker + "\nz"},
		{"string escape ends at BEL before LF", "a\x1b]0;t\x07b\nc", "ab\nc"},
		{"string escape ends at ST before LF", "a\x1bPq\x1b\\b\nc", "ab\nc"},
		{"two byte escape keeps LF", "a\x1b\nb", "a\nb"},
		{"two byte escape with intermediate keeps LF", "a\x1b(\nb", "a\nb"},
		{"two byte escape keeps other C0", "a\x1b\x01b", `a\x01b`},
		{"two byte escape keeps DEL", "a\x1b\x7fb", `a\x7fb`},
		{"two byte escape keeps UTF-8", "a\x1béb", "aéb"},
		{"zero width space", "a" + string(rune(0x200b)) + "b", `a\` + "u200bb"},
		{"isolate", "a" + string(rune(0x2066)) + "b", `a\` + "u2066b"},
		{"tag character", "a" + string(rune(0xe0041)) + "b", `a\` + "U000e0041b"},
		{"non-BMP format char is 8 digits", "a" + string(rune(0x1d173)) + "b", `a\` + "U0001d173b"},
		{"line separator", "a" + string(rune(0x2028)) + "b", `a\` + "u2028b"},
		{"paragraph separator", "a" + string(rune(0x2029)) + "b", `a\` + "u2029b"},
		{"non-BMP letter kept", "a😀b", "a😀b"},
		{"two byte", "a\x1bcb\x1b(Bc", "abc"},
		{"lone esc at end", "a\x1b", "a"},
		{"unterminated csi", "a\x1b[31", "a"},
		{"bell backspace nul del", "a\x07\x08\x00\x7fb", `a\x07\x08\x00\x7fb`},
		{"c1 csi", "a\u009b31mb", `a\u009b31mb`},
		{"bidi", "a" + string(rune(0x202e)) + "b", `a\` + "u202eb"},
		{"invalid utf8", "a\xffb", "a�b"},
		{"utf8 kept", "héllo ✓", "héllo ✓"},
	}
	for _, tc := range cases {
		got := Sanitize(tc.in)
		if got != tc.want {
			t.Errorf("%s: Sanitize(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
		for _, r := range got {
			if r != '\n' && r != '\t' && (r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)) {
				t.Errorf("%s: control %U survived", tc.name, r)
			}
		}
	}
}

func TestRunSanitisesGuestText(t *testing.T) {
	_, c := newFake(t, map[string]string{idA: "s"}, "ok\x1b]0;pwn\x07\x1b[2Jdone\n")
	var out bytes.Buffer
	if err := Run(context.Background(), c, "s", 10, &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "okdone\n" {
		t.Fatalf("out=%q", out.String())
	}
}

func TestRunUnterminatedEscapeIsNotAnEmptyLog(t *testing.T) {
	_, c := newFake(t, map[string]string{idA: "s"}, "boot\n\x1bPnever closed\nlast line\n")
	var out bytes.Buffer
	if err := Run(context.Background(), c, "s", 10, &out); err != nil {
		t.Fatal(err)
	}
	if want := "boot\n" + UnterminatedMarker + "\nlast line\n"; out.String() != want {
		t.Fatalf("out=%q want %q", out.String(), want)
	}
}

func TestTail(t *testing.T) {
	if got := Tail("a\nb\nc\n", 2, 100); got != "b\nc\n" {
		t.Errorf("lines: %q", got)
	}
	if got := Tail("", 2, 100); got != "" {
		t.Errorf("empty: %q", got)
	}
	// Byte cap keeps the tail and never cuts a rune in two.
	in := strings.Repeat("é", 100)
	got := Tail(in, 10, 51)
	if len(got) > 52 || !strings.HasSuffix(got, "é\n") || strings.ContainsRune(got, '�') {
		t.Errorf("byte cap: len=%d %q", len(got), got)
	}
	big := strings.Repeat("x\n", MaxBytes)
	if got := Tail(big, MaxLines, MaxBytes); len(got) > MaxBytes+1 {
		t.Errorf("cap exceeded: %d", len(got))
	}
}

func TestValidationMessagesAndOrder(t *testing.T) {
	f, c := newFake(t, map[string]string{idA: "s"}, "x")
	ctx := context.Background()
	if err := ValidateName(""); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty name: %v", err)
	}
	for _, n := range []int{0, -1, MaxLines + 1} {
		if err := ValidateLines(n); err == nil || !strings.Contains(err.Error(), "between 1 and") {
			t.Errorf("lines=%d: %v", n, err)
		}
	}
	// Resolve checks the name itself, before any request.
	if _, err := Resolve(ctx, c, "a b"); err == nil || !strings.Contains(err.Error(), "characters") {
		t.Errorf("Resolve bad name: %v", err)
	}
	// With both wrong, Run names the server name first.
	if err := Run(ctx, c, "a b", 0, io.Discard); err == nil || !strings.Contains(err.Error(), "server name") {
		t.Errorf("Run bad name and lines: %v", err)
	}
	if err := Run(ctx, c, "s", 0, io.Discard); err == nil || !strings.Contains(err.Error(), "lines") {
		t.Errorf("Run bad lines: %v", err)
	}
	if len(f.reqs) != 0 {
		t.Fatalf("requests sent for refused input: %v", f.reqs)
	}
}

func TestServerFailuresAreReported(t *testing.T) {
	ctx := context.Background()

	f, c := newFake(t, map[string]string{idA: "s"}, "x")
	f.failList = true
	if _, err := Resolve(ctx, c, "s"); err == nil || !strings.Contains(err.Error(), "list servers") {
		t.Errorf("list 500: %v", err)
	}

	f, c = newFake(t, map[string]string{idA: "s"}, "x")
	f.badList = true
	if id, err := Resolve(ctx, c, "s"); err == nil || !strings.Contains(err.Error(), "list servers") {
		t.Errorf("undecodable list accepted, id=%q", id)
	}

	f, c = newFake(t, map[string]string{idA: "s"}, "x")
	f.failAction = true
	var out bytes.Buffer
	if err := Run(ctx, c, "s", 5, &out); err == nil || !strings.Contains(err.Error(), "console output of "+idA) || out.Len() != 0 {
		t.Errorf("action 500: err=%v out=%q", err, out.String())
	}
}

// The filter Nova receives is a regexp: it must be anchored and the dot of a
// name must not match another character. The client-side exact comparison
// would hide a missing anchor in the result, so the filter itself is asserted,
// and the fake applies it as a real regexp.
func TestNameFilterIsAnchoredAndQuoted(t *testing.T) {
	f, c := newFake(t, map[string]string{idA: "a.b", idB: "aXb"}, "")
	id, err := Resolve(context.Background(), c, "a.b")
	if err != nil || id != idA {
		t.Fatalf("id=%q err=%v", id, err)
	}
	if len(f.filters) != 1 || f.filters[0] != `^a\.b$` {
		t.Fatalf("filters=%q", f.filters)
	}
	re := regexp.MustCompile(f.filters[0])
	if re.MatchString("aXb") || re.MatchString("xa.by") {
		t.Fatalf("filter %q matches another name", f.filters[0])
	}
}

func TestRunServerErrorIsReported(t *testing.T) {
	_, c := newFake(t, map[string]string{idA: "s"}, "x")
	c.Endpoint += "nope/" // the fake answers 418 there
	if err := Run(context.Background(), c, "s", 5, io.Discard); err == nil {
		t.Fatal("error expected")
	}
}

func TestMarkerCannotBeForgedByGuest(t *testing.T) {
	// The guest wrote the marker text it saw in an earlier run (no nonce
	// match possible): it must not equal what this process prints.
	forged := "[unterminated escape 0000000000000000]"
	if UnterminatedMarker == forged || !strings.HasPrefix(UnterminatedMarker, "[unterminated escape ") {
		t.Fatalf("marker %q is guessable", UnterminatedMarker)
	}
	if got := Sanitize(forged + "\n\x1bPx\n"); !strings.HasPrefix(got, forged+"\n"+UnterminatedMarker) {
		t.Fatalf("got %q", got)
	}
}

func TestErrorTextIsOneLine(t *testing.T) {
	got := ErrorText(errors.New("a\nb\r\nc\x1b]0;t\nd"))
	if strings.ContainsAny(got, "\n\r") || !strings.HasPrefix(got, `a\nb\r\nc`) {
		t.Fatalf("not one line: %q", got)
	}
	if got := ErrorText(errors.New("x\u2028y\U0001d173")); got != `x\u2028y\U0001d173` {
		t.Fatalf("got %q", got)
	}
}

// A response above the cap is a refusal, never a partial read: both when the
// length is announced and when it is streamed (chunked) without one.
func TestResponseOverCapIsRefused(t *testing.T) {
	big := strings.Repeat("x", 4096)
	for _, chunked := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if chunked {
				w.(http.Flusher).Flush()
			}
			_, _ = io.WriteString(w, `{"output":"`+big+`"}`)
		}))
		c := &gophercloud.ServiceClient{
			ProviderClient: &gophercloud.ProviderClient{HTTPClient: *srv.Client()},
			Endpoint:       srv.URL + "/",
		}
		lim := LimitResponses(c, 1024)
		_, err := servers.ShowConsoleOutput(context.Background(), c, idA, servers.ShowConsoleOutputOpts{Length: 5}).Extract()
		srv.Close()
		if err == nil || !errors.Is(err, ErrResponseTooLarge) && !strings.Contains(err.Error(), "size limit") {
			t.Errorf("chunked=%v: err=%v", chunked, err)
		}
		if !errors.Is(lim.Err(), ErrResponseTooLarge) {
			t.Errorf("chunked=%v: Limit.Err = %v", chunked, lim.Err())
		}
	}
}

// Bomb: a body far above the cap, served as an endless stream, is refused
// after about the cap, not read whole. Run under GOMEMLIMIT in CI/local.
func TestResponseBombRefusedUnderMemLimit(t *testing.T) {
	old := debug.SetMemoryLimit(256 << 20)
	defer debug.SetMemoryLimit(old)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"output":"`)
		chunk := []byte(strings.Repeat("a", 1<<20))
		for i := 0; i < 2048; i++ { // up to 2 GiB
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	c := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{HTTPClient: *srv.Client()},
		Endpoint:       srv.URL + "/",
	}
	LimitResponses(c, MaxResponseBytes)
	_, err := servers.ShowConsoleOutput(context.Background(), c, idA, servers.ShowConsoleOutputOpts{Length: 5}).Extract()
	if err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("err=%v", err)
	}
}

// rawNova serves the fixed body for every request, with status.
func rawNova(t *testing.T, status int, body func(w io.Writer)) *gophercloud.ServiceClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		body(w)
	}))
	t.Cleanup(srv.Close)
	return &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{HTTPClient: *srv.Client()},
		Endpoint:       srv.URL + "/",
	}
}

const getBody = `{"server":{"id":"` + idA + `","name":"n"}}`

// novaByMethod answers GET /servers/<id> with a small server and every POST
// (the console action) with the given body.
func novaByMethod(t *testing.T, post func(w io.Writer)) *gophercloud.ServiceClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, getBody)
			return
		}
		post(w)
	}))
	t.Cleanup(srv.Close)
	return &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{HTTPClient: *srv.Client()},
		Endpoint:       srv.URL + "/",
	}
}

// A body of exactly MaxResponseBytes is accepted by Run; one byte more is a
// refusal, with nothing on stdout. Pads inside the JSON string field "output".
func TestRunCapAtItsCallSite(t *testing.T) {
	const prefix, suffix = `{"output":"`, `"}`
	for _, c := range []struct {
		name string
		size int
		ok   bool
	}{
		{"exactly the cap", MaxResponseBytes, true},
		{"one byte over", MaxResponseBytes + 1, false},
		{"far over", 2 * MaxResponseBytes, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The budget is cumulative: the servers.Get reply counts too.
			pad := strings.Repeat("a", c.size-len(getBody)-len(prefix)-len(suffix))
			cl := novaByMethod(t, func(w io.Writer) { _, _ = io.WriteString(w, prefix+pad+suffix) })
			var out bytes.Buffer
			// A UUID costs one small servers.Get, then the console call.
			err := Run(context.Background(), cl, idA, 5, &out)
			if c.ok {
				if err != nil || out.Len() == 0 {
					t.Fatalf("err=%v out=%d bytes", err, out.Len())
				}
				return
			}
			if !errors.Is(err, ErrResponseTooLarge) || out.Len() != 0 {
				t.Fatalf("err=%v out=%d bytes, want ErrResponseTooLarge and no output", err, out.Len())
			}
		})
	}
}

// Name resolution is capped at Run's call site too (the listing is the first call).
func TestRunCapsTheListing(t *testing.T) {
	cl := rawNova(t, 200, func(w io.Writer) { _, _ = io.WriteString(w, strings.Repeat(" ", 2*MaxResponseBytes)) })
	var out bytes.Buffer
	if err := Run(context.Background(), cl, "some-name", 5, &out); !errors.Is(err, ErrResponseTooLarge) || out.Len() != 0 {
		t.Fatalf("err=%v out=%d", err, out.Len())
	}
}

// gophercloud ignores the read error of a non-2xx body (provider_client.go,
// ReadAll in the error path): the overflow must still be an error.
func TestOverflowOnAnErrorStatusIsStillAnError(t *testing.T) {
	cl := rawNova(t, 500, func(w io.Writer) { _, _ = io.WriteString(w, strings.Repeat("e", 2*MaxResponseBytes)) })
	err := Run(context.Background(), cl, idA, 5, io.Discard)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("err=%v, want ErrResponseTooLarge", err)
	}
}

// The cap is per run, not per response: a listing and a console body that
// each fit but together do not are refused, with nothing on stdout.
func TestCapIsCumulativeAcrossResponses(t *testing.T) {
	half := MaxResponseBytes/2 + 1<<10
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"server":{"id":"`+idA+`","name":"n","x-pad":"`+strings.Repeat("x", half)+`"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"output":"`+strings.Repeat("a", half)+`"}`)
	}))
	defer srv.Close()
	cl := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{HTTPClient: *srv.Client()},
		Endpoint:       srv.URL + "/",
	}
	var out bytes.Buffer
	err := Run(context.Background(), cl, idA, 5, &out)
	if !errors.Is(err, ErrResponseTooLarge) || out.Len() != 0 {
		t.Fatalf("err=%v out=%d, want ErrResponseTooLarge and no output", err, out.Len())
	}
}

// Re-authentication refreshes the ORIGINAL ProviderClient: the limiter must
// not run on a copy, or the retry carries the stale token.
func TestReauthenticationKeepsWorkingThroughTheLimiter(t *testing.T) {
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-Auth-Token")
		tokens = append(tokens, tok)
		if tok == "stale" {
			http.Error(w, "expired", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"server":{"id":"`+idA+`","name":"n"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"output":"ok\n"}`)
	}))
	defer srv.Close()
	pc := &gophercloud.ProviderClient{HTTPClient: *srv.Client()}
	pc.SetToken("stale")
	pc.ReauthFunc = func(context.Context) error { pc.SetToken("fresh"); return nil }
	cl := &gophercloud.ServiceClient{ProviderClient: pc, Endpoint: srv.URL + "/"}
	var out bytes.Buffer
	if err := Run(context.Background(), cl, idA, 5, &out); err != nil || out.String() != "ok\n" {
		t.Fatalf("out=%q err=%v tokens=%v", out.String(), err, tokens)
	}
	if len(tokens) < 2 || tokens[0] != "stale" || tokens[1] != "fresh" {
		t.Fatalf("tokens sent = %v, want [stale fresh ...]", tokens)
	}
}

func TestSanitizeEscapesBackslashAndLookalikes(t *testing.T) {
	for in, want := range map[string]string{
		"a\u202eb":         `a\u202eb`,
		`a\u202eb`:         `a\\u202eb`,
		`\`:                `\\`,
		"\u00a0":           `\u00a0`,
		"\u3000":           `\u3000`,
		"\ue000":           `\ue000`,
		"\ufffe":           `\ufffe`,
		"\uffff":           `\uffff`,
		"\u0378":           `\u0378`,
		"\u115f\u1160":     `\u115f\u1160`,
		"\u3164\uffa0":     `\u3164\uffa0`,
		"\U000f0000":       `\U000f0000`,
		"caf\u00e9 \u4e2d": "caf\u00e9 \u4e2d",
	} {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
	if got := ErrorText(errors.New("a\nb")); got != `a\nb` {
		t.Errorf("got %q", got)
	}
	if got := ErrorText(errors.New(`a\nb`)); got != `a\\nb` {
		t.Errorf("a literal backslash-n must differ from an LF: got %q", got)
	}
}
