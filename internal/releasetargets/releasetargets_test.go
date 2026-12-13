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

package releasetargets

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTheRealReleaseScript(t *testing.T) {
	data, err := os.ReadFile("../../scripts/build-static.sh")
	require.NoError(t, err)
	got, err := Parse(string(data))
	require.NoError(t, err)
	assert.Equal(t, []Target{{"linux", "amd64"}, {"linux", "arm64"}, {"windows", "amd64"}}, got)
}

func TestParseDedupesAndKeepsOrder(t *testing.T) {
	got, err := Parse("GOOS=linux GOARCH=amd64 go build\nGOOS=freebsd  GOARCH=arm64 CC=x go build\nGOOS=linux GOARCH=amd64 go build\n")
	require.NoError(t, err)
	assert.Equal(t, []Target{{"linux", "amd64"}, {"freebsd", "arm64"}}, got)
}

func TestParseRefusesAScriptWithoutPlatforms(t *testing.T) {
	_, err := Parse("echo hello\n")
	require.ErrorContains(t, err, "no GOOS")
	_, err = Parse("")
	require.Error(t, err)
}

func TestCommandsAndEnv(t *testing.T) {
	tg := Target{"windows", "amd64"}
	assert.Equal(t, "windows/amd64", tg.String())
	cmds := Commands(tg)
	require.Len(t, cmds, 2)
	assert.Equal(t, "build", cmds[0][1])
	assert.Equal(t, "vet", cmds[1][1])
	assert.Equal(t, []string{"GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0"}, Env(tg))
	assert.Contains(t, Describe(tg, cmds[0]), "windows/amd64")
}
