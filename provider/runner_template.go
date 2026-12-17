// Copyright 2022 Cloudbase Solutions SRL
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

// The template below is adapted from CloudConfigTemplate in
// github.com/cloudbase/garm-provider-common/cloudconfig/templates.go
// (v0.1.10, Copyright 2022 Cloudbase Solutions SRL, Apache License 2.0).
// Changes: JIT only (the non-JIT branch is refused by requireJIT), and the
// instance token and the temporary download token never travel on a command
// line nor through xtrace (see the comment above linuxRunnerInstallTemplate).

package provider

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/cloudbase/garm-provider-common/params"
)

// secretTokenRe is the alphabet of the tokens we write into curl config
// files: JWTs and GitHub tokens fit, and none of its characters needs
// escaping inside a double-quoted curl config value or ends a shell heredoc.
var secretTokenRe = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]*$`)

// linuxRunnerInstallTemplate keeps the bearer tokens off every command line
// (readable by all local users in /proc/<pid>/cmdline) and out of xtrace:
//
//   - each token is written into a 0600 file under a private mktemp -d
//     directory, from a quoted heredoc: a heredoc is not an argument of any
//     process, and bash does not xtrace its body;
//   - curl reads the Authorization header from that file with
//     -K/--config ("header = ..."), so argv only carries the file name;
//   - set -x (EnableBootDebug) is switched on only after the files exist,
//     and the files are removed by an EXIT trap.
const linuxRunnerInstallTemplate = `#!/bin/bash

set -e
set -o pipefail

umask 077
SECRET_DIR="$(mktemp -d)"
trap 'rm -rf "$SECRET_DIR"' EXIT
AUTH_CFG="$SECRET_DIR/auth.curlrc"
cat > "$AUTH_CFG" <<'GARM_SECRET_EOF'
header = "Authorization: Bearer {{ .CallbackToken }}"
GARM_SECRET_EOF
DL_AUTH=()
{{- if .TempDownloadToken }}
DL_CFG="$SECRET_DIR/download.curlrc"
cat > "$DL_CFG" <<'GARM_SECRET_EOF'
header = "Authorization: Bearer {{ .TempDownloadToken }}"
GARM_SECRET_EOF
DL_AUTH=(-K "$DL_CFG")
{{- end }}

{{- if .EnableBootDebug }}
# xtrace starts here, after every secret has been written to its file.
set -x
{{- end }}

{{- if not .UseJITConfig }}
echo "non-JIT runners are not supported by this provider"
exit 1
{{- end }}

CALLBACK_URL="{{ .CallbackURL }}"
METADATA_URL="{{ .MetadataURL }}"

RUN_HOME="/home/{{ .RunnerUsername }}/actions-runner"

if [ -z "$METADATA_URL" ];then
	echo "no token is available and METADATA_URL is not set"
	exit 1
fi

function call() {
	PAYLOAD="$1"
	[[ $CALLBACK_URL =~ ^(.*)/status(/)?$ ]] || CALLBACK_URL="${CALLBACK_URL}/status"
	curl --retry 5 --retry-delay 5 --retry-connrefused --fail -s -X POST -d "${PAYLOAD}" -H 'Accept: application/json' -K "$AUTH_CFG" "${CALLBACK_URL}" || echo "failed to call home: exit code ($?)"
}

function systemInfo() {
	if [ -f "/etc/os-release" ];then
		. /etc/os-release
	fi
	OS_NAME=${NAME:-""}
	OS_VERSION=${VERSION_ID:-""}
	AGENT_ID=${1:-null}
	# strip status from the callback url
	[[ $CALLBACK_URL =~ ^(.*)/status(/)?$ ]] && CALLBACK_URL="${BASH_REMATCH[1]}" || true
	SYSINFO_URL="${CALLBACK_URL}/system-info/"
	PAYLOAD="{\"os_name\": \"$OS_NAME\", \"os_version\": \"$OS_VERSION\", \"agent_id\": $AGENT_ID}"
	curl --retry 5 --retry-delay 5 --retry-connrefused --fail -s -X POST -d "${PAYLOAD}" -H 'Accept: application/json' -K "$AUTH_CFG" "${SYSINFO_URL}" || true
}

function sendStatus() {
	MSG="$1"
	call "{\"status\": \"installing\", \"message\": \"$MSG\"}"
}

function success() {
	MSG="$1"
	ID=${2:-null}
	call "{\"status\": \"idle\", \"message\": \"$MSG\", \"agent_id\": $ID}"
}

function fail() {
	MSG="$1"
	call "{\"status\": \"failed\", \"message\": \"$MSG\"}"
	exit 1
}

function downloadAndExtractRunner() {
	sendStatus "downloading tools from {{ .DownloadURL }}"
	curl --retry 5 --retry-delay 5 --retry-connrefused --fail -L "${DL_AUTH[@]}" -o "/home/{{ .RunnerUsername }}/{{ .FileName }}" "{{ .DownloadURL }}" || fail "failed to download tools"
	mkdir -p "$RUN_HOME" || fail "failed to create actions-runner folder"
	sendStatus "extracting runner"
	tar xf "/home/{{ .RunnerUsername }}/{{ .FileName }}" -C "$RUN_HOME"/ || fail "failed to extract runner"
	chown {{ .RunnerUsername }}:{{ .RunnerGroup }} -R "$RUN_HOME"/ || fail "failed to change owner"
}

