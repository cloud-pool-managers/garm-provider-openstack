// Copyright 2027 Cloudbase Solutions SRL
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

// OpenBSD guests boot with github.com/cloud-boot/guest-init, which refuses
// cloud-config: their user data is a "#guest-init" HCL2 document.

package provider

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cloudbase/garm-provider-common/cloudconfig"
	"github.com/cloudbase/garm-provider-common/params"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	"github.com/cloudbase/garm-provider-openstack/config"
)

// osOpenBSD is not (yet) defined by garm-provider-common.
const osOpenBSD params.OSType = "openbsd"

const (
	guestInitHeader = "#guest-init\n"
	// guestInitMaxBytes is the largest document guest-init accepts
	// (hcl2eval schema.MaxInput).
	guestInitMaxBytes    = 65535
	maxPreInstallScripts = 32
	// maxPackages keeps the pkg_add argv within what guest-init accepts.
	maxPackages = 256

	openBSDStateDir = "/var/db/garm-runner"
	// openBSDConfDir is where the install template of garm looks for the
	// runner URL and sha256.
	openBSDConfDir = "/etc/garm-runner"
)

// openBSDPackageRe matches a pkg_add package name or stem, with an optional
// flavour or branch. It cannot start with "-", so it is never an option.
var openBSDPackageRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*(%[A-Za-z0-9._]+)?$`)

// openBSDTools returns the github-act-runner archive pinned in the provider
// configuration. GitHub publishes no OpenBSD runner, so the tools sent by GARM
// are never used: a Linux archive must not end up on an OpenBSD guest.
func openBSDTools(cfg *config.Config, arch params.OSArch) (params.RunnerApplicationDownload, error) {
	runner, ok := cfg.OpenBSDRunner[string(arch)]
	if !ok {
		return params.RunnerApplicationDownload{}, fmt.Errorf("openbsd runners need an [openbsd_runner.%s] section with url and sha256 in the provider configuration", arch)
	}
	if err := runner.Validate(); err != nil {
		return params.RunnerApplicationDownload{}, fmt.Errorf("invalid [openbsd_runner.%s]: %w", arch, err)
	}
	return params.RunnerApplicationDownload{
		OS:             Ptr(string(osOpenBSD)),
		Architecture:   Ptr(string(arch)),
		DownloadURL:    Ptr(runner.URL),
		Filename:       Ptr(path.Base(runner.URL)),
		SHA256Checksum: Ptr(runner.SHA256),
	}, nil
}

type guestInitFile struct {
	path        string
	content     string
	permissions string
}

// renderGuestInit writes a #guest-init document. Every value goes through the
// HCL library's string literal writer, which escapes quotes, backslashes,
// control characters and the "${" and "%{" template openers.
func renderGuestInit(files []guestInitFile, run [][]string) ([]byte, error) {
	doc := hclwrite.NewEmptyFile()
	body := doc.Body()
	for _, f := range files {
		for _, v := range []string{f.path, f.content, f.permissions} {
			if !utf8.ValidString(v) {
				return nil, errors.New("user data values must be valid UTF-8")
			}
		}
		block := body.AppendNewBlock("file", []string{f.path}).Body()
		block.SetAttributeValue("content", cty.StringVal(f.content))
		block.SetAttributeValue("permissions", cty.StringVal(f.permissions))
	}
	commands := make([]cty.Value, 0, len(run))
	for _, argv := range run {
		args := make([]cty.Value, 0, len(argv))
		for _, a := range argv {
			if !utf8.ValidString(a) {
				return nil, errors.New("user data values must be valid UTF-8")
			}
			args = append(args, cty.StringVal(a))
		}
		commands = append(commands, cty.TupleVal(args))
	}
	body.SetAttributeValue("run", cty.TupleVal(commands))

	out := append([]byte(guestInitHeader), doc.Bytes()...)
	if len(out) > guestInitMaxBytes {
		return nil, fmt.Errorf("user data is %d bytes, guest-init accepts %d", len(out), guestInitMaxBytes)
	}
	return out, nil
}

// checkCertificates accepts only PEM certificates, so that nothing else is ever
// appended to the guest's trust store.
func checkCertificates(bundle []byte) error {
	rest := bytes.TrimSpace(bundle)
	for len(rest) > 0 {
		block, next := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" || !bytes.HasPrefix(rest, []byte("-----BEGIN ")) {
			return errors.New("the CA bundle is not a list of PEM certificates")
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return fmt.Errorf("invalid certificate in the CA bundle: %w", err)
		}
		rest = bytes.TrimSpace(next)
	}
	return nil
}

// composeOpenBSDUserData renders the guest-init document: the install wrapper
// GARM sends as runner_install_template, the pinned runner URL and sha256, and
// what the pool asks to run first. The runner account is created by the install
// script without any doas rule.
func composeOpenBSDUserData(bp params.BootstrapInstance, tools params.RunnerApplicationDownload) ([]byte, error) {
	if !secretTokenRe.MatchString(bp.InstanceToken) {
		return nil, errors.New("instance token has characters outside the safe set for a curl config file")
	}
	// These end up on single lines of a shell script.
	for name, value := range map[string]string{
		"callback URL": bp.CallbackURL,
		"metadata URL": bp.MetadataURL,
		"HTTP proxy":   bp.ProxyConfig.HTTPProxy,
		"HTTPS proxy":  bp.ProxyConfig.HTTPSProxy,
		"no proxy":     bp.ProxyConfig.NoProxy,
	} {
		if strings.ContainsFunc(value, unicode.IsControl) {
			return nil, fmt.Errorf("the %s contains control characters", name)
		}
	}
	extra, err := cloudconfig.GetSpecs(bp)
	if err != nil {
		return nil, fmt.Errorf("failed to read extra specs: %w", err)
	}
	if len(bytes.TrimSpace(extra.RunnerInstallTemplate)) == 0 {
		// GARM does not pass its rendering error on, it only logs it.
		return nil, errors.New("openbsd runners need the runner_install_template that GARM sends for openbsd pools; " +
			`GARM sends none when it cannot render it, and its log says "failed to get runner install wrapper" and why`)
	}
	// The wrapper travels through JSON below, which would alter invalid UTF-8.
	if !utf8.Valid(extra.RunnerInstallTemplate) {
		return nil, errors.New("the runner_install_template must be valid UTF-8")
	}
	// GARM has already rendered its wrapper, and a "{{" found in it comes from a
	// URL or a proxy value. It is handed to the library as data of a fixed
	// template, never as template text. Marshalling bytes and strings cannot fail.
	wrapped := bp
	wrapped.ExtraSpecs, _ = json.Marshal(cloudconfig.CloudConfigSpec{
		RunnerInstallTemplate: []byte("{{ .ExtraContext.wrapper }}"),
		ExtraContext:          map[string]string{"wrapper": string(extra.RunnerInstallTemplate)},
	})
	script, err := cloudconfig.GetRunnerInstallScript(wrapped, tools, bp.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to render the install script: %w", err)
	}

	files := []guestInitFile{
		{path: openBSDConfDir + "/url", content: tools.GetDownloadURL() + "\n", permissions: "0644"},
		{path: openBSDConfDir + "/sha256", content: tools.GetSHA256Checksum() + "\n", permissions: "0644"},
		{path: openBSDStateDir + "/bootstrap.sh", content: string(script), permissions: "0700"},
	}
	var run [][]string

	if len(bytes.TrimSpace(bp.CACertBundle)) > 0 {
		if err := checkCertificates(bp.CACertBundle); err != nil {
			return nil, err
		}
		caFile := openBSDConfDir + "/ca.pem"
		files = append(files, guestInitFile{path: caFile, content: string(bp.CACertBundle) + "\n", permissions: "0644"})
		// The marker names the bundle, so a second run adds nothing and a new
		// bundle is still added. It holds only hexadecimal digits from input.
		marker := fmt.Sprintf("# garm-runner CA %x", sha256.Sum256(bp.CACertBundle))
		run = append(run, []string{"/bin/sh", "-c", "grep -qxF '" + marker + "' /etc/ssl/cert.pem || { echo '" + marker + "'; cat " + caFile + "; } >> /etc/ssl/cert.pem"})
	}

	if packages := bp.UserDataOptions.ExtraPackages; len(packages) > 0 {
		if len(packages) > maxPackages {
			return nil, fmt.Errorf("too many extra_packages: %d, at most %d", len(packages), maxPackages)
		}
		for _, p := range packages {
			if !openBSDPackageRe.MatchString(p) {
				return nil, fmt.Errorf("invalid package name: %q", p)
			}
		}
		run = append(run, append([]string{"/usr/sbin/pkg_add", "-I"}, packages...))
	}

	if len(extra.PreInstallScripts) > maxPreInstallScripts {
		return nil, fmt.Errorf("too many pre_install_scripts: %d, at most %d", len(extra.PreInstallScripts), maxPreInstallScripts)
	}
	names := make([]string, 0, len(extra.PreInstallScripts))
	for name := range extra.PreInstallScripts {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		// The name chosen by the pool never becomes a path.
		file := fmt.Sprintf("%s/pre-install/%02d", openBSDStateDir, i)
		files = append(files, guestInitFile{path: file, content: string(extra.PreInstallScripts[name]), permissions: "0700"})
		run = append(run, []string{file})
	}

	run = append(run, []string{"/bin/sh", openBSDStateDir + "/bootstrap.sh"})
	return renderGuestInit(files, run)
}
