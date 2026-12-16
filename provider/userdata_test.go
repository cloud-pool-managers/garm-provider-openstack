package provider

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudbase/garm-provider-common/params"
	"github.com/stretchr/testify/assert"
	"gopkg.in/yaml.v2"
)

func bootCmds(t *testing.T, udata string) []string {
	t.Helper()
	assert.True(t, strings.HasPrefix(udata, "#cloud-config\n"), udata)
	var doc struct {
		BootCmd []string `yaml:"bootcmd"`
	}
	assert.NoError(t, yaml.Unmarshal([]byte(udata), &doc))
	return doc.BootCmd
}

func TestWithQuiescedAptAddsBootcmd(t *testing.T) {
	out, err := withQuiescedApt("#cloud-config\npackage_upgrade: false\n")
	assert.NoError(t, err)
	assert.Equal(t, []string{quiesceAptBootCmd}, bootCmds(t, out))
	assert.Contains(t, out, "package_upgrade: false")
}

func TestWithQuiescedAptRunsBeforeExistingBootcmd(t *testing.T) {
	out, err := withQuiescedApt("#cloud-config\nbootcmd:\n- echo proxy\npackage_upgrade: false\n")
	assert.NoError(t, err)
	assert.Equal(t, []string{quiesceAptBootCmd, "echo proxy"}, bootCmds(t, out))
}

func TestWithQuiescedAptNullBootcmd(t *testing.T) {
	out, err := withQuiescedApt("#cloud-config\nbootcmd:\n")
	assert.NoError(t, err)
	assert.Equal(t, []string{quiesceAptBootCmd}, bootCmds(t, out))
}

func TestWithQuiescedAptErrors(t *testing.T) {
	_, err := withQuiescedApt("a: [unterminated")
	assert.ErrorContains(t, err, "parsing cloud-config")

	_, err = withQuiescedApt("bootcmd: not-a-list\n")
	assert.ErrorContains(t, err, "expected a list")
}

func TestWithQuiescedAptMarshalError(t *testing.T) {
	orig := marshalYAML
	t.Cleanup(func() { marshalYAML = orig })
	marshalYAML = func(interface{}) ([]byte, error) { return nil, errors.New("boom") }
	_, err := withQuiescedApt("a: 1\n")
	assert.ErrorContains(t, err, "serializing cloud-config")
}

func TestComposeUserDataBadExtraSpecs(t *testing.T) {
	spec := linuxSpec(true)
	spec.BootstrapParams.ExtraSpecs = []byte("not json")
	_, err := spec.ComposeUserData()
	assert.ErrorContains(t, err, "failed to generate userdata")
}

func TestQuiesceAptBootCmdIsValidShell(t *testing.T) {
	out, err := exec.Command("sh", "-n", "-c", quiesceAptBootCmd).CombinedOutput()
	assert.NoError(t, err, string(out))
}

// cloud-init writes the whole bootcmd list into one script and runs it once
// with sh, so the quiesce block must not end that script (no exit) and must
// let the commands after it run.
func TestQuiesceAptBootCmdLetsNextCommandRun(t *testing.T) {
	assert.NotContains(t, quiesceAptBootCmd, "exit")
	marker := filepath.Join(t.TempDir(), "reached")
	script := "systemctl() { :; }\npkill() { :; }\npgrep() { return 1; }\n" +
		quiesceAptBootCmd + "\ntouch " + marker + "\n"
	out, err := exec.Command("sh", "-c", script).CombinedOutput()
	assert.NoError(t, err, string(out))
	_, statErr := os.Stat(marker)
	assert.NoError(t, statErr, "the command after the quiesce block did not run")
}

func TestQuiesceAptBootCmdUnits(t *testing.T) {
	for _, unit := range []string{
		"apt-daily.timer", "apt-daily-upgrade.timer", "unattended-upgrades.service",
		"mask --now", "pkill -TERM -x unattended-upgr",
	} {
		assert.Contains(t, quiesceAptBootCmd, unit)
	}
}

func linuxSpec(disable bool) *machineSpec {
	return &machineSpec{
		DisableUpdates: disable,
		Tools: params.RunnerApplicationDownload{
			OS:                Ptr("linux"),
			Architecture:      Ptr("x64"),
			DownloadURL:       Ptr("http://test.com"),
			Filename:          Ptr("runner.tar.gz"),
			SHA256Checksum:    Ptr("sha256:1123"),
			TempDownloadToken: Ptr("test-token"),
		},
		BootstrapParams: params.BootstrapInstance{
			Name:             "runner",
			InstanceToken:    "tok",
			OSType:           params.Linux,
			OSArch:           params.Amd64,
			CallbackURL:      "http://garm/callback",
			MetadataURL:      "http://garm/metadata",
			JitConfigEnabled: true,
			ProxyConfig:      params.ProxyConfig{HTTPProxy: "http://proxy:3128"},
		},
	}
}

func TestComposeUserDataDisableUpdatesLinux(t *testing.T) {
	udata, err := linuxSpec(true).ComposeUserData()
	assert.NoError(t, err)
	cmds := bootCmds(t, string(udata))
	if assert.Len(t, cmds, 2, "quiesce script then the proxy bootcmd") {
		assert.Equal(t, quiesceAptBootCmd, cmds[0])
		assert.Contains(t, cmds[1], "proxy:3128")
	}
}

func TestComposeUserDataUpdatesEnabledLinux(t *testing.T) {
	udata, err := linuxSpec(false).ComposeUserData()
	assert.NoError(t, err)
	for _, c := range bootCmds(t, string(udata)) {
		assert.NotEqual(t, quiesceAptBootCmd, c)
	}
}

func TestComposeUserDataDisableUpdatesWindowsUntouched(t *testing.T) {
	spec := linuxSpec(true)
	spec.BootstrapParams.OSType = params.Windows
	spec.Tools.OS = Ptr("win")
	udata, err := spec.ComposeUserData()
	assert.NoError(t, err)
	assert.NotContains(t, string(udata), "unattended-upgr")
}

func TestComposeUserDataQuiesceError(t *testing.T) {
	orig := quiesceApt
	t.Cleanup(func() { quiesceApt = orig })
	quiesceApt = func(string) (string, error) { return "", errors.New("boom") }
	_, err := linuxSpec(true).ComposeUserData()
	assert.ErrorContains(t, err, "failed to disable background apt jobs")
}

func TestComposeUserDataUnsupportedOS(t *testing.T) {
	spec := linuxSpec(true)
	spec.BootstrapParams.OSType = params.OSType("plan9")
	_, err := spec.ComposeUserData()
	assert.ErrorContains(t, err, "unsupported OS type")
}
