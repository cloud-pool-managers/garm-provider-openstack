// Package taskfile_test drives the repository's Taskfile.yml with `task --dry`
// to check the preconditions of the cloud:volume:* tasks. Nothing is executed:
// --dry prints the commands and runs only the preconditions.
package taskfile_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// preconditionExit is the exit code of `task` when a precondition is not met.
const preconditionExit = 201

type target struct {
	task     string
	defaults map[string]string // every required variable, with a valid value
}

var (
	show     = target{"cloud:volume:show", map[string]string{"OS_CLOUD_NAME": "c", "ID": "i"}}
	create   = target{"cloud:volume:create", map[string]string{"OS_CLOUD_NAME": "c", "NAME": "n", "IMAGE": "i", "SIZE_GB": "1"}}
	snapshot = target{"cloud:volume:snapshot", map[string]string{"OS_CLOUD_NAME": "c", "VOLUME": "v", "NAME": "n"}}
)

// The six variables of the preconditions, each with a task that requires it.
var variables = []struct {
	name string
	on   target
}{
	{"OS_CLOUD_NAME", show},
	{"ID", show},
	{"NAME", create},
	{"IMAGE", create},
	{"SIZE_GB", create},
	{"VOLUME", snapshot},
}

// run returns the exit code of `task --dry` and its combined output.
func run(t *testing.T, tg target, name, value string) (int, string) {
	t.Helper()
	if _, err := exec.LookPath("task"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("task is not installed: %v", err)
		}
		t.Skip("task is not installed")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--taskfile", filepath.Join(root, "Taskfile.yml"), "--dir", root, "--dry", tg.task}
	for k, v := range tg.defaults {
		if k != name {
			args = append(args, k+"="+v)
		}
	}
	args = append(args, name+"="+value)
	cmd := exec.Command("task", args...)
	// No developer dotenv file: HOME is empty, so the variables come from args only.
	// NAME, FLAVOR and SPECIALIZED exported in the developer's shell would
	// otherwise become Taskfile variables of every run.
	var env []string
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, "NAME="), strings.HasPrefix(kv, "FLAVOR="), strings.HasPrefix(kv, "SPECIALIZED="):
		default:
			env = append(env, kv)
		}
	}
	cmd.Env = append(env, "HOME="+t.TempDir())
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, out.String()
	case errors.As(err, &ee):
		return ee.ExitCode(), out.String()
	default:
		t.Fatal(err)
		return -1, ""
	}
}

func TestInvalidUTF8IsRefused(t *testing.T) {
	bad := map[string]string{
		"lone byte":                  "\xff",
		"lone continuation byte":     "\x80",
		"truncated multibyte":        "ab\xe2\x82",
		"overlong encoding":          "\xc0\x80",
		"overlong slash":             "a\xc0\xafb",
		"surrogate encoded in UTF-8": "\xed\xa0\x80",
		"beyond U+10FFFF":            "\xf4\x90\x80\x80",
		// Backslashes before a bad byte: %q doubles each one, so the regex
		// must skip pairs of backslashes to reach the \xNN escape.
		"backslash then bad byte":       "\\\xff",
		"two backslashes then bad byte": "\\\\\xff",
		"three backslashes, bad byte":   "\\\\\\\xff",
		"letter, backslash, bad byte":   "a\\\xff",
		"blank plus one invalid byte":   "\u2800 \t\xff",
		"zero-width plus a bad byte":    "\u200b\xe2\x82",
	}
	for _, v := range variables {
		for label, value := range bad {
			t.Run(v.name+"/"+label, func(t *testing.T) {
				code, out := run(t, v.on, v.name, value)
				if code != preconditionExit {
					t.Fatalf("exit %d, want %d (precondition refusal)", code, preconditionExit)
				}
				if !strings.Contains(out, v.name+" is empty, blank or not valid UTF-8") {
					t.Fatalf("refusal does not name %s", v.name)
				}
				if strings.ContainsAny(out, "\xff\x80\xc0\xed\xe2\xf4") || strings.Contains(out, `\x`) {
					t.Fatalf("output echoes the input")
				}
			})
		}
	}
}

