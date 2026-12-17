// Copyright 2026 Cloudbase Solutions SRL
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

package provider

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudbase/garm-provider-common/params"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

const (
	dlSentinel   = "SENTINEL-DOWNLOAD-do-not-leak"
	heredocStart = "<<'GARM_SECRET_EOF'"
	heredocEnd   = "GARM_SECRET_EOF"
)

// installScript renders the Linux user data and returns the decoded
// /install_runner.sh.
func installScript(t *testing.T, spec *machineSpec) string {
	t.Helper()
	udata, err := spec.ComposeUserData()
	require.NoError(t, err)
	var doc struct {
		WriteFiles []struct {
			Path    string `yaml:"path"`
			Content string `yaml:"content"`
		} `yaml:"write_files"`
	}
	require.NoError(t, yaml.Unmarshal(udata, &doc))
	for _, f := range doc.WriteFiles {
		if f.Path == "/install_runner.sh" {
			b, err := base64.StdEncoding.DecodeString(f.Content)
			require.NoError(t, err)
			return string(b)
		}
	}
	t.Fatal("no /install_runner.sh in the user data")
	return ""
}

func secretLinux(debug bool) *machineSpec {
	spec := secretBootstrap(params.Linux, true)
	spec.Tools.TempDownloadToken = Ptr(dlSentinel)
	spec.BootstrapParams.UserDataOptions.EnableBootDebug = debug
	return spec
}

// scan walks the script and reports, per line, whether it sits inside a
// secret heredoc body and whether xtrace is on (set -x seen, not yet set +x).
func scan(script string, visit func(line string, inHeredoc, xtrace bool)) {
	inHeredoc, xtrace := false, false
	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		visit(line, inHeredoc, xtrace)
		switch {
		case inHeredoc && trimmed == heredocEnd:
			inHeredoc = false
		case !inHeredoc && strings.Contains(line, heredocStart):
			inHeredoc = true
		case !inHeredoc && trimmed == "set -x":
			xtrace = true
		case !inHeredoc && trimmed == "set +x":
			xtrace = false
		}
	}
}

func TestLinuxInstallScriptKeepsTokensOffArgv(t *testing.T) {
	for _, debug := range []bool{false, true} {
		script := installScript(t, secretLinux(debug))
		heredocs := 0
		scan(script, func(line string, inHeredoc, xtrace bool) {
			secret := strings.Contains(line, sentinel) || strings.Contains(line, dlSentinel)
			if inHeredoc {
				// a heredoc body is not an argument; xtrace must be off
				assert.False(t, xtrace, "secret heredoc under xtrace: %q", line)
				if secret {
					heredocs++
				}
				return
			}
			assert.False(t, secret, "secret outside a heredoc: %q", line)
			assert.NotContains(t, line, "BEARER_TOKEN")
			assert.NotContains(t, line, "Authorization: Bearer", "header on a command line: %q", line)
			assert.NotContains(t, line, "TempDownloadToken")
		})
		assert.Equal(t, 2, heredocs, "one heredoc per token")
	}
}

func TestLinuxInstallScriptCurlReadsHeaderFromFile(t *testing.T) {
	script := installScript(t, secretLinux(true))
	for _, line := range strings.Split(script, "\n") {
		if strings.Contains(line, "curl ") && !strings.Contains(line, "-K") {
			continue // the multi-line getRunnerFile carries -K on a later line
		}
		if strings.Contains(line, "curl ") {
			assert.Contains(t, line, `-K "$`, "curl takes its header from a file: %q", line)
		}
	}
	assert.Contains(t, script, `-K "$AUTH_CFG"`)
	assert.Contains(t, script, `DL_AUTH=(-K "$DL_CFG")`)
	assert.Contains(t, script, "trap 'rm -rf \"$SECRET_DIR\"' EXIT")
	assert.Contains(t, script, "umask 077")
}

func TestLinuxInstallScriptXtraceStartsAfterSecrets(t *testing.T) {
	script := installScript(t, secretLinux(true))
	x := strings.Index(script, "\nset -x\n")
	require.Greater(t, x, 0, "boot debug must enable xtrace")
	assert.Less(t, strings.LastIndex(script, heredocEnd), x, "set -x precedes a secret write")
	assert.NotContains(t, installScript(t, secretLinux(false)), "set -x")
}

func TestLinuxInstallScriptNoDownloadToken(t *testing.T) {
	spec := secretLinux(false)
	spec.Tools.TempDownloadToken = nil
	script := installScript(t, spec)
	assert.NotContains(t, script, "DL_CFG")
	assert.Contains(t, script, "DL_AUTH=()")
}

