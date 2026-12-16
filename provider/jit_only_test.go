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
	"context"
	"strings"
	"testing"

	"github.com/cloudbase/garm-provider-common/params"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sentinel = "SENTINEL-SECRET-do-not-leak"

// secretBootstrap carries the sentinel in the instance token, the only secret
// a bootstrap holds (the GitHub registration token and the Windows logon
// password are produced at boot, so the non-JIT leak is asserted through the
// command-line markers they travel on).
func secretBootstrap(os params.OSType, jit bool) *machineSpec {
	spec := linuxSpec(false)
	spec.BootstrapParams.OSType = os
	spec.BootstrapParams.JitConfigEnabled = jit
	spec.BootstrapParams.InstanceToken = sentinel
	if os == params.Windows {
		spec.Tools.OS = Ptr("win")
		spec.Tools.Filename = Ptr("runner.zip")
	}
	return spec
}

func TestComposeUserDataJITHasNoTokenOnCommandLine(t *testing.T) {
	for _, os := range []params.OSType{params.Linux, params.Windows} {
		t.Run(string(os), func(t *testing.T) {
			udata, err := secretBootstrap(os, true).ComposeUserData()
			require.NoError(t, err)
			s := string(udata)
			assert.NotContains(t, s, "--token")
			assert.NotContains(t, s, "--windowslogonpassword")
			assert.NotContains(t, s, "GithubRegistrationToken")
			assert.NotContains(t, s, "config.cmd")
			assert.NotContains(t, s, "config.sh")
			// The instance token is the callback bearer, never an argument
			// of the runner configuration commands.
			for _, line := range strings.Split(s, "\n") {
				if strings.Contains(line, sentinel) {
					assert.NotContains(t, line, "config.")
				}
			}
		})
	}
}

func TestComposeUserDataRefusesNonJIT(t *testing.T) {
	for _, os := range []params.OSType{params.Linux, params.Windows} {
		t.Run(string(os), func(t *testing.T) {
			udata, err := secretBootstrap(os, false).ComposeUserData()
			require.ErrorIs(t, err, errJITRequired)
			assert.Empty(t, udata)
		})
	}
}

// A non-JIT bootstrap must be refused before any OpenStack call: the provider
// below has no client at all, so a single Nova lookup would panic.
func TestCreateInstanceRefusesNonJITBeforeNova(t *testing.T) {
	for _, os := range []params.OSType{params.Linux, params.Windows} {
		t.Run(string(os), func(t *testing.T) {
			p := &openstackProvider{}
			_, err := p.CreateInstance(context.Background(), params.BootstrapInstance{
				Name:             "r",
				OSType:           os,
				InstanceToken:    sentinel,
				JitConfigEnabled: false,
			})
			require.ErrorIs(t, err, errJITRequired)
			assert.NotContains(t, err.Error(), sentinel)
		})
	}
}
