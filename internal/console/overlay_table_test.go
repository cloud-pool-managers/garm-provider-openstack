/*
Copyright 2026 Cloud Pool Managers.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package console

import (
	"errors"
	"slices"
	"testing"
	"unicode"
)

// TestOverlayTableMatchesCommittedUnicodeData detects drift: overlayRunes must
// be exactly the ccc=1 lines of the committed UnicodeData extract.
func TestOverlayTableMatchesCommittedUnicodeData(t *testing.T) {
	want := make([]rune, 0, len(oracleOverlay))
	for r := range oracleOverlay {
		want = append(want, r)
	}
	slices.Sort(want)
	if !slices.Equal(want, overlayRunes[:]) {
		t.Fatalf("overlayRunes drifted from testdata/UnicodeData-overlay.txt: got %U want %U", overlayRunes[:], want)
	}
	if len(want) == 0 {
		t.Fatal("empty overlay oracle")
	}
}

func TestEveryEnclosingAndOverlayMarkIsEscaped(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !unicode.Is(unicode.Me, r) && !oracleOverlay[r] {
			continue
		}
		if got := Sanitize("a" + string(r)); got == "a"+string(r) {
			t.Errorf("%U left raw: %q", r, got)
		}
	}
	for r := range oracleEnclosing {
		if got := Sanitize("a" + string(r)); got == "a"+string(r) {
			t.Errorf("enclosing %U left raw: %q", r, got)
		}
	}
}

func TestSpacingMarksAndChainsAfterEscape(t *testing.T) {
	for in, want := range map[string]string{
		"\\\u0903":        `\\\u0903`,
		"\\\u0903\u0301":  `\\\u0903\u0301`,
		"\\\u0903\u0301a": `\\\u0903\u0301a`,
		"\\\u0903a\u0301": "\\\\\\u0903a\u0301",
		"a\u0903":         "a\u0903",
		"\x01\u0903":      `\x01\u0903`,
	} {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Sanitize("a\U00010efc"); got != `a\U00010efc` {
		t.Errorf("U+10EFC after a letter: %q", got)
	}
}

func TestErrorTextEscapesMarkAfterNewline(t *testing.T) {
	for in, want := range map[string]string{
		"a\n\u0301":      `a\n\u0301`,
		"a\n\u0903":      `a\n\u0903`,
		"a\n\r\u0301":    `a\n\r\u0301`,
		"a\nb\u0301":     "a\\nb\u0301",
		"line\n":         `line\n`,
		"\n\u0301\u0302": `\n\u0301\u0302`,
	} {
		if got := ErrorText(errors.New(in)); got != want {
			t.Errorf("ErrorText(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Sanitize("a\n\u0301"); got != "a\n\u0301" {
		t.Errorf("Sanitize keeps the newline: %q", got)
	}
}

func TestMarkAfterEscapeIsEscaped(t *testing.T) {
	for in, want := range map[string]string{
		"e\u0301":        "e\u0301",
		"\\\u0301":       `\\\u0301`,
		"\x01\u0301":     `\x01\u0301`,
		"\x01a\u0301":    `\x01a` + "\u0301",
		"\u202e\u0301":   `\u202e\u0301`,
		"\\\u0301\u0302": `\\\u0301\u0302`,
	} {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
	if got := sanitize("\r\u0301", true); got != `\r\u0301` {
		t.Errorf("after \\r as text: %q", got)
	}
}
