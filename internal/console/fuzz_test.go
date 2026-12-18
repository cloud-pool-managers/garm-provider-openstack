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
	"math"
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
		checkOutput(t, in, Sanitize(in), false)
		// ErrorText's mode (crAsText): LF and CR are shown as the text \n, \r.
		checkOutput(t, in, sanitize(in, true), true)
		et := ErrorText(errors.New(in))
		if !utf8.ValidString(et) || strings.ContainsAny(et, "\n\r") || len(et) > MaxErrorBytes+len("...[truncated]") {
			t.Fatalf("ErrorText is not one short valid line for %q: %q", in, et)
		}
		// The cut may drop line feeds, so the output is its own "input".
		checkOutput(t, et, et, true)
	})
}

// FuzzTail asserts what Tail promises, on Sanitize output (the byte bound, a
// start on a token boundary that is not an orphaned mark, every rule of
// checkOutput) and on raw text (the model, and valid UTF-8 in gives valid
// UTF-8 out). The corpus is committed under testdata/fuzz/FuzzTail.
func FuzzTail(f *testing.F) {
	for _, s := range []string{
		"", "abc", "a\nb\nc\n", "xyz\u0301\u0302abc", "xyz\u0903abc", "xyz\u20ddabc",
		"ab\n\u0301c", "x\\\u0301yz", "\xff\u0301a", "a\\\u202eb\x01c\U000e0001d\u0301e", "q\\\\\\\\r\u202e\u202eAB", "a\t\u0301b\u0301", "\u0301\u0302\u0303",
		// not Sanitize output: one-line \n and \r escapes, truncated escapes
		`ab\ncd\re\x4`, `zz\U0001`, `q\u00`, `x\`, `\n\u0301\r\u0301z`,
		// a malformed escape before a multi-byte character
		"\\xa\u00e9bbb", "\\u1\u20acz", "\\U\U0001f600ab",
	} {
		for _, b := range []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 100, math.MaxInt, math.MinInt} {
			f.Add(s, 2, b)
		}
		// A negative line count counts as zero (testing.F.Add seeds).
		for _, l := range []int{-1, math.MinInt} {
			f.Add(s, l, 100)
			f.Add(s, l, 0)
		}
	}
	f.Fuzz(func(t *testing.T, in string, lines, maxBytes int) {
		san := Sanitize(in)
		got := Tail(san, lines, maxBytes)
		if !utf8.ValidString(got) {
			t.Fatalf("invalid UTF-8 for %q: %q", san, got)
		}
		// got is the kept text plus one newline; compare without adding to
		// maxBytes, which would wrap at math.MaxInt (Go spec, "Integer overflow").
		if len(got)-1 > max(maxBytes, 0) {
			t.Fatalf("%d bytes exceed the bound %d for %q: %q", len(got), maxBytes, san, got)
		}
		checkOutput(t, got, got, false)
		checkTailModel(t, san, lines, maxBytes, got)
		// Tail is also exported for text that did not come from Sanitize:
		// the model, with its \n and \r escapes and the truncated-escape
		// clamp and the rune-boundary rule, holds for any input.
		raw := Tail(in, lines, maxBytes)
		checkTailModel(t, in, lines, maxBytes, raw)
		// Independent of the model's tokeniser: valid UTF-8 in, valid UTF-8 out.
		if utf8.ValidString(in) && !utf8.ValidString(raw) {
			t.Fatalf("valid UTF-8 %q, maxBytes %d, became invalid %q", in, maxBytes, raw)
		}
	})
}

func isMark(r rune) bool { return unicode.In(r, unicode.Mn, unicode.Mc, unicode.Me) }

// checkTailModel states Tail's contract on a text (Sanitize output or not) without reusing its
// code. Let L be the last lines lines, and from = len(L) - maxBytes the raw cut
// (when L is longer than maxBytes). The kept text starts at at, and:
//   - at is a token boundary of the cut line (tokens: our escapes \\ \xNN
//     \uNNNN \UNNNNNNNN, plus \n and \r of the one-line mode, an escape cut
//     short by the end of the text running to that end, or one rune), never
//     inside an escape. It holds for any text, Sanitize output or not;
//   - at >= from (the bound), and the first token boundary b >= from is
//     where it starts, except that raw marks from b on are dropped, nothing
//     else (this also makes the tail maximal: no byte that fits is lost);
//   - marks are dropped only when the cut removed something of the line (b is
//     after the line start), and the text then does not start on a mark.
func checkTailModel(t *testing.T, san string, lines, maxBytes int, got string) {
	t.Helper()
	full := strings.TrimRight(san, "\n")
	if full == "" {
		if got != "" {
			t.Fatalf("empty text gave %q", got)
		}
		return
	}
	parts := strings.Split(full, "\n")
	if n := max(lines, 0); len(parts) > n {
		parts = parts[len(parts)-n:]
	}
	text := strings.Join(parts, "\n")
	mb := max(maxBytes, 0)
	body := strings.TrimSuffix(got, "\n")
	if !strings.HasSuffix(text, body) || got == body {
		t.Fatalf("not a suffix of the kept lines for %q: %q", san, got)
	}
	if len(text) <= mb {
		if body != text {
			t.Fatalf("nothing to cut, but %q became %q", text, got)
		}
		return
	}
	from := len(text) - mb
	ls := strings.LastIndexByte(text[:from], '\n') + 1
	// token boundaries of the line holding the cut, as offsets of text
	starts := map[int]bool{len(text): true}
	for i := ls; i < len(text); {
		starts[i] = true
		n := 1
		if text[i] == '\\' && i+1 < len(text) {
			switch text[i+1] {
			case '\\', 'n', 'r':
				n = 2
			case 'x':
				n = 4
			case 'u':
				n = 6
			case 'U':
				n = 10
			}
			// a malformed escape never ends inside a rune: it runs on to the
			// next rune boundary (a token past the end of the text just ends
			// the loop)
			for i+n < len(text) && !utf8.RuneStart(text[i+n]) {
				n++
			}
		} else {
			_, n = utf8.DecodeRuneInString(text[i:])
		}
		i += n
	}
	at := len(text) - len(body)
	if !starts[at] {
		t.Fatalf("starts inside a token (offset %d) for %q, maxBytes %d: %q", at, text, mb, got)
	}
	if at < from {
		t.Fatalf("keeps %d bytes, more than %d, for %q: %q", len(body), mb, text, got)
	}
	b := from
	for !starts[b] {
		b++
	}
	for i := b; i < at; {
		r, n := utf8.DecodeRuneInString(text[i:])
		if !isMark(r) {
			t.Fatalf("dropped %U that is not a mark, or kept too little, for %q, maxBytes %d: %q", r, text, mb, got)
		}
		i += n
	}
	if at > b && b == ls {
		t.Fatalf("dropped marks at a line start for %q: %q", text, got)
	}
	if at > ls && body != "" {
		if r, _ := utf8.DecodeRuneInString(body); isMark(r) {
			t.Fatalf("orphaned mark %U starts the cut for %q: %q", r, text, got)
		}
	}
}

// checkOutput is the oracle for one output of sanitize; oneLine is the
// crAsText mode.
func checkOutput(t *testing.T, in, out string, oneLine bool) {
	t.Helper()
	{
		if !utf8.ValidString(out) {
			t.Fatalf("invalid UTF-8 for %q: %q", in, out)
		}
		for _, r := range out {
			switch {
			case r == '\n' && !oneLine, r == '\t':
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
		// Rule (b): no mark follows an escape we emitted, a mark would be drawn
		// over its last character. Every escape starts with a backslash.
		lineFeeds := strings.Count(out, "\n")
		markAfter := func(end int) {
			if end >= len(out) {
				return
			}
			if r, _ := utf8.DecodeRuneInString(out[end:]); unicode.In(r, unicode.Mn, unicode.Mc, unicode.Me) {
				t.Fatalf("mark %U left raw after an escape for %q: %q", r, in, out)
			}
		}
		for i := 0; i < len(out); i++ {
			if out[i] != '\\' {
				continue
			}
			n := 0
			switch {
			case i+1 < len(out) && out[i+1] == '\\':
				i++
				markAfter(i + 1)
				continue
			case oneLine && i+1 < len(out) && (out[i+1] == 'n' || out[i+1] == 'r'):
				if out[i+1] == 'n' {
					lineFeeds++
				}
				i++
				markAfter(i + 1)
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
			markAfter(i + 1)
		}
		if lineFeeds < strings.Count(in, "\n") {
			t.Fatalf("a line feed was lost: %q -> %q", in, out)
		}
	}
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