if [ ! -d "$RUN_HOME" ];then
	downloadAndExtractRunner
	sendStatus "installing dependencies"
	cd "$RUN_HOME"
	attempt=1
	while true; do
		sudo ./bin/installdependencies.sh && break
		if [ $attempt -gt 5 ];then
			fail "failed to install dependencies after $attempt attempts"
		fi
		sendStatus "failed to install dependencies (attempt $attempt): (retrying in 15 seconds)"
		attempt=$((attempt+1))
		sleep 15
	done
else
	sendStatus "using cached runner found in $RUN_HOME"
	cd "$RUN_HOME"
fi


sendStatus "configuring runner"
function getRunnerFile() {
	curl --retry 5 --retry-delay 5 \
		--retry-connrefused --fail -s \
		-X GET -H 'Accept: application/json' \
		-K "$AUTH_CFG" \
		"${METADATA_URL}/$1" -o "$2"
}

sendStatus "downloading JIT credentials"
getRunnerFile "credentials/runner" ""$RUN_HOME"/.runner" || fail "failed to get runner file"
getRunnerFile "credentials/credentials" ""$RUN_HOME"/.credentials" || fail "failed to get credentials file"
getRunnerFile "credentials/credentials_rsaparams" ""$RUN_HOME"/.credentials_rsaparams" || fail "failed to get credentials_rsaparams file"
getRunnerFile "system/service-name" ""$RUN_HOME"/.service" || fail "failed to get service name file"
sed -i 's/$/\.service/' "$RUN_HOME"/.service

SVC_NAME=$(cat "$RUN_HOME"/.service)

sendStatus "generating systemd unit file"
getRunnerFile "systemd/unit-file?runAsUser={{ .RunnerUsername }}" "$SVC_NAME" || fail "failed to get service file"
sudo mv $SVC_NAME /etc/systemd/system/ || fail "failed to move service file"
sudo chown root:root /etc/systemd/system/$SVC_NAME || fail "failed to change owner"
if [ -e "/sys/fs/selinux" ];then
	sudo chcon -h system_u:object_r:systemd_unit_file_t:s0 /etc/systemd/system/$SVC_NAME || fail "failed to change selinux context"
fi

sendStatus "enabling runner service"
cp "$RUN_HOME"/bin/runsvc.sh "$RUN_HOME"/ || fail "failed to copy runsvc.sh"
sudo systemctl daemon-reload || fail "failed to reload systemd"
sudo systemctl enable $SVC_NAME

if [ -e "/sys/fs/selinux" ];then
	sudo chcon -R -h user_u:object_r:bin_t:s0 /home/runner/ || fail "failed to change selinux context"
fi

AGENT_ID=""
if [ -f "$RUN_HOME/env.sh" ];then
	pushd $RUN_HOME
	source env.sh
	popd
fi
sudo systemctl start $SVC_NAME || fail "failed to start service"
systemInfo $AGENT_ID
success "runner successfully installed" $AGENT_ID
`

// hasOwnTemplate reports whether a pool really supplies a template. Absent,
// null, "" and whitespace-only (raw or once base64-decoded) all make
// upstream fall back to its default template, which puts the tokens on a
// command line, so they count as no template.
//
// It decodes exactly as upstream's GetSpecs does (a []byte field named
// runner_install_template, matched case-insensitively by encoding/json), so
// "[]", null, "" and a blank base64 string are all an empty template.
func hasOwnTemplate(extraSpecs json.RawMessage) bool {
	var spec struct {
		RunnerInstallTemplate []byte `json:"runner_install_template"`
	}
	if err := json.Unmarshal(extraSpecs, &spec); err != nil {
		return true // malformed: left for cloudconfig to reject
	}
	return len(bytes.TrimSpace(spec.RunnerInstallTemplate)) != 0
}

// withTokenSafeInstallTemplate returns the extra specs with our install
// template set as runner_install_template, unless the pool already provides
// one (an operator's template is theirs to keep safe). The tokens are checked
// against secretTokenRe first: they are written into curl config files.
func withTokenSafeInstallTemplate(bp params.BootstrapInstance, tools params.RunnerApplicationDownload) (json.RawMessage, error) {
	for name, tok := range map[string]string{
		"instance token":      bp.InstanceToken,
		"temp download token": tools.GetTempDownloadToken(),
	} {
		if !secretTokenRe.MatchString(tok) {
			return nil, fmt.Errorf("%s has characters outside the safe set for a curl config file", name)
		}
	}
	// hasOwnTemplate is true for anything that does not decode (cloudconfig
	// then rejects it with its own error), so what follows only sees objects
	// and null.
	if len(bp.ExtraSpecs) > 0 && hasOwnTemplate(bp.ExtraSpecs) {
		return bp.ExtraSpecs, nil
	}
	specs := map[string]json.RawMessage{}
	if len(bp.ExtraSpecs) > 0 {
		_ = json.Unmarshal(bp.ExtraSpecs, &specs) // cannot fail after the check above
	}
	// drop every spelling of the key: encoding/json matches them
	// case-insensitively, so a stale variant would compete with ours
	for k := range specs {
		if strings.EqualFold(k, "runner_install_template") {
			delete(specs, k)
		}
	}
	// a []byte field is a base64 JSON string; base64 needs no escaping
	specs["runner_install_template"] = json.RawMessage(`"` + base64.StdEncoding.EncodeToString([]byte(linuxRunnerInstallTemplate)) + `"`)
	return json.Marshal(specs)
}
