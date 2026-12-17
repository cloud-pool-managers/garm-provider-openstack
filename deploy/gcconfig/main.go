// Command gcconfig edits, or lists, the garbage_collect_interval key of the
// [[provider]] blocks of a GARM config.toml.
//
// It reads the file on stdin and writes the result on stdout:
//
//	gcconfig -provider NAME -interval 5m   < config.toml > new.toml
//	gcconfig -list                         < config.toml
//
// The edit is textual, so every byte outside the one key is kept as it was:
// comments, order, quoting, line endings. It sets garbage_collect_interval in
// the block of the provider called NAME (replacing the value of an existing key,
// keeping its indentation and trailing comment; otherwise adding the key right
// under the [[provider]] header), refuses an unknown or ambiguous NAME, and
// refuses an interval that is not a Go duration of at least one minute (what
// GARM itself requires). The result is parsed again and must show the new value
// for NAME and the same value everywhere else.
//
// The config holds secrets (the database passphrase, the JWT secret). Only the
// provider names and their garbage_collect_interval are ever printed, and a
// parse error reports a line number, never a line.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Key is the config key this program manages.
const Key = "garbage_collect_interval"

// MinInterval is the smallest interval GARM accepts.
const MinInterval = time.Minute

// MaxConfig bounds the input (a garm config is a few KiB).
const MaxConfig = 1 << 20

type providerDoc struct {
	Provider []struct {
		Name     string `toml:"name"`
		Interval any    `toml:"garbage_collect_interval"`
	} `toml:"provider"`
}

// Provider is one [[provider]] block: its name and its interval ("" = unset).
type Provider struct {
	Name     string
	Interval string
}

func decode(src []byte) ([]Provider, error) {
	var doc providerDoc
	if _, err := toml.Decode(string(src), &doc); err != nil {
		var pe toml.ParseError
		if errors.As(err, &pe) {
			return nil, fmt.Errorf("config.toml is not valid TOML (line %d)", pe.Position.Line)
		}
		// A type mismatch can quote a value; say only that one key is wrong.
		return nil, errors.New("config.toml: a [[provider]] name or garbage_collect_interval has the wrong type")
	}
	out := make([]Provider, 0, len(doc.Provider))
	for _, p := range doc.Provider {
		var iv string
		switch v := p.Interval.(type) {
		case nil:
		case string:
			iv = v
		default:
			return nil, fmt.Errorf("provider %q: %s is not a string", p.Name, Key)
		}
		out = append(out, Provider{Name: p.Name, Interval: iv})
	}
	return out, nil
}

// List returns the providers of the config, in file order.
func List(src []byte) ([]Provider, error) {
	if len(src) > MaxConfig {
		return nil, errors.New("config.toml is too large")
	}
	return decode(src)
}

// ValidateInterval accepts a Go duration of at least MinInterval.
func ValidateInterval(s string) error {
	d, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("interval %q is not a Go duration such as 30m or 6h", s)
	}
	if d < MinInterval {
		return fmt.Errorf("interval %q is under the minimum of %s", s, MinInterval)
	}
	return nil
}

// block is one [[provider]] table: header is its line index, end the index of
// the next table header (or the line count).
type block struct{ header, end int }

var (
	providerHeader = regexp.MustCompile(`^\[\[\s*provider\s*\]\]\s*(#.*)?$`)
	keyLine        = regexp.MustCompile(`^(\s*)` + Key + `(\s*=\s*)`)
)

// splitLines keeps each line's terminator so the file is reassembled exactly.
func splitLines(src []byte) []string {
	var lines []string
	for len(src) > 0 {
		i := bytes.IndexByte(src, '\n')
		if i < 0 {
			lines = append(lines, string(src))
			break
		}
		lines = append(lines, string(src[:i+1]))
		src = src[i+1:]
	}
	return lines
}

// blocks finds every [[provider]] table, skipping lines that sit inside a
// multi-line string, where a header-looking line is only text.
func blocks(lines []string) []block {
	var out []block
	var cur *block
	delim := ""
	for i, l := range lines {
		if delim != "" {
			if strings.Contains(l, delim) {
				delim = ""
			}
			continue
		}
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") {
			if cur != nil {
				cur.end = i
				out = append(out, *cur)
				cur = nil
			}
			if providerHeader.MatchString(t) {
				cur = &block{header: i}
			}
			continue
		}
		for _, d := range []string{`"""`, `'''`} {
			// An odd count of the delimiter on a key line opens a multi-line string.
			if n := strings.Count(l, d); n%2 == 1 {
				delim = d
			}
		}
	}
	if cur != nil {
		cur.end = len(lines)
		out = append(out, *cur)
	}
	return out
}

func eol(line string) string {
	if strings.HasSuffix(line, "\r\n") {
		return "\r\n"
	}
	if strings.HasSuffix(line, "\n") {
		return "\n"
	}
	return ""
}

