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

// Command console prints the tail of the Nova console log of one server
// (task cloud:console). Credentials come from the clouds.yaml entry named by
// --cloud, as for osvm, through gophercloud's clientconfig; that library may
// also read OS_* variables of the caller's environment to complete or override
// the entry. This program itself takes no secret on its command line and
// never prints one. Error texts are sanitised and capped before printing.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/utils/v2/openstack/clientconfig"

	"github.com/cloudbase/garm-provider-openstack/internal/console"
)

func main() {
	cloud := flag.String("cloud", "", "clouds.yaml entry to use")
	name := flag.String("name", "", "server name or id")
	lines := flag.Int("lines", console.DefaultLines, fmt.Sprintf("number of log lines (1..%d)", console.MaxLines))
	flag.Parse()

	// Every argument is checked before the first request, authentication included.
	if err := check(*cloud, *name, *lines); err != nil {
		fmt.Fprintln(os.Stderr, "console:", err)
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := connect(ctx, *cloud, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "console: compute client:", console.ErrorText(err))
		os.Exit(1)
	}
	if err := console.Run(ctx, c, *name, *lines, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "console:", console.ErrorText(err))
		os.Exit(1)
	}
}

// missingCA is a clientconfig.YAMLOptsBuilder (requests.go:89, used through
// ClientOpts.YAMLOpts at :84 and GetCloudFromYAML :195-201) that blanks the
// cacert path of every entry whose file does not exist, and says so once.
type missingCA struct {
	clientconfig.YAMLOpts
	warn io.Writer
	seen map[string]bool // clientconfig loads the file more than once
}

func (m missingCA) LoadCloudsYAML() (map[string]clientconfig.Cloud, error) {
	clouds, err := m.YAMLOpts.LoadCloudsYAML()
	if err != nil {
		return nil, err
	}
	return m.blank(clouds), nil
}

// GetCloudFromYAML merges clouds-public.yaml (requests.go:247) and secure.yaml
// (:266) after clouds.yaml, so a cacert may come from either.
func (m missingCA) LoadSecureCloudsYAML() (map[string]clientconfig.Cloud, error) {
	clouds, err := m.YAMLOpts.LoadSecureCloudsYAML()
	if err != nil {
		return nil, err
	}
	return m.blank(clouds), nil
}

func (m missingCA) LoadPublicCloudsYAML() (map[string]clientconfig.Cloud, error) {
	clouds, err := m.YAMLOpts.LoadPublicCloudsYAML()
	if err != nil {
		return nil, err
	}
	return m.blank(clouds), nil
}

func (m missingCA) blank(clouds map[string]clientconfig.Cloud) map[string]clientconfig.Cloud {
	for k, c := range clouds {
		if c.CACertFile != "" && absent(c.CACertFile) {
			if !m.seen[c.CACertFile] {
				m.seen[c.CACertFile] = true
				warnMissing(m.warn, c.CACertFile)
			}
			c.CACertFile = ""
			clouds[k] = c
		}
	}
	return clouds
}

// unsetenv is a seam so a test can force the failure of the unset.
var unsetenv = os.Unsetenv

var currentUser = user.Current

// homeDir is a seam: os/user may read the passwd database, not $HOME.
var homeDir = func() (string, error) {
	u, err := currentUser()
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}

// absent reports a file that certainly does not exist; any other stat error
// (permission, I/O) is left to clientconfig, which then fails. The path is
// resolved as gophercloud's pathOrContents does (utils/v2/internal/util.go:
// 90-102): "~" is the home directory, "~/x" is under it, "~x" stays literal.
// Inline PEM is never reported absent.
func absent(path string) bool {
	// Inline PEM: pathOrContents takes any value that is not a file as the
	// contents (util.go:112). Stat alone cannot tell it, because base64 holds
	// "/" and on Linux each short piece is then a plain ENOENT.
	if strings.Contains(path, "-----BEGIN") {
		return false
	}
	if path[0] == '~' {
		h, err := homeDir()
		if err != nil {
			return false
		}
		if len(path) == 1 {
			path = h
		} else if strings.HasPrefix(path, "~/") {
			path = filepath.Join(h, path[2:])
		}
	}
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}

func warnMissing(w io.Writer, path string) {
	fmt.Fprintf(w, "console: warning: cacert %s not found; ignoring it\n", console.ErrorText(errors.New(path)))
}

// connect builds the compute client with clientconfig.NewServiceClient, so the
// region (OS_REGION_NAME, then the entry), the interface, verify, client
// certificate and an existing cacert keep clientconfig's semantics. One case
// differs: a cacert file (entry or OS_CACERT) that does not exist is dropped
// with a warning on warn, and verification stays on with whatever other CA
// source remains (OS_CACERT, else the system roots).
// A cacert that exists but is unreadable or malformed still fails.
//
// OS_CACERT is read by clientconfig through os.Getenv (utils/v2/env), and an
// entry's cacert overrides it (requests.go:757-763), so it cannot be blanked
// from a hook. When it names a missing file it is unset in THIS process only
// (a process environment is private to it; no other process sees the change).
func connect(ctx context.Context, cloud string, warn io.Writer) (*gophercloud.ServiceClient, error) {
	if p := os.Getenv("OS_CACERT"); p != "" && absent(p) {
		warnMissing(warn, p)
		if err := unsetenv("OS_CACERT"); err != nil {
			return nil, err
		}
	}
	return clientconfig.NewServiceClient(ctx, "compute", &clientconfig.ClientOpts{
		Cloud:    cloud,
		YAMLOpts: missingCA{warn: warn, seen: map[string]bool{}},
	})
}

func check(cloud, name string, lines int) error {
	if cloud == "" {
		return fmt.Errorf("--cloud is required")
	}
	if err := console.ValidateName(name); err != nil {
		return err
	}
	return console.ValidateLines(lines)
}
