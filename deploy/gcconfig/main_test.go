package main

import (
	"bytes"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sample = `# garm config
[default]
callback_url = "https://garm.example.org/api/v1/callbacks"

[database]
backend = "sqlite3"
passphrase = "SECRET-PASSPHRASE-123456789012"

[jwt_auth]
secret = "SECRET-JWT"

[[provider]]
name = "openstack"
description = "first"
provider_type = "external"
  [provider.external]
  provider_executable = "/opt/garm/providers.d/openstack/garm-provider-openstack"
  config_file = "/etc/garm/openstack.toml"

[[provider]]  # the second one
name = "other"
garbage_collect_interval = "10m"   # keep me
description = """
[[provider]]
name = "decoy"
"""
`

func mustSet(t *testing.T, src, name, iv string) string {
	t.Helper()
	out, err := Set([]byte(src), name, iv)
	require.NoError(t, err)
	return string(out)
}

func TestSetAddsKeyUnderHeaderAndKeepsEverythingElse(t *testing.T) {
	out := mustSet(t, sample, "openstack", "30m")
	want := strings.Replace(sample, "[[provider]]\nname = \"openstack\"",
		"[[provider]]\ngarbage_collect_interval = \"30m\"\nname = \"openstack\"", 1)
	assert.Equal(t, want, out)
	ps, err := List([]byte(out))
	require.NoError(t, err)
	assert.Equal(t, []Provider{{"openstack", "30m"}, {"other", "10m"}}, ps)
}

func TestSetReplacesExistingValueKeepingTheComment(t *testing.T) {
	out := mustSet(t, sample, "other", "2h")
	want := strings.Replace(sample, `"10m"   # keep me`, `"2h"   # keep me`, 1)
	assert.Equal(t, want, out)
}

func TestSetIsIdempotent(t *testing.T) {
	once := mustSet(t, sample, "openstack", "30m")
	assert.Equal(t, once, mustSet(t, once, "openstack", "30m"))
}

func TestSetKeepsCRLF(t *testing.T) {
	crlf := strings.ReplaceAll(sample, "\n", "\r\n")
	out := mustSet(t, crlf, "openstack", "30m")
	assert.Contains(t, out, "garbage_collect_interval = \"30m\"\r\nname")
	assert.NotContains(t, strings.ReplaceAll(out, "\r\n", ""), "\n")
}

func TestSetBareAndSingleQuotedValues(t *testing.T) {
	src := "[[provider]]\nname = \"a\"\ngarbage_collect_interval = '5m' # c\n"
	assert.Equal(t, "[[provider]]\nname = \"a\"\ngarbage_collect_interval = \"6m\" # c\n", mustSet(t, src, "a", "6m"))
}

func TestSetNoTrailingNewline(t *testing.T) {
	assert.Equal(t, "[[provider]]\ngarbage_collect_interval = \"5m\"\nname = \"x\"", mustSet(t, "[[provider]]\nname = \"x\"", "x", "5m"))
}

func TestSetRefusals(t *testing.T) {
	dup := "[[provider]]\nname = \"a\"\n[[provider]]\nname = \"a\"\n"
	cases := []struct {
		name, src, prov, iv, msg string
	}{
		{"unknown provider", sample, "nope", "5m", `no [[provider]] named "nope"`},
		{"under a minute", sample, "openstack", "59s", "under the minimum"},
		{"zero seconds", sample, "openstack", "0s", "under the minimum"},
		{"zero fraction", sample, "openstack", "0.0", "not a Go duration"},
		{"negative", sample, "openstack", "-5m", "under the minimum"},
		{"not a duration", sample, "openstack", "5 minutes", "not a Go duration"},
		{"quote injection", sample, "openstack", `5m"` + "\nx=1", "not a Go duration"},
		{"duplicate name", dup, "a", "5m", "two [[provider]] blocks"},
		{"invalid toml", "[[provider\nname=", "a", "5m", "not valid TOML (line"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := Set([]byte(c.src), c.prov, c.iv)
			require.Error(t, err)
			assert.Nil(t, out)
			assert.Contains(t, err.Error(), c.msg)
		})
	}
}

func TestSetRefusesAnOversizedConfig(t *testing.T) {
	_, err := Set(bytes.Repeat([]byte("#"), MaxConfig+1), "a", "5m")
	assert.ErrorContains(t, err, "too large")
	_, err = List(bytes.Repeat([]byte("#"), MaxConfig+1))
	assert.ErrorContains(t, err, "too large")
}

func TestSetRefusesAWrongTypedInterval(t *testing.T) {
	_, err := Set([]byte("[[provider]]\nname = \"a\"\ngarbage_collect_interval = 5\n"), "a", "5m")
	assert.ErrorContains(t, err, "is not a string")
}

func TestErrorsNeverQuoteTheConfig(t *testing.T) {
	bad := "[database]\npassphrase = \"SECRET-PASSPHRASE-123456789012\"\n[[provider\n"
	_, err := List([]byte(bad))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET")
	_, err = Set([]byte("[[provider]]\nname = 7\npassphrase = \"SECRET-X\"\n"), "a", "5m")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET")
}

func TestRunListPrintsOnlyNamesAndIntervals(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"-list"}, strings.NewReader(sample), &out, &errb)
	require.Equal(t, 0, code, errb.String())
	assert.Equal(t, "openstack\t(unset: disabled)\nother\t10m\n", out.String())
	assert.NotContains(t, out.String(), "SECRET")
	assert.Empty(t, errb.String())
}

func TestRunEditWritesTheFileToStdout(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"-provider", "openstack", "-interval", "30m"}, strings.NewReader(sample), &out, &errb)
	require.Equal(t, 0, code, errb.String())
	assert.Equal(t, mustSet(t, sample, "openstack", "30m"), out.String())
}

func TestSetRefusesInlineProviders(t *testing.T) {
	out, err := Set([]byte("provider = [{name = \"a\"}]\n"), "a", "5m")
	require.Error(t, err)
	assert.Nil(t, out)
	assert.Contains(t, err.Error(), "cannot be matched")
}

func TestSetReturnsNothingWhenVerificationFails(t *testing.T) {
	defer func() { verifyFault = nil }()
	verifyFault = assert.AnError
	out, err := Set([]byte(sample), "openstack", "5m")
	require.ErrorIs(t, err, assert.AnError)
	assert.Nil(t, out)
}

func TestSetZeroDisables(t *testing.T) {
	out := mustSet(t, "[[provider]]\nname = \"a\"\ngarbage_collect_interval = \"5m\"\n", "a", "0")
	assert.Equal(t, "[[provider]]\nname = \"a\"\ngarbage_collect_interval = \"0\"\n", out)
	assert.Equal(t, out, mustSet(t, out, "a", "0"))
}

func TestVerify(t *testing.T) {
	src := []byte("[[provider]]\nname = \"a\"\ngarbage_collect_interval = \"1m\"\n[[provider]]\nname = \"b\"\n")
	good := []byte("[[provider]]\nname = \"a\"\ngarbage_collect_interval = \"1m\"\n[[provider]]\nname = \"b\"\ngarbage_collect_interval = \"5m\"\n")
	require.NoError(t, verify(src, good, 1, "5m"))

	cases := map[string]struct {
		src, out []byte
		idx      int
		msg      string
	}{
		"unparsable":     {src, []byte("[["), 1, "edited file does not parse"},
		"bad original":   {[]byte("[["), good, 1, "original file does not parse"},
		"fewer":          {src, []byte("[[provider]]\nname = \"a\"\n"), 0, "differs from the original"},
		"renamed":        {src, []byte("[[provider]]\nname = \"x\"\ngarbage_collect_interval = \"1m\"\n[[provider]]\nname = \"b\"\ngarbage_collect_interval = \"5m\"\n"), 1, "differs from the original"},
		"other changed":  {src, []byte("[[provider]]\nname = \"a\"\ngarbage_collect_interval = \"2m\"\n[[provider]]\nname = \"b\"\ngarbage_collect_interval = \"5m\"\n"), 1, "differs from the original"},
		"extra key":      {src, append(append([]byte{}, good...), "x = 1\n"...), 1, "differs from the original"},
		"target stale":   {src, good, 0, "differs from the original"},
		"index too high": {src, good, 7, "changed the provider list"},
		"no providers":   {[]byte("a = 1\n"), []byte("a = 1\n"), 0, "changed the provider list"},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			err := verify(c.src, c.out, c.idx, "5m")
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.msg)
		})
	}
}

// Found by FuzzSet (corpus 53113e92278510cc, ae7b92f337495a5b): a differently
// cased key is read by the decoder as the interval, so a second correctly
// spelled key is shadowed, or not, at random. The edit is refused.
func TestSetRefusesADifferentlyCasedKey(t *testing.T) {
	src := "[[provider]]\nname = \"a\"\ngarbage_colleCt_interval = \"10m\"\n"
	out, err := Set([]byte(src), "a", "1h")
	require.Error(t, err)
	assert.Nil(t, out)
	assert.Contains(t, err.Error(), "differ only in case")
}

func TestVerifyRefusesAnIntervalTheFileDoesNotCarry(t *testing.T) {
	src := []byte("[[provider]]\nname = \"a\"\n")
	out := []byte("[[provider]]\nname = \"a\"\ngarbage_collect_interval = \"5m\"\n")
	require.NoError(t, verify(src, out, 0, "5m"))
	require.Error(t, verify(src, out, 0, "6m"))

	// The read-back is a seam: whatever GARM would read must be the interval.
	defer func(f func([]byte) ([]Provider, error)) { readBack = f }(readBack)
	for name, c := range map[string]struct {
		ps  []Provider
		err error
	}{
		"read error":     {nil, assert.AnError},
		"no provider":    {nil, nil},
		"other interval": {[]Provider{{"a", "9m"}}, nil},
	} {
		readBack = func([]byte) ([]Provider, error) { return c.ps, c.err }
		err := verify(src, out, 0, "5m")
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "does not carry the new interval", name)
	}
	readBack = func([]byte) ([]Provider, error) { return []Provider{{"a", "5m"}}, nil }
	require.NoError(t, verify(src, out, 0, "5m"))
}

func TestSameValue(t *testing.T) {
	nan := math.NaN()
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	t1 := t0.In(time.FixedZone("x", 3600))
	assert.True(t, sameValue(nan, nan))
	assert.False(t, sameValue(nan, 1.0))
	assert.False(t, sameValue(1.0, "1"))
	assert.True(t, sameValue(t0, t1))
	assert.False(t, sameValue(t0, t0.Add(time.Second)))
	assert.False(t, sameValue(t0, "x"))
	assert.True(t, sameValue([]any{1, "a"}, []any{1, "a"}))
	assert.False(t, sameValue([]any{1}, []any{1, 2}))
	assert.False(t, sameValue([]any{1, 2}, []any{1}))
	assert.False(t, sameValue([]any{}, []any{1}))
	assert.False(t, sameValue([]map[string]any{}, []map[string]any{{"a": 1}}))
	assert.False(t, sameValue([]any{1}, []any{2}))
	assert.False(t, sameValue([]any{1}, "x"))
	assert.False(t, sameValue(map[string]any{"a": 1}, map[string]any{"b": 1}))
	assert.False(t, sameValue(map[string]any{"a": 1}, map[string]any{"a": 2}))
	assert.False(t, sameValue(map[string]any{"a": 1}, 1))
	assert.False(t, sameValue([]map[string]any{{"a": 1}}, []map[string]any{{"a": 2}}))
	assert.False(t, sameValue([]map[string]any{{"a": 1}}, []map[string]any{}))
	assert.False(t, sameValue([]map[string]any{{"a": 1}}, 1))
}

// The reviewer's reproduction: a multi-line string whose closing delimiter is
// escaped makes a per-line scanner believe a string opened and closed, so a
// [[provider]] header inside the real string is taken for a block. The edit
// must be refused or land only in provider "b", never inside the string.
func TestSetNeverEditsInsideAMultilineString(t *testing.T) {
	src := "[[provider]]\nname = \"a\"\ngarbage_collect_interval = \"5m\"\n" +
		"[database]\npassphrase = \"\"\"a\\\"\"\"\n" +
		"[[provider]]\nname = \"zzz\"\ngarbage_collect_interval = \"1m\"\nSECRET-TAIL\n" +
		"\"\"\"\n" +
		"[[provider]]\nname = \"b\"\ngarbage_collect_interval = \"5m\"\n" +
		"desc = \"\"\"ok\"\"\"\n"
	out, err := Set([]byte(src), "b", "7m")
	if err != nil {
		assert.Nil(t, out)
		return
	}
	var before, after map[string]any
	_, err = toml.Decode(src, &before)
	require.NoError(t, err)
	_, err = toml.Decode(string(out), &after)
	require.NoError(t, err)
	before["provider"].([]map[string]any)[1][Key] = "7m"
	assert.True(t, sameValue(before, after))
}

func TestSetEdgeCases(t *testing.T) {
	cases := []struct {
		name, src, prov, iv string
		refused             bool
	}{
		{"comment header", "# [[provider]]\n[[provider]] # c\nname = \"a\"\n[db]\np = \"s\"\n", "a", "5m", false},
		{"crlf single quoted", "[[provider]]\r\nname = \"a\"\r\ngarbage_collect_interval = '1m' # k\r\n[db]\r\np = \"s\"\r\n", "a", "5m", false},
		{"inline table key", "[[provider]]\nname = \"a\"\next = { garbage_collect_interval = \"9m\" }\n", "a", "5m", false},
		{"multiline string with the key", "[[provider]]\nname = \"a\"\nd = \"\"\"\ngarbage_collect_interval = \"9m\"\n\"\"\"\n", "a", "5m", false},
		{"literal string with quotes", "[[provider]]\nname = \"a\"\nd = '\"\"\"'\n[[provider]]\nname = \"b\"\n", "b", "5m", false},
		{"array of arrays", "[[provider]]\nname = \"a\"\nm = [\n[1,2],\n]\ngarbage_collect_interval = \"2m\"\n", "a", "5m", false},
		{"subtable first", "[[provider]]\nname = \"a\"\n[provider.external]\ngarbage_collect_interval = \"9m\"\n", "a", "5m", false},
		{"59.999s", "[[provider]]\nname = \"a\"\n", "a", "59.999s", true},
		{"microseconds", "[[provider]]\nname = \"a\"\n", "a", "60000000µs", false},
		{"quote injection", "[[provider]]\nname = \"a\"\n", "a", "5m\"\nname=\"x", true},
		{"case differs", "[[provider]]\nname = \"a\"\n", "A", "5m", true},
		{"name with newline", "[[provider]]\nname = \"a\"\n", "a\n", "5m", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := Set([]byte(c.src), c.prov, c.iv)
			if c.refused {
				require.Error(t, err)
				assert.Nil(t, out)
				return
			}
			if err != nil {
				// A refusal is a safe answer for an unusual layout, never a wrong edit.
				assert.Nil(t, out)
				return
			}
			var want, got map[string]any
			_, err = toml.Decode(c.src, &want)
			require.NoError(t, err)
			_, err = toml.Decode(string(out), &got)
			require.NoError(t, err)
			for _, p := range want["provider"].([]map[string]any) {
				if p["name"] == c.prov {
					p[Key] = c.iv
				}
			}
			assert.True(t, sameValue(want, got))
		})
	}
}

func TestRunErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
		src  string
		code int
		msg  string
	}{
		{"no flags", nil, sample, 2, "required"},
		{"missing interval", []string{"-provider", "a"}, sample, 2, "required"},
		{"bad flag", []string{"-nope"}, sample, 2, "flag provided but not defined"},
		{"bad flag after valid ones", []string{"-provider", "openstack", "-interval", "5m", "-nope"}, sample, 2, "flag provided but not defined"},
		{"list with provider", []string{"-list", "-provider", "a"}, sample, 2, "-list takes no"},
		{"list with interval", []string{"-list", "-interval", "5m"}, sample, 2, "-list takes no"},
		{"unknown provider", []string{"-provider", "zz", "-interval", "5m"}, sample, 1, "no [[provider]]"},
		{"list of invalid toml", []string{"-list"}, "[[", 1, "not valid TOML"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			assert.Equal(t, c.code, run(c.args, strings.NewReader(c.src), &out, &errb))
			assert.Empty(t, out.String(), "nothing on stdout on a refusal")
			assert.Contains(t, errb.String(), c.msg)
		})
	}
}

type failReader struct{}

func (failReader) Read([]byte) (int, error) { return 0, assert.AnError }

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, assert.AnError }

func TestRunIOFailures(t *testing.T) {
	var out, errb bytes.Buffer
	assert.Equal(t, 1, run([]string{"-list"}, failReader{}, &out, &errb))
	assert.Contains(t, errb.String(), "reading stdin failed")
	assert.Equal(t, 1, run([]string{"-provider", "openstack", "-interval", "5m"}, strings.NewReader(sample), failWriter{}, &errb))
}

func TestMainUsesOsExit(t *testing.T) {
	oldExit, oldArgs := osExit, os.Args
	defer func() { osExit, os.Args = oldExit, oldArgs }()
	got := -1
	osExit = func(c int) { got = c }

	// A flag the program does not define is a usage error: exit 2, from run.
	os.Args = []string{"gcconfig", "-nope"}
	main()
	assert.Equal(t, 2, got)

	// Another argument vector gives another code, so the code comes from run
	// over os.Args[1:], not from the test binary's own flags.
	got = -1
	os.Args = []string{"gcconfig", "-list", "-provider", "a"}
	main()
	assert.Equal(t, 2, got)
	got = -1
	os.Args = []string{"gcconfig", "-provider", "a"}
	main()
	assert.Equal(t, 2, got)
}

func TestValidateInterval(t *testing.T) {
	for _, ok := range []string{"0", "1m", "60s", "1h30m", "1.5h", "24h"} {
		assert.NoError(t, ValidateInterval(ok), ok)
	}
	for _, bad := range []string{"", "59s", "0s", "00", "+0", "1ms", "abc", "5", "-1h"} {
		assert.Error(t, ValidateInterval(bad), bad)
	}
}

func TestMultilineStringsAreNotHeaders(t *testing.T) {
	// The decoy [[provider]] inside the string must not shift the blocks.
	out := mustSet(t, sample, "other", "5m")
	assert.Equal(t, 1, strings.Count(out, `name = "decoy"`))
	ps, err := List([]byte(out))
	require.NoError(t, err)
	assert.Len(t, ps, 2)
}

// oneLineEdit reports whether b is a with exactly one line replaced or one
// line inserted (lines keep their terminators), or a itself.
func oneLineEdit(a, b string) bool {
	la, lb := splitLines([]byte(a)), splitLines([]byte(b))
	switch {
	case len(lb) == len(la):
		d := 0
		for i := range la {
			if la[i] != lb[i] {
				d++
			}
		}
		return d <= 1
	case len(lb) == len(la)+1:
		i := 0
		for i < len(la) && la[i] == lb[i] {
			i++
		}
		return strings.Join(la[i:], "") == strings.Join(lb[i+1:], "")
	}
	return false
}

func TestOneLineEdit(t *testing.T) {
	assert.True(t, oneLineEdit("a\nb\n", "a\nb\n"))
	assert.True(t, oneLineEdit("a\nb\n", "a\nX\n"))
	assert.True(t, oneLineEdit("a\nb\n", "a\nX\nb\n"))
	assert.False(t, oneLineEdit("a\nb\n", "X\nY\n"))
	assert.False(t, oneLineEdit("a\nb\n", "a\nX\nY\n"))
	assert.False(t, oneLineEdit("a\nb\nc\n", "a\nX\nc\nd\n"))
	assert.False(t, oneLineEdit("a\n", "X\nY\nZ\n"))
}

func FuzzSet(f *testing.F) {
	f.Add([]byte("[[provider]]\nname = \"a\"\ngarbage_collect_interval = \"5m\"\n[database]\npassphrase = \"\"\"a\\\"\"\"\n[[provider]]\nname = \"zzz\"\ngarbage_collect_interval = \"1m\"\n\"\"\"\n[[provider]]\nname = \"b\"\ngarbage_collect_interval = \"5m\"\n"), "b", "5m")
	f.Add([]byte(sample), "openstack", "0")
	f.Add([]byte(sample), "openstack", "30m")
	f.Add([]byte(sample), "other", "2h")
	f.Add([]byte("[[provider]]\nname = \"a\"\n"), "a", "1m")
	f.Add([]byte("[[provider]]\r\nname = 'a'\r\ngarbage_collect_interval = 'x'"), "a", "5m")
	f.Add([]byte("a = '''\n[[provider]]\n'''\n[[provider]]\nname=\"a\""), "a", "5m")
	f.Fuzz(func(t *testing.T, src []byte, name, iv string) {
		out, err := Set(src, name, iv)
		if err != nil {
			if out != nil {
				t.Fatal("output with an error")
			}
			return
		}
		// Accepted. Oracle: a real TOML decoder sees the input unchanged except
		// for the one key of the one provider.
		var want, got map[string]any
		if _, err := toml.Decode(string(src), &want); err != nil {
			t.Fatalf("accepted input does not decode: %v", err)
		}
		if _, err := toml.Decode(string(out), &got); err != nil {
			t.Fatalf("accepted output does not decode: %v", err)
		}
		// The program matches keys the way the struct decoder does (case
		// insensitively), so the provider is found through List, not by map key.
		n := 0
		inList, _ := List(src)
		if ps, ok := want["provider"].([]map[string]any); ok && len(ps) == len(inList) {
			for i, p := range inList {
				if p.Name == name {
					ps[i][Key] = iv
					n++
				}
			}
		}
		if n != 1 || !sameValue(want, got) {
			t.Fatalf("decoded output differs from the decoded input beyond the one key (%d match)", n)
		}
		// Bytes: exactly one line replaced, or one line inserted, nothing else.
		if !oneLineEdit(string(src), string(out)) {
			t.Fatal("bytes outside one line changed")
		}
		ps, err := List(out)
		if err != nil {
			t.Fatalf("accepted output does not parse: %v", err)
		}
		found := false
		for _, p := range ps {
			if p.Name == name {
				found = true
				if p.Interval != iv {
					t.Fatalf("interval %q, want %q", p.Interval, iv)
				}
			}
		}
		if !found {
			t.Fatal("provider vanished")
		}
		again, err := Set(out, name, iv)
		if err != nil || !bytes.Equal(again, out) {
			t.Fatal("second edit is not a no-op")
		}
	})
}