func TestLinuxInstallScriptIsValidBash(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	for _, debug := range []bool{false, true} {
		cmd := exec.Command(bash, "-n")
		cmd.Stdin = strings.NewReader(installScript(t, secretLinux(debug)))
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
}

// The header file format the template writes must be what curl -K reads.
func TestCurlConfigHeaderReachesServer(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("no curl")
	}
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
	}))
	defer srv.Close()
	cfg := filepath.Join(t.TempDir(), "auth.curlrc")
	require.NoError(t, os.WriteFile(cfg, []byte("header = \"Authorization: Bearer "+sentinel+"\"\n"), 0o600))
	out, err := exec.Command(curl, "-q", "-s", "--fail", "-K", cfg, srv.URL).CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Equal(t, "Bearer "+sentinel, got)
}

func TestLinuxInstallScriptIsJITOnly(t *testing.T) {
	script := installScript(t, secretLinux(false))
	assert.NotContains(t, script, "config.sh")
	assert.NotContains(t, script, "runner-registration-token")
}

func TestLinuxRefusesUnsafeTokenCharacters(t *testing.T) {
	for _, bad := range []string{"a\"b", "a\\b", "a\nb", "a b", "x\nGARM_SECRET_EOF\nid"} {
		spec := secretLinux(false)
		spec.BootstrapParams.InstanceToken = bad
		_, err := spec.ComposeUserData()
		require.Error(t, err, "instance token %q", bad)
		assert.NotContains(t, err.Error(), bad)

		spec = secretLinux(false)
		spec.Tools.TempDownloadToken = Ptr(bad)
		_, err = spec.ComposeUserData()
		require.Error(t, err, "download token %q", bad)
	}
}

func TestLinuxKeepsOperatorTemplate(t *testing.T) {
	spec := secretLinux(false)
	own := "#!/bin/bash\necho operator template"
	raw, err := json.Marshal(map[string]any{"runner_install_template": base64.StdEncoding.EncodeToString([]byte(own))})
	require.NoError(t, err)
	spec.BootstrapParams.ExtraSpecs = raw
	assert.Equal(t, own, installScript(t, spec))
}

// null, "" and whitespace make upstream use its default template (tokens in
// argv), so they must not count as an operator template.
func TestLinuxEmptyOperatorTemplateUsesOurs(t *testing.T) {
	blank := base64.StdEncoding.EncodeToString([]byte(" \n\t"))
	for name, v := range map[string]string{
		"null":         `null`,
		"empty":        `""`,
		"base64 blank": `"` + blank + `"`,
	} {
		t.Run(name, func(t *testing.T) {
			spec := secretLinux(false)
			spec.BootstrapParams.ExtraSpecs = json.RawMessage(`{"runner_install_template":` + v + `}`)
			script := installScript(t, spec)
			assert.Contains(t, script, `-K "$AUTH_CFG"`)
			assert.NotContains(t, script, "BEARER_TOKEN")
		})
	}
}

