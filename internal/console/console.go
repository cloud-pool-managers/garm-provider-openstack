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

// Package console prints the tail of the Nova console log of one server.
//
// It is read-only: one server lookup and one os-getConsoleOutput action
// (https://docs.openstack.org/api-ref/compute/#show-console-output-os-getconsoleoutput-action),
// nothing else. The console log is written by the guest, so it is untrusted
// text: Sanitize removes every terminal escape before it is printed.
//
// A combining mark (categories Mn, Mc, Me) is escaped when it directly follows
// one of our escapes, since it would be drawn over the escape's last character.
// By design it stays raw after a raw character: after a letter it is ordinary
// text, and after a raw tab or the U+FFFD that replaces invalid UTF-8 it is
// drawn over a blank or over the replacement sign, which cannot imitate an
// escape (neither contains a backslash). Tail drops the marks it would leave
// at the start of a cut line.
package console

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
)

const (
	// DefaultLines is the number of log lines printed when none is asked for.
	DefaultLines = 200
	// MaxLines is the largest number of lines accepted.
	MaxLines = 2000
	// MaxBytes caps what is printed (the tail is kept).
	MaxBytes = 256 * 1024
	// MaxNameLen is the longest accepted server name.
	MaxNameLen = 128
	// MaxResponseBytes caps every HTTP response body read from Nova. A
	// longer body is an error, never a silent partial read.
	MaxResponseBytes = 4 * 1024 * 1024
)

// ErrResponseTooLarge is returned (wrapped) when a response body is longer
// than the cap given to LimitResponses.
var ErrResponseTooLarge = errors.New("response body exceeds the size limit")

// Limit is the budget of response bytes of one run, shared by every response
// (every page of a listing counts). It is installed by LimitResponses.
type Limit struct {
	max        int64
	used       atomic.Int64
	overflowed atomic.Bool
}

// Err is ErrResponseTooLarge once any response went over the budget, even when
// the HTTP client swallowed the read error (gophercloud ignores it on a non-2xx
// status), and nil otherwise. Check it after every call.
func (l *Limit) Err() error {
	if l.overflowed.Load() {
		return fmt.Errorf("%w (limit %d bytes for the whole run)", ErrResponseTooLarge, l.max)
	}
	return nil
}

// LimitResponses installs, on c itself and in place, a transport that refuses
// responses once their bodies together exceed max bytes: reading past the cap
// fails with ErrResponseTooLarge, and a Content-Length above what is left
// fails before any read. c is not copied, so re-authentication (which updates
// the original ProviderClient) keeps working. Calling it again on the same
// client replaces the budget instead of stacking another transport.
func LimitResponses(c *gophercloud.ServiceClient, max int64) *Limit {
	hc := &c.ProviderClient.HTTPClient
	base := hc.Transport
	if lt, ok := base.(*limitTransport); ok {
		base = lt.base
	}
	if base == nil {
		base = http.DefaultTransport
	}
	l := &Limit{max: max}
	hc.Transport = &limitTransport{base: base, lim: l}
	return l
}

type limitTransport struct {
	base http.RoundTripper
	lim  *Limit
}

func (t *limitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if left := t.lim.max - t.lim.used.Load(); resp.ContentLength > left {
		_ = resp.Body.Close()
		t.lim.overflowed.Store(true)
		return nil, fmt.Errorf("%w (%d bytes announced, %d left of %d)", ErrResponseTooLarge, resp.ContentLength, left, t.lim.max)
	}
	resp.Body = &limitBody{rc: resp.Body, lim: t.lim}
	return resp, nil
}

type limitBody struct {
	rc  io.ReadCloser
	lim *Limit
}

func (b *limitBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	left := b.lim.max - b.lim.used.Load()
	// Ask for one byte more than is left: getting it proves the overflow.
	// left < len(p) <= MaxInt64, so left+1 cannot wrap.
	if left < int64(len(p)) {
		p = p[:left+1]
	}
	n, err := b.rc.Read(p)
	if int64(n) > left {
		b.lim.overflowed.Store(true)
		b.lim.used.Store(b.lim.max)
		return 0, fmt.Errorf("%w (limit %d bytes for the whole run)", ErrResponseTooLarge, b.lim.max)
	}
	b.lim.used.Add(int64(n))
	return n, err
}

func (b *limitBody) Close() error { return b.rc.Close() }

var nameRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ValidateName refuses a server name or id that holds anything but letters,
// digits, dot, underscore and dash, or that is empty or too long.
func ValidateName(name string) error {
	if name == "" {
		return fmt.Errorf("server name is empty")
	}
	if len(name) > MaxNameLen {
		return fmt.Errorf("server name is longer than %d bytes", MaxNameLen)
	}
	if !nameRE.MatchString(name) {
		return fmt.Errorf("server name %q holds characters outside [A-Za-z0-9._-]", name)
	}
	return nil
}

// ValidateLines refuses a line count outside 1..MaxLines.
func ValidateLines(n int) error {
	if n < 1 || n > MaxLines {
		return fmt.Errorf("lines must be between 1 and %d, got %d", MaxLines, n)
	}
	return nil
}

// Resolve returns the id of the one server called name (or having that id).
// It refuses when no server or more than one matches.
func Resolve(ctx context.Context, c *gophercloud.ServiceClient, name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	if uuidRE.MatchString(name) {
		s, err := servers.Get(ctx, c, name).Extract()
		if err != nil {
			return "", fmt.Errorf("server %s: %w", name, err)
		}
		return s.ID, nil
	}
	// Nova's name filter is a regular expression matching anywhere in the
	// name: anchor it, then still compare exactly below.
	pages, err := servers.List(c, servers.ListOpts{Name: "^" + regexp.QuoteMeta(name) + "$"}).AllPages(ctx)
	if err != nil {
		return "", fmt.Errorf("list servers: %w", err)
	}
	all, err := servers.ExtractServers(pages)
	if err != nil {
		return "", fmt.Errorf("list servers: %w", err)
	}
	var ids []string
	for _, s := range all {
		if s.Name == name {
			ids = append(ids, s.ID)
		}
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("no server named %q", name)
	case 1:
		return ids[0], nil
	}
	return "", fmt.Errorf("%d servers are named %q (%s): pass the id", len(ids), name, strings.Join(ids, ", "))
}

// Run resolves name, fetches the last lines lines of its console log and
// writes them, sanitised and capped, to w.
func Run(ctx context.Context, c *gophercloud.ServiceClient, name string, lines int, w io.Writer) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if err := ValidateLines(lines); err != nil {
		return err
	}
	lim := LimitResponses(c, MaxResponseBytes)
	id, err := Resolve(ctx, c, name)
	if e := lim.Err(); e != nil {
		return e
	}
	if err != nil {
		return err
	}
	raw, err := servers.ShowConsoleOutput(ctx, c, id, servers.ShowConsoleOutputOpts{Length: lines}).Extract()
	if e := lim.Err(); e != nil {
		return e
	}
	if err != nil {
		return fmt.Errorf("console output of %s: %w", id, err)
	}
	out := Tail(Sanitize(raw), lines, MaxBytes)
	if out == "" {
		_, err = fmt.Fprintf(w, "(console log of %s is empty)\n", id)
		return err
	}
	_, err = io.WriteString(w, out)
	return err
}

// MaxErrorBytes caps an error text before it is printed.
const MaxErrorBytes = 2048

// ErrorText returns err as text safe to print: API error bodies carry
// server-controlled text, so it is sanitised and cut to MaxErrorBytes. The
// result is one line: LF and CR are shown as the two characters \n and \r.
func ErrorText(err error) string {
	s := sanitize(err.Error(), true)
	if len(s) > MaxErrorBytes {
		// Cut on a token boundary, never inside one of our escapes.
		i := 0
		for i < len(s) {
			n := tokenLen(s, i)
			if i+n > MaxErrorBytes {
				break
			}
			i += n
		}
		s = s[:i] + "...[truncated]"
	}
	return s
}

// tokenLen is the length in bytes of the output token at s[i]: one of our
// escapes (\\ \n \r \xNN \uNNNN \UNNNNNNNN, every backslash of a sanitised
// text starts one) or one UTF-8 character.
func tokenLen(s string, i int) int {
	if s[i] == '\\' && i+1 < len(s) {
		n := 1
		switch s[i+1] {
		case '\\', 'n', 'r':
			n = 2
		case 'x':
			n = 4
		case 'u':
			n = 6
		case 'U':
			n = 10
		}
		if i+n > len(s) {
			n = len(s) - i
		}
		// A malformed escape (`\xa` before a multi-byte character) must not
		// end inside a rune: stop at the next rune boundary.
		for i+n < len(s) && !utf8.RuneStart(s[i+n]) {
			n++
		}
		return n
	}
	_, n := utf8.DecodeRuneInString(s[i:])
	return n
}

