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
	"strings"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
)

// boundaries returns the offsets at which a token of s starts, and len(s).
func boundaries(s string) map[int]bool {
	m := map[int]bool{}
	for i := 0; i < len(s); i += tokenLen(s, i) {
		m[i] = true
	}
	m[len(s)] = true
	return m
}

// A cut of Tail's byte cap never lands inside one of our escapes: a doubled
// backslash must not lose its first byte and leave `\u202e` looking real.
func TestTailNeverSplitsAnEscape(t *testing.T) {
	s := Sanitize(`\u202eEVIL` + strings.Repeat("a\u202e\U0001f600\x01\\", 40))
	b := boundaries(s)
	for max := 1; max < len(s); max++ {
		got := strings.TrimSuffix(Tail(s, 10, max), "\n")
		if !b[len(s)-len(got)] || !strings.HasSuffix(s, got) {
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
	for pad := MaxErrorBytes - 12; pad <= MaxErrorBytes; pad++ {
		msg := strings.Repeat("a", pad) + "\u202e\U0001f600\x01\\\nz"
		full := strings.ReplaceAll(sanitize(msg, true), "\n", `\n`)
		got := strings.TrimSuffix(ErrorText(errors.New(msg)), "...[truncated]")
		if !strings.HasPrefix(full, got) || !boundaries(full)[len(got)] || len(got) > MaxErrorBytes {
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
	} {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}