// "[]" decodes to an empty []byte upstream, so it falls back to the default
// template: it must count as no template, like a key spelled in another case.
func TestLinuxArrayAndOtherCaseTemplateKey(t *testing.T) {
	blank := base64.StdEncoding.EncodeToString([]byte(" \n"))
	own := "#!/bin/bash\necho operator template"
	ownB64 := base64.StdEncoding.EncodeToString([]byte(own))
	for name, tc := range map[string]struct {
		specs string
		ours  bool
	}{
		"empty array":         {`{"runner_install_template":[]}`, true},
		"other-case empty":    {`{"Runner_Install_Template":""}`, true},
		"other-case array":    {`{"RUNNER_INSTALL_TEMPLATE":[]}`, true},
		"other-case blank":    {`{"Runner_Install_Template":"` + blank + `"}`, true},
		"other-case operator": {`{"Runner_Install_Template":"` + ownB64 + `"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			spec := secretLinux(false)
			spec.BootstrapParams.ExtraSpecs = json.RawMessage(tc.specs)
			script := installScript(t, spec)
			if tc.ours {
				assert.Contains(t, script, `-K "$AUTH_CFG"`)
				assert.NotContains(t, script, "BEARER_TOKEN")
			} else {
				assert.Equal(t, own, script)
			}
		})
	}
}

func TestHasOwnTemplate(t *testing.T) {
	real := base64.StdEncoding.EncodeToString([]byte("#!/bin/bash\necho hi"))
	cases := map[string]bool{
		`{}`:                                         false,
		`{"a":1}`:                                    false,
		`{"runner_install_template":null}`:           false,
		`{"runner_install_template":""}`:             false,
		`{"runner_install_template":"  "}`:           true, // not base64: upstream errors
		`{"runner_install_template":[]}`:             false,
		`{"RUNNER_install_template":[]}`:             false,
		`{"runner_install_template":"` + real + `"}`: true,
		`{"Runner_Install_Template":"` + real + `"}`: true,
		`{"runner_install_template":"not base64 !"}`: true, // cloudconfig rejects it
		`{"runner_install_template":123}`:            true,
		`{not json`:                                  true,
	}
	for raw, want := range cases {
		assert.Equal(t, want, hasOwnTemplate(json.RawMessage(raw)), "raw %q", raw)
	}
}

// parsedUserData returns the write_files entry and the runcmd list.
func parsedUserData(t *testing.T, spec *machineSpec) (perm, owner string, runcmd []string) {
	t.Helper()
	udata, err := spec.ComposeUserData()
	require.NoError(t, err)
	var doc struct {
		WriteFiles []struct {
			Path        string `yaml:"path"`
			Owner       string `yaml:"owner"`
			Permissions string `yaml:"permissions"`
		} `yaml:"write_files"`
		RunCmd []string `yaml:"runcmd"`
	}
	require.NoError(t, yaml.Unmarshal(udata, &doc))
	for _, f := range doc.WriteFiles {
		if f.Path == "/install_runner.sh" {
			return f.Permissions, f.Owner, doc.RunCmd
		}
	}
	t.Fatal("no /install_runner.sh in the user data")
	return
}

func TestLinuxInstallScriptIsPrivate(t *testing.T) {
	for _, updates := range []bool{false, true} {
		spec := secretLinux(false)
		spec.DisableUpdates = updates
		perm, owner, cmds := parsedUserData(t, spec)
		assert.Equal(t, "0700", perm)
		assert.Equal(t, "root:root", owner, "runner does not exist yet when write_files runs")
		chown, su, rm := -1, -1, -1
		for i, c := range cmds {
			switch c {
			case "chown runner:runner /install_runner.sh":
				chown = i
			case "su -l -c /install_runner.sh runner":
				su = i
			case "rm -f /install_runner.sh":
				rm = i
			}
		}
		require.NotEqual(t, -1, chown, "runcmd %v", cmds)
		assert.Equal(t, chown+1, su, "chown must come right before su")
		assert.Greater(t, rm, su)
	}
}

func TestWithPrivateInstallScriptFailsClosed(t *testing.T) {
	for name, doc := range map[string]string{
		"bad yaml":   "a: [",
		"no file":    "runcmd:\n- su -l -c /install_runner.sh runner\n",
		"no su":      "write_files:\n- path: /install_runner.sh\n  permissions: '755'\n",
		"other file": "write_files:\n- path: /other\n  permissions: '755'\nruncmd:\n- su -l -c /install_runner.sh runner\n",
	} {
		_, err := withPrivateInstallScript(doc)
		assert.Error(t, err, name)
		if name == "bad yaml" {
			assert.Contains(t, err.Error(), "parsing cloud-config")
		}
	}

	oldPrivate := privateInstallScript
	privateInstallScript = func(string) (string, error) { return "", assert.AnError }
	_, err := secretLinux(false).ComposeUserData()
	privateInstallScript = oldPrivate
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to restrict the install script")
	ok := "write_files:\n- path: /install_runner.sh\n  permissions: '755'\nruncmd:\n- su -l -c /install_runner.sh runner\n"
	out, err := withPrivateInstallScript(ok)
	require.NoError(t, err)
	assert.Contains(t, out, "chown runner:runner /install_runner.sh")
	assert.Contains(t, out, `"0700"`)

	old := marshalYAML
	defer func() { marshalYAML = old }()
	marshalYAML = func(interface{}) ([]byte, error) { return nil, assert.AnError }
	_, err = withPrivateInstallScript(ok)
	assert.Error(t, err)
}

func TestLinuxKeepsOtherExtraSpecs(t *testing.T) {
	bp := secretLinux(false).BootstrapParams
	bp.ExtraSpecs = json.RawMessage(`{"extra_context":{"k":"v"}}`)
	out, err := withTokenSafeInstallTemplate(bp, params.RunnerApplicationDownload{})
	require.NoError(t, err)
	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Contains(t, got, "extra_context")
	assert.Contains(t, got, "runner_install_template")

	// a blank key in another case is replaced, not left to compete with ours
	bp.ExtraSpecs = json.RawMessage(`{"Runner_Install_Template":[],"RUNNER_INSTALL_TEMPLATE":""}`)
	out, err = withTokenSafeInstallTemplate(bp, params.RunnerApplicationDownload{})
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Len(t, got, 1)
	assert.Contains(t, got, "runner_install_template")

	bp.ExtraSpecs = json.RawMessage(`{not json`)
	out, err = withTokenSafeInstallTemplate(bp, params.RunnerApplicationDownload{})
	require.NoError(t, err)
	assert.Equal(t, bp.ExtraSpecs, out, "invalid specs are left for cloudconfig to reject")
}

func TestWindowsUserDataUnchangedByInstallTemplate(t *testing.T) {
	udata, err := secretBootstrap(params.Windows, true).ComposeUserData()
	require.NoError(t, err)
	assert.NotContains(t, string(udata), "GARM_SECRET_EOF")
}
