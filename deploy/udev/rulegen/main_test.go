package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const goldenPath = "testdata/rules.golden"

// hostSerials: a Cinder-shaped serial (the host's own data volume, attached at
// install time) and one that does not have the Cinder shape (a boot disk).
var hostSerials = []string{"0a1b2c3d-1111-2222-3", "HOSTROOT0001", "0a1b2c3d-1111-2222-3"}

func TestGoldenWithExclusions(t *testing.T) {
	got, err := Generate(hostSerials)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("generated rule differs from %s:\n--- got ---\n%s\n--- want ---\n%s", goldenPath, got, want)
	}
	// The duplicate is written once and the list is sorted.
	if !strings.Contains(got, `ATTRS{serial}=="0a1b2c3d-1111-2222-3|HOSTROOT0001", GOTO="garm_disks_end"`) ||
		!strings.Contains(got, `ENV{ID_SERIAL_SHORT}=="0a1b2c3d-1111-2222-3|HOSTROOT0001", GOTO="garm_disks_end"`) {
		t.Fatalf("exclusion line missing or not deduplicated and sorted:\n%s", got)
	}
}

func TestNoExclusionsHasNoExclusionLine(t *testing.T) {
	got, err := Generate(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(got, "\n") {
		if !strings.HasPrefix(line, "#") && strings.Contains(line, "GOTO=\"garm_disks_end\"") && !strings.HasPrefix(line, "ACTION") && !strings.HasPrefix(line, "SUBSYSTEM") && !strings.HasPrefix(line, "ENV{DEVTYPE}") {
			t.Fatalf("an empty list must write no exclusion line: %s", line)
		}
	}
}

// ruleLines returns the non-comment lines of a generated rule.
func ruleLines(t *testing.T, serials []string) []string {
	t.Helper()
	got, err := Generate(serials)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(got, "\n") {
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

// TestVirtioBlkUsesTheKernelSerialAttribute: udev never sets ID_SERIAL_SHORT
// for a vd* disk (systemd v257 60-persistent-storage.rules.in:58 sets only
// ID_SERIAL), so a vd* line keyed on it would never match.
func TestVirtioBlkUsesTheKernelSerialAttribute(t *testing.T) {
	for _, l := range ruleLines(t, hostSerials) {
		if !strings.Contains(l, `KERNEL=="vd`) {
			continue
		}
		if strings.Contains(l, "ID_SERIAL") {
			t.Errorf("a vd* line must not use an ENV serial key: %s", l)
		}
		if !strings.Contains(l, "ATTRS{serial}==") {
			t.Errorf("a vd* line must match ATTRS{serial}: %s", l)
		}
	}
}

// TestScsiKeepsIDSerialShort: scsi_id --export (line 75) sets it for sd*.
func TestScsiKeepsIDSerialShort(t *testing.T) {
	n := 0
	for _, l := range ruleLines(t, hostSerials) {
		if strings.Contains(l, `KERNEL=="sd`) {
			n++
			if !strings.Contains(l, "ENV{ID_SERIAL_SHORT}==") || strings.Contains(l, "ATTRS{serial}") {
				t.Errorf("an sd* grant must match ENV{ID_SERIAL_SHORT}: %s", l)
			}
		}
	}
	if n != 1 {
		t.Fatalf("want 1 sd* grant, got %d", n)
	}
}

// TestExclusionCoversBothBuses: a host disk is excluded by the key its bus
// provides, so an excluded vd* disk is no longer granted.
func TestExclusionCoversBothBuses(t *testing.T) {
	lines := ruleLines(t, hostSerials)
	var vd, sd bool
	for _, l := range lines {
		if !strings.HasSuffix(l, `GOTO="garm_disks_end"`) {
			continue
		}
		if l == `KERNEL=="vd*", ATTRS{serial}=="0a1b2c3d-1111-2222-3|HOSTROOT0001", GOTO="garm_disks_end"` {
			vd = true
		}
		if l == `ENV{ID_SERIAL_SHORT}=="0a1b2c3d-1111-2222-3|HOSTROOT0001", GOTO="garm_disks_end"` {
			sd = true
		}
	}
	if !vd || !sd {
		t.Fatalf("exclusion missing for vd=%v sd=%v:\n%v", !vd, !sd, lines)
	}
}

// TestFailsClosed checks the structure that makes the rule fail closed: no
// PROGRAM probe, and GROUP appears only on lines that also require the Cinder
// serial shape and a disk kind.
func TestFailsClosed(t *testing.T) {
	got, _ := Generate(hostSerials)
	if strings.Contains(got, "PROGRAM") || strings.Contains(got, "RUN") {
		t.Fatalf("the rule must not depend on a program:\n%s", got)
	}
	grants := 0
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "#") || !strings.Contains(line, "GROUP=") {
			continue
		}
		grants++
		if !strings.Contains(line, serialPattern) {
			t.Errorf("grant without the serial shape: %s", line)
		}
		if !strings.HasPrefix(line, `KERNEL=="vd[a-z]*"`) && !strings.Contains(line, `ATTRS{vendor}=="QEMU*"`) {
			t.Errorf("grant without a disk kind: %s", line)
		}
		if strings.Contains(line, "GROUP=\"disk\"") {
			t.Errorf("the disk group must never be granted: %s", line)
		}
	}
	if grants != 2 {
		t.Fatalf("want exactly 2 grant lines, got %d", grants)
	}
}

// glob converts the udev glob subset used by serialPattern into a regexp.
func glob(p string) *regexp.Regexp { return regexp.MustCompile("^" + p + "$") }

func TestSerialShape(t *testing.T) {
	re := glob(serialPattern)
	for serial, want := range map[string]bool{
		"3f1c9a52-7b8e-4c0d-9":  true,  // 20 characters of a UUID
		"3f1c9a52-7b8e-4c0d-":   false, // 19
		"3f1c9a52-7b8e-4c0d-9a": false, // 21
		"3F1C9A52-7B8E-4C0D-9":  false, // upper case: Nova exposes lower case
		"3f1c9a52-7b8e-4c0d-g":  false, // not hexadecimal
		"HOSTROOT0001":          false, // a boot disk serial
		"":                      false,
	} {
		if re.MatchString(serial) != want {
			t.Errorf("serial %q: matches=%v, want %v", serial, !want, want)
		}
	}
}

func TestInvalidSerialIsRefused(t *testing.T) {
	for _, bad := range []string{`a"b`, "a|b", "a b", "a*b", "a\nb", "", strings.Repeat("a", 65), "a]b"} {
		if _, err := Generate([]string{bad}); err == nil {
			t.Errorf("serial %q must be refused", bad)
		} else if !strings.Contains(err.Error(), "refusing to write it into a udev rule") {
			t.Errorf("serial %q: unexpected error %v", bad, err)
		}
	}
}

func TestRun(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "serials.txt")
	if err := os.WriteFile(in, []byte("\n0a1b2c3d-1111-2222-3\nHOSTROOT0001\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"-serials-file", in}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	want, _ := Generate(hostSerials)
	if out.String() != want {
		t.Fatalf("stdout differs:\n%s", out.String())
	}

	rule := filepath.Join(dir, "rule")
	out.Reset()
	if code := run([]string{"-serials-file", in, "-o", rule}, &out, &errb); code != 0 || out.Len() != 0 {
		t.Fatalf("-o: exit %d, stdout %q, stderr %s", code, out.String(), errb.String())
	}
	if b, _ := os.ReadFile(rule); string(b) != want {
		t.Fatalf("-o file differs")
	}

	errb.Reset()
	if code := run(nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), "-serials-file is required") {
		t.Fatalf("missing flag: exit %d, %s", code, errb.String())
	}
	errb.Reset()
	if code := run([]string{"-serials-file", filepath.Join(dir, "absent")}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "absent") || strings.Contains(errb.String(), "invalid argument") {
		t.Fatalf("absent file: exit %d, %q", code, errb.String())
	}
	long := filepath.Join(dir, "long.txt")
	_ = os.WriteFile(long, []byte(strings.Repeat("a", 2<<20)+"\n"), 0o600)
	errb.Reset()
	out.Reset()
	if code := run([]string{"-serials-file", long}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "token too long") || out.Len() != 0 {
		t.Fatalf("unreadable serials: exit %d, %q", code, errb.String())
	}
	bad := filepath.Join(dir, "bad.txt")
	_ = os.WriteFile(bad, []byte("ok-1\nbad\"serial\n"), 0o600)
	errb.Reset()
	if code := run([]string{"-serials-file", bad}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "bad\\\"serial") {
		t.Fatalf("bad serial: exit %d, %q", code, errb.String())
	}
	empty := filepath.Join(dir, "empty.txt")
	_ = os.WriteFile(empty, []byte("\n\n"), 0o600)
	errb.Reset()
	out.Reset()
	if code := run([]string{"-serials-file", empty}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "lists no disk") || out.Len() != 0 {
		t.Fatalf("empty serials file: exit %d, %q", code, errb.String())
	}
	errb.Reset()
	if code := run([]string{"-serials-file", empty, "-allow-empty"}, &out, &errb); code != 0 || out.Len() == 0 {
		t.Fatalf("-allow-empty: exit %d, %q", code, errb.String())
	}
	errb.Reset()
	if code := run([]string{"-nope"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "not defined") || strings.Contains(errb.String(), "is required") {
		t.Fatalf("unknown flag: exit %d, %q", code, errb.String())
	}
	errb.Reset()
	if code := run([]string{"-serials-file", in, "-o", filepath.Join(dir, "no", "such", "dir")}, &out, &errb); code != 1 {
		t.Fatalf("unwritable output: exit %d", code)
	}
}