// Tail keeps the last lines lines of s, then the last maxBytes bytes (cut at a
// token boundary: a whole rune, or a whole escape written by Sanitize, never
// part of one). A negative lines or maxBytes counts as zero. The result ends
// with a newline unless it is empty.
func Tail(s string, lines, maxBytes int) string {
	lines = max(lines, 0)
	maxBytes = max(maxBytes, 0)
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return ""
	}
	parts := strings.Split(s, "\n")
	if len(parts) > lines {
		parts = parts[len(parts)-lines:]
	}
	s = strings.Join(parts, "\n")
	if len(s) > maxBytes {
		// Cut on a token boundary, never inside one of our escapes: tokenise
		// the last line from its start (the lines before it are not read).
		from := len(s) - maxBytes
		lineStart := strings.LastIndexByte(s[:from], '\n') + 1
		i := lineStart
		for i < from {
			i += tokenLen(s, i)
		}
		if i > lineStart {
			// The cut removed the base character of the marks now at the start:
			// they would be drawn over whatever precedes the output, so skip
			// them (they are only decoration of a character that is gone, and
			// escaping them would need up to 10 bytes each, beyond maxBytes).
			for i < len(s) {
				r, n := utf8.DecodeRuneInString(s[i:])
				if !unicode.In(r, unicode.Mn, unicode.Mc, unicode.Me) {
					break
				}
				i += n
			}
		}
		s = s[i:]
	}
	return s + "\n"
}

// Sanitize makes guest text safe to print on a terminal. ANSI escape
// sequences (CSI, OSC, DCS/SOS/PM/APC strings, two-byte escapes) are removed
// whole; CRLF becomes LF and a lone CR is dropped; every other control
// character is shown as \xNN, and every code point that is not printable
// (unicode.IsPrint: C1, Cf such as bidirectional overrides and zero-width
// characters, Co, Cs, unassigned code points, noncharacters, U+2028 / U+2029
// and every space but U+0020, plus the Hangul fillers) as \uNNNN (up to
// U+FFFF) or \UNNNNNNNN (8 digits, above U+FFFF); invalid UTF-8 becomes
// U+FFFD. They are escaped, not removed. A backslash is doubled (\\), so a
// guest cannot write text that looks like one of these escapes. Newline and
// tab are kept.
func Sanitize(s string) string { return sanitize(s, false) }

// escapeRune renders r as an unambiguous escape: 4 hex digits after \u, or 8
// after \U (Go's rune literal forms, https://go.dev/ref/spec#Rune_literals).
func escapeRune(b *strings.Builder, r rune) {
	if r > 0xFFFF {
		fmt.Fprintf(b, "\\U%08x", r)
		return
	}
	fmt.Fprintf(b, "\\u%04x", r)
}

// sanitize is Sanitize; with crAsText a CR is shown as \r instead of dropped.
func sanitize(s string, crAsText bool) string {
	var b strings.Builder
	b.Grow(len(s))
	// afterEsc: the last thing written is one of our escapes (it contains a
	// backslash). A combining mark there would be drawn over that escape, e.g.
	// over the second backslash of \\, so it is escaped too.
	afterEsc := false
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == 0x1b:
			var unterminated bool
			i, unterminated = skipEscape(s, i)
			if unterminated {
				b.WriteString(UnterminatedMarker)
			}
			continue
		case c == '\r':
			if crAsText {
				b.WriteString(`\r`)
				afterEsc = true
			}
			i++
			continue
		case c == '\n' && crAsText:
			// Written here, not by the caller afterwards, so that the rule
			// for a mark after an escape applies to this one too.
			b.WriteString(`\n`)
			afterEsc = true
			i++
			continue
		case c == '\n' || c == '\t':
			b.WriteByte(c)
			afterEsc = false
			i++
			continue
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, "\\x%02x", c)
			afterEsc = true
			i++
			continue
		case c == '\\':
			// Escaped itself, so a guest cannot write text that looks like
			// one of our escapes: every backslash in the output starts one.
			b.WriteString(`\\`)
			afterEsc = true
			i++
			continue
		case c < utf8.RuneSelf:
			b.WriteByte(c)
			afterEsc = false
			i++
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == utf8.RuneError && n == 1:
			b.WriteRune(utf8.RuneError)
			afterEsc = false
		case !unicode.IsPrint(r) || isFiller(r) || isBackslashLookalike(r) ||
			(afterEsc && unicode.In(r, unicode.Mn, unicode.Mc, unicode.Me)):
			// Not printable: C1 and other Cc, Cf (bidi controls, zero-width,
			// tags), Co, Cs, unassigned and noncharacters, Zl/Zp (U+2028/2029),
			// and every space but U+0020 (U+00A0, U+3000...). Fillers print as
			// blanks although they are letters.
			escapeRune(&b, r)
			afterEsc = true
		default:
			b.WriteRune(r)
			afterEsc = false
		}
	}
	return b.String()
}

