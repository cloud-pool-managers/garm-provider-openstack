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
	"os"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// oracleBackslash is the fuzz oracle's own copy of the look-alikes, written
// out from confusables.txt (UTS #39 Version 18.0.0, 2026-08-06): sources whose
// skeleton starts with U+005C, plus U+1F67D, U+29F7 and U+3035. It does not
// share code with the implementation, so a character dropped there fails here.
var oracleBackslash = map[rune]bool{
	0x2216: true, 0x29F5: true, 0x29F9: true, 0xFE68: true, 0xFF3C: true,
	0x27CD: true, 0x1D20F: true, 0x1D23B: true, 0x31D4: true, 0x4E36: true,
	0x2F02: true, 0x2572: true, 0x244A: true, 0x2CF9: true, 0x1F67D: true,
	0x27C8: true, 0x29F7: true, 0x3035: true,
}

// oracleEnclosing is every code point of general category Me in
// UnicodeData.txt (Unicode 18.0.0), written out: it does not depend on the
// Unicode version of the Go toolchain either.
var oracleEnclosing = map[rune]bool{
	0x0488: true, 0x0489: true, 0x1ABE: true, 0x20DD: true, 0x20DE: true,
	0x20DF: true, 0x20E0: true, 0x20E2: true, 0x20E3: true, 0x20E4: true,
	0xA670: true, 0xA671: true, 0xA672: true,
}

// oracleOverlay is read from the committed copy of the lines of
// UnicodeData.txt of the marks that draw over the previous character (combining
// class 1, or a mark whose name says OVERLAY), not from overlayRunes. Every
// line must qualify, so a stray line in the extract fails loudly.
var oracleOverlay = func() map[rune]bool {
	b, err := os.ReadFile("testdata/UnicodeData-overlay.txt")
	if err != nil {
		panic(err)
	}
	m := map[rune]bool{}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Split(l, ";")
		cp, err := strconv.ParseUint(f[0], 16, 32)
		if err != nil || (f[3] != "1" && !(strings.HasPrefix(f[2], "M") && strings.Contains(f[1], "OVERLAY"))) {
			panic("bad line " + l)
		}
		m[rune(cp)] = true
	}
	return m
}()

// oracleFiller is the oracle's own list of letters that print as blanks.
var oracleFiller = map[rune]bool{0x115F: true, 0x1160: true, 0x3164: true, 0xFFA0: true}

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
		"a\u20e0b\u20ebc", "\\\u0301", "\x01\u0301", "a\u0334\u1abe",
		"a\U00010efcb", "a\n\u0301", "\\\u0903\u0301",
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
			case !unicode.IsPrint(r):
				t.Fatalf("non-printable character %U for %q: %q", r, in, out)
			case oracleFiller[r]:
				t.Fatalf("blank-looking filler %U left for %q: %q", r, in, out)
			case oracleBackslash[r]:
				t.Fatalf("backslash look-alike %U left for %q: %q", r, in, out)
			case oracleEnclosing[r], oracleOverlay[r]:
				t.Fatalf("enclosing or overlay mark %U left for %q: %q", r, in, out)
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