// setValue rewrites the value of an existing key line, keeping the text after
// a quoted value (a trailing comment) and the line terminator.
func setValue(line, interval string) (string, bool) {
	m := keyLine.FindStringSubmatch(line)
	if m == nil {
		return "", false
	}
	rest := line[len(m[0]):]
	term := eol(line)
	rest = strings.TrimSuffix(strings.TrimSuffix(rest, "\n"), "\r")
	tail := ""
	switch {
	case strings.HasPrefix(rest, `"`):
		for j := 1; j < len(rest); j++ {
			if rest[j] == '\\' {
				j++
				continue
			}
			if rest[j] == '"' {
				tail = rest[j+1:]
				break
			}
		}
	case strings.HasPrefix(rest, `'`):
		if j := strings.IndexByte(rest[1:], '\''); j >= 0 {
			tail = rest[j+2:]
		}
	default:
		if j := strings.IndexAny(rest, " \t#"); j >= 0 {
			tail = rest[j:]
		}
	}
	return m[1] + Key + m[2] + `"` + interval + `"` + tail + term, true
}

// Set returns src with the interval of the named provider set to interval.
func Set(src []byte, name, interval string) ([]byte, error) {
	if len(src) > MaxConfig {
		return nil, errors.New("config.toml is too large")
	}
	if err := ValidateInterval(interval); err != nil {
		return nil, err
	}
	before, err := decode(src)
	if err != nil {
		return nil, err
	}
	idx := -1
	for i, p := range before {
		if p.Name == name {
			if idx >= 0 {
				return nil, fmt.Errorf("two [[provider]] blocks are named %q: refusing to guess", name)
			}
			idx = i
		}
	}
	if idx < 0 {
		return nil, fmt.Errorf("no [[provider]] named %q (see task garm:config:providers)", name)
	}
	lines := splitLines(src)
	bl := blocks(lines)
	if len(bl) != len(before) {
		return nil, errors.New("config.toml: the [[provider]] blocks cannot be matched to the parsed providers (inline or unusual syntax); edit it by hand")
	}
	b := bl[idx]
	done := false
	for i := b.header + 1; i < b.end; i++ {
		if nl, ok := setValue(lines[i], interval); ok {
			lines[i] = nl
			done = true
			break
		}
	}
	if !done {
		// A matched provider has a name line after its header, so the header
		// line always ends with a terminator.
		ins := Key + ` = "` + interval + `"` + eol(lines[b.header])
		lines = append(lines[:b.header+1], append([]string{ins}, lines[b.header+1:]...)...)
	}
	out := []byte(strings.Join(lines, ""))
	if err := verify(before, out, idx, interval); err != nil {
		return nil, err
	}
	return out, nil
}

// verifyFault is a seam: a test sets it to force the refusal, which no input
// can reach once Set has produced the edit.
var verifyFault error

// verify re-reads the edited file and checks that only provider idx changed,
// and that it now carries interval.
func verify(before []Provider, out []byte, idx int, interval string) error {
	if verifyFault != nil {
		return verifyFault
	}
	after, err := decode(out)
	if err != nil {
		return errors.New("the edited file does not parse: nothing written")
	}
	if len(after) != len(before) {
		return errors.New("the edited file changed the provider list: nothing written")
	}
	for i := range after {
		want := before[i].Interval
		if i == idx {
			want = interval
		}
		if after[i].Name != before[i].Name || after[i].Interval != want {
			return errors.New("the edited file does not carry the expected values: nothing written")
		}
	}
	return nil
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gcconfig", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("provider", "", "name of the [[provider]] to edit")
	interval := fs.String("interval", "", "Go duration, at least 1m")
	list := fs.Bool("list", false, "print each provider name and its "+Key)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	src, err := io.ReadAll(io.LimitReader(stdin, MaxConfig+1))
	if err != nil {
		fmt.Fprintln(stderr, "gcconfig: reading stdin failed")
		return 1
	}
	if *list {
		if *name != "" || *interval != "" {
			fmt.Fprintln(stderr, "gcconfig: -list takes no -provider or -interval")
			return 2
		}
		ps, err := List(src)
		if err != nil {
			fmt.Fprintln(stderr, "gcconfig:", err)
			return 1
		}
		for _, p := range ps {
			iv := p.Interval
			if iv == "" {
				iv = "(unset: disabled)"
			}
			fmt.Fprintf(stdout, "%s\t%s\n", p.Name, iv)
		}
		return 0
	}
	if *name == "" || *interval == "" {
		fmt.Fprintln(stderr, "gcconfig: -provider and -interval are required (or -list)")
		return 2
	}
	out, err := Set(src, *name, *interval)
	if err != nil {
		fmt.Fprintln(stderr, "gcconfig:", err)
		return 1
	}
	if _, err := stdout.Write(out); err != nil {
		return 1
	}
	return 0
}

var osExit = os.Exit

func main() { osExit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }
