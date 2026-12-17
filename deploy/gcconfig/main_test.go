package main

import (
	"bytes"
	"strings"
	"testing"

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
		{"zero", sample, "openstack", "0", "under the minimum"},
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
	old := verifyEdit
	defer func() { verifyEdit = old }()
	verifyEdit = func([]Provider, []byte, int, string) error { return assert.AnError }
	out, err := Set([]byte(sample), "openstack", "5m")
	require.ErrorIs(t, err, assert.AnError)
	assert.Nil(t, out)
}

func TestVerify(t *testing.T) {
	before := []Provider{{"a", "1m"}, {"b", ""}}
	good := []byte("[[provider]]\nname = \"a\"\ngarbage_collect_interval = \"1m\"\n[[provider]]\nname = \"b\"\ngarbage_collect_interval = \"5m\"\n")
	require.NoError(t, verify(before, good, 1, "5m"))

	cases := map[string]struct {
		out []byte
		idx int
		msg string
	}{
		"unparsable":    {[]byte("[["), 1, "does not parse"},
		"fewer":         {[]byte("[[provider]]\nname = \"a\"\n"), 0, "changed the provider list"},
		"renamed":       {[]byte("[[provider]]\nname = \"x\"\ngarbage_collect_interval = \"1m\"\n[[provider]]\nname = \"b\"\ngarbage_collect_interval = \"5m\"\n"), 1, "expected values"},
		"other changed": {[]byte("[[provider]]\nname = \"a\"\ngarbage_collect_interval = \"2m\"\n[[provider]]\nname = \"b\"\ngarbage_collect_interval = \"5m\"\n"), 1, "expected values"},
		"target stale":  {good, 0, "expected values"},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			err := verify(before, c.out, c.idx, "5m")
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.msg)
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
	old := osExit
	defer func() { osExit = old }()
	got := -1
	osExit = func(c int) { got = c }
	main()
	assert.Equal(t, 2, got)
}

func TestValidateInterval(t *testing.T) {
	for _, ok := range []string{"1m", "60s", "1h30m", "1.5h", "24h"} {
		assert.NoError(t, ValidateInterval(ok), ok)
	}
	for _, bad := range []string{"", "59s", "1ms", "abc", "5", "-1h"} {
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

func FuzzSet(f *testing.F) {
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
		// Accepted: the result parses, carries the value, and a second edit is a no-op.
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
