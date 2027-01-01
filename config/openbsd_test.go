//go:build testing

package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

var testSum = strings.Repeat("a1", 32)

func TestOpenBSDRunnerValidate(t *testing.T) {
	ok := "https://example.org:8443/dl/binary-openbsd-amd64.tar.gz"
	assert.NoError(t, OpenBSDRunner{URL: ok, SHA256: testSum}.Validate())
	for _, url := range []string{
		"",
		"http://example.org/a.tar.gz",
		"https://example.org",
		"https://user:secret@example.org/a.tar.gz",
		"https://example.org/a.tar.gz?token=secret",
		"https://example.org/a.tar.gz#x",
		"https://example.org/a b.tar.gz",
		"https://example.org/a.tar.gz\n",
	} {
		assert.ErrorContains(t, OpenBSDRunner{URL: url, SHA256: testSum}.Validate(), "url must be", "%q", url)
	}
	for _, sum := range []string{"", testSum[1:], testSum + "a", strings.ToUpper(testSum)} {
		assert.ErrorContains(t, OpenBSDRunner{URL: ok, SHA256: sum}.Validate(), "sha256 must be", "%q", sum)
	}
}

func TestConfigValidateOpenBSDRunner(t *testing.T) {
	good := OpenBSDRunner{URL: "https://example.org/a.tar.gz", SHA256: testSum}
	config := func(arch string, runner OpenBSDRunner) *Config {
		return &Config{
			Cloud:            "mycloud",
			DefaultNetworkID: "network",
			Credentials:      Credentials{Clouds: "../testdata/clouds.yaml"},
			OpenBSDRunner:    map[string]OpenBSDRunner{arch: runner},
		}
	}
	assert.NoError(t, config("amd64", good).Validate())
	assert.NoError(t, config("arm64", good).Validate())
	assert.ErrorContains(t, config("x86_64", good).Validate(), "architecture")
	assert.ErrorContains(t, config("amd64", OpenBSDRunner{URL: good.URL}).Validate(), "openbsd_runner.amd64")
}