// isBackslashLookalike reports printable characters that look like the ASCII
// backslash: only ASCII \ may start one of our escapes, so these are escaped.
//
// The set is every source of confusables.txt (Unicode UTS #39, Version 18.0.0,
// Date 2026-08-06, https://www.unicode.org/Public/security/latest/
// confusables.txt) whose skeleton STARTS with U+005C: U+005C alone, U+005C
// U+005C (U+2CF9, U+244A) or U+005C U+1455 (U+27C8). Added by hand, absent
// from that file:
//   - U+1F67D and U+29F7 (REVERSE SOLIDUS WITH HORIZONTAL STROKE) and U+3035
//     (VERTICAL KANA REPEAT MARK LOWER HALF): they are drawn as a backslash.
//
// The combining marks that draw over the character before them are escaped as
// classes, not as a hand-picked list, since they can turn a backslash into
// another glyph or draw one (U+20E0 enclosing circle backslash, U+0338, U+20E5):
// every enclosing mark (unicode.Me: U+20DD..U+20E0, U+20E2..U+20E4, U+A670..,
// U+1ABE...) and every code point of canonical combining class 1, Overlay,
// from UnicodeData.txt (Unicode 18.0.0, https://www.unicode.org/Public/UCD/
// latest/ucd/UnicodeData.txt; overlayRunes, generated by ./gen and checked
// against the committed testdata/UnicodeData-overlay.txt, which adds the marks
// whose NAME says OVERLAY at class 0: U+10EFC). They are marks, hence
// printable.
func isBackslashLookalike(r rune) bool {
	switch r {
	case 0x244A, 0x2216, 0x2572, 0x27CD, 0x27C8, 0x29F5, 0x29F7, 0x29F9,
		0x2CF9, 0x2F02, 0x3035, 0x31D4, 0x4E36, 0xFE68, 0xFF3C, 0x1D20F,
		0x1D23B, 0x1F67D:
		return true
	}
	if unicode.Is(unicode.Me, r) {
		return true
	}
	_, found := slices.BinarySearch(overlayRunes[:], r)
	return found
}

// isFiller reports the Hangul and halfwidth Hangul fillers: letters (so
// printable) that render as blanks.
func isFiller(r rune) bool {
	return r == 0x115F || r == 0x1160 || r == 0x3164 || r == 0xFFA0
}

// Nonce is a random per-process value. The command prints it once on stderr,
// out of band, so a reader can tell the genuine marker from guest text.
var Nonce = newNonce()

// UnterminatedMarker replaces a string escape (OSC, DCS, SOS, PM, APC) that
// ends at a line feed or at the end of the text instead of BEL or ST. It
// carries Nonce, so guest text, written before the process started, cannot
// imitate it.
var UnterminatedMarker = "[unterminated escape " + Nonce + "]"

func newNonce() string {
	var n [8]byte
	if _, err := rand.Read(n[:]); err != nil {
		panic("console: no random source: " + err.Error())
	}
	return hex.EncodeToString(n[:])
}

// skipEscape returns the index after the escape sequence starting at s[i], and
// whether it was a string escape that had no BEL or ST terminator. A string
// escape ends at BEL, ST (ESC \) or the next LF, whichever comes first; the LF
// is not consumed, so the lines after it survive.
func skipEscape(s string, i int) (int, bool) {
	i++
	if i >= len(s) {
		return i, false
	}
	switch s[i] {
	case '[': // CSI: parameters 0x30-0x3f, intermediates 0x20-0x2f, final 0x40-0x7e
		i++
		for i < len(s) && s[i] >= 0x20 && s[i] <= 0x3f {
			i++
		}
		if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
			i++
		}
		return i, false
	case ']', 'P', 'X', '^', '_': // OSC, DCS, SOS, PM, APC: end at BEL, ST or LF
		i++
		for i < len(s) {
			if s[i] == 0x07 {
				return i + 1, false
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2, false
			}
			if s[i] == '\n' {
				return i, true
			}
			i++
		}
		return i, true
	}
	// Two-byte escape, with any intermediates (0x20-0x2f) first. Its final
	// byte is 0x30-0x7e: anything else (LF, another control, DEL, a UTF-8
	// byte) is not part of it and is processed normally.
	for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
		i++
	}
	if i < len(s) && s[i] >= 0x30 && s[i] <= 0x7e {
		i++
	}
	return i, false
}