func TestValidValuesPass(t *testing.T) {
	good := map[string]string{
		"plain":                       "abc",
		"uuid":                        "11111111-2222-3333-4444-555555555555",
		"number":                      "50",
		"accented hyphenated":         "caf\u00e9-vol.1_x",
		"image name":                  "ubuntu-24.04 LTS",
		"U+1D159":                     "\U0001D159",
		"U+FFFC":                      "\uFFFC",
		"literal U+FFFD":              "\uFFFD",
		"literal backslash-x":         `a\xffb`,
		"two backslashes, text xff":   `\\xff`,
		"three backslashes, text xff": `\\\xff`,
		"four backslashes, text xff":  `\\\\xff`,
		"decomposed accent":           "e\u0301",
		"padded value":                "  abc  ",
		"four-byte valid sequence":    "\U0001F600",
	}
	for _, v := range variables {
		for label, value := range good {
			t.Run(v.name+"/"+label, func(t *testing.T) {
				if code, out := run(t, v.on, v.name, value); code != 0 {
					t.Fatalf("exit %d, want 0; output:\n%s", code, out)
				}
			})
		}
	}
}

var (
	goodSHA   = strings.Repeat("ab", 32)
	buildArgs = map[string]string{"OS_CLOUD_NAME": "c", "ISO": "/x.iso", "ISO_SHA256": goodSHA, "NETWORK": "n", "SECURITY_GROUP": "sg"}
	build     = target{"cloud:image:build-windows", buildArgs}
	confirm   = target{"cloud:image:build-windows:confirm", buildArgs}
)

// The required variables of the image tasks are checked like the volume ones,
// on the dry run and on the build.
func TestImageRequiredVariablesAreChecked(t *testing.T) {
	values := map[string]string{
		"empty": "", "spaces": "   ", "braille": "\u2800", "zero-width": "\u200b", "bad utf-8": "\xff",
	}
	for _, tg := range []target{build, confirm} {
		for _, name := range []string{"ISO", "ISO_SHA256", "NETWORK", "SECURITY_GROUP"} {
			for label, value := range values {
				t.Run(tg.task+"/"+name+"/"+label, func(t *testing.T) {
					code, out := run(t, tg, name, value)
					if code != preconditionExit {
						t.Fatalf("exit %d, want %d", code, preconditionExit)
					}
					if strings.ContainsAny(out, "\xff") {
						t.Fatalf("output echoes the input")
					}
					// The refusal must name the variable that is missing, not another.
					if want := name + " is empty, blank or not valid UTF-8"; !strings.Contains(out, want) {
						t.Fatalf("refusal does not say %q:\n%s", want, out)
					}
				})
			}
		}
	}
}

// ISO_SHA256 must be 64 lowercase hex digits; anything else is refused before
// osvm runs, and the refusal names the variable.
func TestImageISOSHA256Format(t *testing.T) {
	bad := map[string]string{
		"too short":         "ab",
		"63 digits":         goodSHA[:63],
		"65 digits":         goodSHA + "a",
		"upper case":        strings.ToUpper(goodSHA),
		"0x prefix":         "0x" + goodSHA[2:],
		"not hex":           strings.Repeat("g", 64),
		"trailing newline":  goodSHA + "\n",
		"leading space":     " " + goodSHA,
		"sha256 prefix":     "sha256:" + goodSHA,
		"embedded newline":  goodSHA[:32] + "\n" + goodSHA[32:],
		"multiline pattern": goodSHA + "\n" + goodSHA,
	}
	for _, tg := range []target{build, confirm} {
		for label, value := range bad {
			t.Run(tg.task+"/"+label, func(t *testing.T) {
				code, out := run(t, tg, "ISO_SHA256", value)
				if code != preconditionExit {
					t.Fatalf("exit %d, want %d\n%s", code, preconditionExit, out)
				}
				if !strings.Contains(out, "ISO_SHA256 must be 64 lowercase hexadecimal characters") {
					t.Fatalf("refusal does not name ISO_SHA256:\n%s", out)
				}
			})
		}
		if code, out := run(t, tg, "ISO_SHA256", goodSHA); code != 0 {
			t.Fatalf("%s: a valid digest was refused: exit %d\n%s", tg.task, code, out)
		}
	}
}

