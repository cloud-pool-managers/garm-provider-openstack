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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
)

// tokenRE is the escape grammar of Sanitize written out again, so that the cut
// tests do not judge tokenLen with tokenLen: an escape is a backslash and one
// of \, n, r, xNN, uNNNN, UNNNNNNNN; anything else is one rune. (A bare
// backslash can never be produced, and matches as a rune the test rejects.)
var tokenRE = regexp.MustCompile(`(?s)\\(?:\\|n|r|x[0-9a-f]{2}|u[0-9a-f]{4}|U[0-9a-f]{8})|.`)

// boundaries returns the offsets at which a token of s starts, and len(s).
func boundaries(t *testing.T, s string) map[int]bool {
	t.Helper()
	m := map[int]bool{len(s): true}
	for _, loc := range tokenRE.FindAllStringIndex(s, -1) {
		if s[loc[0]:loc[1]] == `\` {
			t.Fatalf("bare backslash at %d in %q", loc[0], s)
		}
		m[loc[0]] = true
	}
	return m
}

// A cut of Tail's byte cap never lands inside one of our escapes: a doubled
// backslash must not lose its first byte and leave `\u202e` looking real.
func TestTailNeverSplitsAnEscape(t *testing.T) {
	// Every escape kind: \\ \xNN \uNNNN \UNNNNNNNN (U+E0001 is a non-BMP
	// non-printable rune).
	s := Sanitize(`\u202eEVIL` + strings.Repeat("a\u202e\U0001f600\x01\\\U000e0001", 40))
	for _, kind := range []string{`\\`, `\x01`, `\u202e`, `\U000e0001`} {
		if !strings.Contains(s, kind) {
			t.Fatalf("input lacks the escape %s", kind)
		}
	}
	b := boundaries(t, s)
	for max := 1; max < len(s); max++ {
		got := strings.TrimSuffix(Tail(s, 10, max), "\n")
		if !b[len(s)-len(got)] || !strings.HasSuffix(s, got) {
			t.Fatalf("max=%d: %q starts inside a token", max, got)
		}
		// And it keeps as much as fits: the longest suffix of at most max bytes
		// that starts on a token boundary (s has no line feed). Cutting one
		// token too many, as `i <= from` does, fails here, not by a panic.
		want := len(s)
		for off := range b {
			if len(s)-off <= max && off < want {
				want = off
			}
		}
		if len(got) != len(s)-want {
			t.Fatalf("max=%d: kept %d bytes, the longest token-aligned suffix is %d", max, len(got), len(s)-want)
		}
	}
	// The mutant that took \x for 5 bytes let this return a forged \u202eEVIL.
	forged := Sanitize("\x01" + `\u202eEVIL`)
	if got := Tail(forged, 10, 10); got != "u202eEVIL\n" {
		t.Fatalf("Tail = %q, want the text after the doubled backslash", got)
	}
	// A negative bound counts as zero instead of panicking.
	for _, c := range [][2]int{{-1, 10}, {10, -1}, {-5, -5}} {
		if got := Tail("a\nb\n", c[0], c[1]); got != "\n" && got != "" {
			t.Fatalf("Tail(lines=%d, max=%d) = %q", c[0], c[1], got)
		}
	}
	for max := 1; max <= len(forged); max++ {
		got := strings.TrimSuffix(Tail(forged, 10, max), "\n")
		if !boundaries(t, forged)[len(forged)-len(got)] {
			t.Fatalf("max=%d: %q starts inside a token", max, got)
		}
	}
	// The case of the review: a 256 KiB line starting with a literal \u202eEVIL.
	big := Sanitize(`\u202eEVIL` + strings.Repeat("a", MaxBytes))
	got := Tail(big, 1, len(big)-1)
	if strings.HasPrefix(got, `\`) || !strings.Contains(got, "u202eEVIL") {
		t.Fatalf("starts with %q", got[:12])
	}
}

// ErrorText's cut is on a token boundary too.
func TestErrorTextNeverSplitsAnEscape(t *testing.T) {
	for pad := MaxErrorBytes - 60; pad <= MaxErrorBytes; pad++ {
		// \r and \n (2 bytes), \x01, \u202e, \U000e0001 and \\ all sit at the cut.
		msg := strings.Repeat("a", pad) + "\u202e\U0001f600\x01\\\U000e0001\r\n\r\n\r\nz\r\n"
		full := strings.ReplaceAll(sanitize(msg, true), "\n", `\n`)
		got := strings.TrimSuffix(ErrorText(errors.New(msg)), "...[truncated]")
		if !strings.Contains(full, `\r`) || !strings.Contains(full, `\n`) {
			t.Fatalf("no \\r or \\n escape in %q", full)
		}
		if !strings.HasPrefix(full, got) || !boundaries(t, full)[len(got)] || len(got) > MaxErrorBytes {
			t.Fatalf("pad=%d: cut %q splits a token", pad, got[max(0, len(got)-12):])
		}
	}
}

// The check after ShowConsoleOutput: the lookup succeeds, the console call
// fails with a huge error body that gophercloud would swallow.
func TestOverflowOfTheConsoleCallOnAnErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, getBody)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, strings.Repeat("e", 8<<20))
	}))
	defer srv.Close()
	cl := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{HTTPClient: *srv.Client()},
		Endpoint:       srv.URL + "/",
	}
	var out bytes.Buffer
	err := Run(context.Background(), cl, idA, 5, &out)
	if !errors.Is(err, ErrResponseTooLarge) || out.Len() != 0 {
		t.Fatalf("err=%v out=%d", err, out.Len())
	}
}

func TestSanitizeEscapesBackslashLookalikes(t *testing.T) {
	for in, want := range map[string]string{
		"\uff3c": `\uff3c`, "\u2216": `\u2216`, "\u29f5": `\u29f5`, "\u29f9": `\u29f9`, "\ufe68": `\ufe68`,
		"\u27cd": `\u27cd`, "\U0001d20f": `\U0001d20f`, "\U0001d23b": `\U0001d23b`, "\u31d4": `\u31d4`,
		"\u4e36": `\u4e36`, "\u2f02": `\u2f02`, "\u2572": `\u2572`, "\u244a": `\u244a`, "\u2cf9": `\u2cf9`,
		"\U0001f67d": `\U0001f67d`, "a\u20e5": `a\u20e5`,
		"\u27c8": `\u27c8`, "\u29f7": `\u29f7`, "\u3035": `\u3035`,
		"\\\u0338": `\\\u0338`, "\\\u20dd": `\\\u20dd`, "\u0335\u0336\u0337": `\u0335\u0336\u0337`,
		"\u20d2\u20d3": `\u20d2\u20d3`,
		// Rule (b): a combining mark right after one of our escapes is escaped.
		"\\\u0301": `\\\u0301`, "\x01\u0300": `\x01\u0300`, "\u202e\u0301": `\u202e\u0301`,
		"\\\u0301\u0302": `\\\u0301\u0302`, "\\a\u0301": "\\\\a\u0301",
		"a\u20e0": `a\u20e0`, "a\u20eb": `a\u20eb`, "a\u0334": `a\u0334`, "a\u1abe": `a\u1abe`,
	} {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}
