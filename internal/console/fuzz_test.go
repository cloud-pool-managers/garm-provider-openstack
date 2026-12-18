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
	"errors"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// FuzzSanitize asserts what a terminal can rely on: nothing in the output can
// move the cursor, set a title or reorder text, and no line of the input is
// lost. The corpus is committed under testdata/fuzz/FuzzSanitize.
func FuzzSanitize(f *testing.F) {
	for _, s := range []string{
		"", "plain\nlog\n", "a\x1b[31mred\x1b[0m", "a\x1b]0;t\x07b", "a\x1bPsecret\nline2\n",
		"a\x1b\nb", "a\x1b", "\x1b[", "\x1b]", "\r\n\r", "\x00\x07\x08\x7f", "a\u009bb",
		"a" + string(rune(0x202e)) + "b" + string(rune(0x2066)) + "c" + string(rune(0x200b)) + "d",
		"\xff\xfe", "\x1b(\n\x1b\x01\x1b\x7f",
		"a\u2028b\u2029c", `a\u202eb`, `\`, "\uff3c\u2216\u29f5\u29f9\ufe68", "\u00a0\u3164\uffa0\ue000\U0010ffff", "a\U000e0041b\U0001d173c", "[unterminated escape 00]\x1b]x",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out := Sanitize(in)
		if !utf8.ValidString(out) {
			t.Fatalf("invalid UTF-8 for %q: %q", in, out)
		}
		for _, r := range out {
			switch {
			case r == '\n' || r == '\t':
			case r == utf8.RuneError:
			case !unicode.IsPrint(r), isFiller(r), isBackslashLookalike(r):
				t.Fatalf("non-printable character %U for %q: %q", r, in, out)
			}
		}
		// Every backslash starts a well-formed escape: \\, \xNN, \uNNNN or
		// \UNNNNNNNN, so guest text cannot imitate one.
		for i := 0; i < len(out); i++ {
			if out[i] != '\\' {
				continue
			}
			n := 0
			switch {
			case i+1 < len(out) && out[i+1] == '\\':
				i++
				continue
			case i+1 < len(out) && out[i+1] == 'x':
				n = 2
			case i+1 < len(out) && out[i+1] == 'u':
				n = 4
			case i+1 < len(out) && out[i+1] == 'U':
				n = 8
			default:
				t.Fatalf("stray backslash at %d for %q: %q", i, in, out)
			}
			if i+2+n > len(out) || strings.Trim(out[i+2:i+2+n], "0123456789abcdef") != "" {
				t.Fatalf("malformed escape at %d for %q: %q", i, in, out)
			}
			i += 1 + n
		}
		if strings.Count(out, "\n") < strings.Count(in, "\n") {
			t.Fatalf("a line feed was lost: %q -> %q", in, out)
		}
	})
}

func TestErrorTextSanitisesAndCaps(t *testing.T) {
	got := ErrorText(errors.New("boom \x1b]0;pwn\x07 \x1b[2J body"))
	if strings.ContainsRune(got, 0x1b) || strings.ContainsRune(got, 7) || !strings.HasPrefix(got, "boom") {
		t.Errorf("not sanitised: %q", got)
	}
	long := ErrorText(errors.New(strings.Repeat("é", MaxErrorBytes)))
	if !utf8.ValidString(long) || !strings.HasSuffix(long, "...[truncated]") || len(long) > MaxErrorBytes+len("...[truncated]") {
		t.Errorf("not capped: %d bytes", len(long))
	}
	if got := ErrorText(errors.New("short")); got != "short" {
		t.Errorf("short text changed: %q", got)
	}
}