// --cloud is passed in the same --flag=value form as the other flags.
func TestImageCloudFlagForm(t *testing.T) {
	for _, tg := range []target{build, confirm} {
		if _, out := run(t, tg, "OS_CLOUD_NAME", "a@b"); !strings.Contains(out, "--cloud='a@b'") && !strings.Contains(out, "--cloud=a@b") {
			t.Fatalf("%s: --cloud not attached to its value:\n%s", tg.task, out)
		}
	}
}

// The task is driven by its arguments only: NAME, FLAVOR and SPECIALIZED
// exported in the developer's shell must not leak into a run.
func TestRunIgnoresExportedOptionalVariables(t *testing.T) {
	t.Setenv("NAME", "leaked-name")
	t.Setenv("FLAVOR", "leaked-flavor")
	t.Setenv("SPECIALIZED", "true")
	_, out := run(t, build, "NETWORK", "n")
	for _, leak := range []string{"leaked-name", "leaked-flavor", "--specialized"} {
		if strings.Contains(out, leak) {
			t.Fatalf("exported variable leaked (%s):\n%s", leak, out)
		}
	}
}

// NAME and FLAVOR are optional, but refused when set and blank.
func TestImageOptionalVariables(t *testing.T) {
	for _, tg := range []target{build, confirm} {
		for _, name := range []string{"NAME", "FLAVOR"} {
			for _, value := range []string{"  ", "\u2800", "\xff"} {
				if code, _ := run(t, tg, name, value); code != preconditionExit {
					t.Fatalf("%s %s=%q: exit %d, want %d", tg.task, name, value, code, preconditionExit)
				}
			}
			if code, out := run(t, tg, name, "ok"); code != 0 {
				t.Fatalf("%s %s=ok: exit %d\n%s", tg.task, name, code, out)
			}
		}
	}
	for _, v := range []string{"TRUE", "1", "yes"} {
		for _, tg := range []target{build, confirm} {
			if code, _ := run(t, tg, "SPECIALIZED", v); code != preconditionExit {
				t.Fatalf("%s SPECIALIZED=%s: exit %d", tg.task, v, code)
			}
		}
	}
	if _, out := run(t, build, "ISO", "--dry-run"); !strings.Contains(out, "--iso=--dry-run") {
		t.Fatalf("ISO not attached to its flag:\n%s", out)
	}
	if code, out := run(t, build, "SPECIALIZED", "false"); code != 0 || strings.Contains(out, "--specialized") {
		t.Fatalf("SPECIALIZED=false: exit %d\n%s", code, out)
	}
	if code, out := run(t, build, "SPECIALIZED", "true"); code != 0 || !strings.Contains(out, "--specialized") {
		t.Fatalf("SPECIALIZED=true: exit %d\n%s", code, out)
	}
}

// Only the dry-run task passes --dry-run, and only the confirm task builds.
func TestImageDryRunSplit(t *testing.T) {
	_, dry := run(t, build, "SPECIALIZED", "true")
	if !strings.Contains(dry, "--dry-run") {
		t.Fatalf("dry-run task lacks --dry-run:\n%s", dry)
	}
	_, built := run(t, confirm, "SPECIALIZED", "true")
	if strings.Contains(built, "--dry-run") || !strings.Contains(built, "image-build-windows") {
		t.Fatalf("confirm task wrong:\n%s", built)
	}
}

// The checks that predate the UTF-8 one still hold.
func TestBlankIsRefused(t *testing.T) {
	blank := map[string]string{
		"empty":       "",
		"spaces":      "   ",
		"tab":         "\t",
		"zero-width":  "\u200b",
		"braille":     "\u2800",
		"mark only":   "\u0301",
		"hangul fill": "\u3164",
	}
	for _, v := range variables {
		for label, value := range blank {
			t.Run(v.name+"/"+label, func(t *testing.T) {
				if code, _ := run(t, v.on, v.name, value); code != preconditionExit {
					t.Fatalf("exit %d, want %d (precondition refusal)", code, preconditionExit)
				}
			})
		}
	}
}
