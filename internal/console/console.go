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
	"strings"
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

// LimitResponses returns a copy of c whose HTTP responses are refused once
// their body exceeds max bytes: reading past the cap fails with
// ErrResponseTooLarge, and a Content-Length above it fails before any read.
func LimitResponses(c *gophercloud.ServiceClient, max int64) *gophercloud.ServiceClient {
	pc := *c.ProviderClient
	base := pc.HTTPClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	pc.HTTPClient.Transport = limitTransport{base: base, max: max}
	cc := *c
	cc.ProviderClient = &pc
	return &cc
}

type limitTransport struct {
	base http.RoundTripper
	max  int64
}

func (t limitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if resp.ContentLength > t.max {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w (%d bytes announced, limit %d)", ErrResponseTooLarge, resp.ContentLength, t.max)
	}
	resp.Body = &limitBody{rc: resp.Body, left: t.max, max: t.max}
	return resp, nil
}

type limitBody struct {
	rc        io.ReadCloser
	left, max int64
}

func (b *limitBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// Ask for one byte more than is left: getting it proves the overflow.
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.rc.Read(p)
	if int64(n) > b.left {
		b.left = 0
		return 0, fmt.Errorf("%w (limit %d)", ErrResponseTooLarge, b.max)
	}
	b.left -= int64(n)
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
	id, err := Resolve(ctx, LimitResponses(c, MaxResponseBytes), name)
	if err != nil {
		return err
	}
	raw, err := servers.ShowConsoleOutput(ctx, LimitResponses(c, MaxResponseBytes), id, servers.ShowConsoleOutputOpts{Length: lines}).Extract()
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
	s := strings.ReplaceAll(sanitize(err.Error(), true), "\n", `\n`)
	if len(s) > MaxErrorBytes {
		s = s[:MaxErrorBytes]
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		s += "...[truncated]"
	}
	return s
}

// Tail keeps the last lines lines of s, then the last maxBytes bytes (cut at a
// rune boundary). The result ends with a newline unless it is empty.
func Tail(s string, lines, maxBytes int) string {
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
		s = s[len(s)-maxBytes:]
		for len(s) > 0 && !utf8.RuneStart(s[0]) {
			s = s[1:]
		}
	}
	return s + "\n"
}

// Sanitize makes guest text safe to print on a terminal. ANSI escape
// sequences (CSI, OSC, DCS/SOS/PM/APC strings, two-byte escapes) are removed
// whole; CRLF becomes LF and a lone CR is dropped; every other control
// character, the C1 range, bidirectional overrides and invalid UTF-8 are
// shown as \xNN, \uNNNN (code points up to U+FFFF) or \UNNNNNNNN (8 digits,
// above U+FFFF), or U+FFFD. Format characters (Cf) and the line and paragraph
// separators U+2028 / U+2029 are escaped, not removed. Newline and tab are
// kept.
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
			}
			i++
			continue
		case c == '\n' || c == '\t':
			b.WriteByte(c)
			i++
			continue
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, "\\x%02x", c)
			i++
			continue
		case c < utf8.RuneSelf:
			b.WriteByte(c)
			i++
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == utf8.RuneError && n == 1:
			b.WriteRune(utf8.RuneError)
		case r >= 0x80 && r <= 0x9f:
			escapeRune(&b, r)
		case r == 0x2028 || r == 0x2029: // Zl, Zp: line / paragraph separators
			escapeRune(&b, r)
		case unicode.Is(unicode.Cf, r): // bidi controls, zero-width, tags...
			escapeRune(&b, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// UnterminatedMarker replaces a string escape (OSC, DCS, SOS, PM, APC) that
// ends at a line feed or at the end of the text instead of BEL or ST. It
// carries a random per-process nonce, so guest text, written before the
// process started, cannot imitate it.
var UnterminatedMarker = "[unterminated escape " + newNonce() + "]"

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
