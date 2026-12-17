package provider

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v2"
)

const cloudConfigHeader = "#cloud-config"

// quiesceAptBootCmd stops the Debian/Ubuntu background apt jobs.
//
// cloud-init's package_update/package_upgrade (what disable_updates already
// turns off) is not the only thing that takes the dpkg lock on a fresh image:
// apt-daily.timer and apt-daily-upgrade.timer are Persistent, so systemd fires
// them at first boot, and unattended-upgrades then holds
// /var/lib/dpkg/lock-frontend while the first workflow step runs apt-get.
//
// Ordering: cloud-init documents bootcmd as running "very early in the boot
// process, only slightly after a boothook would run" (module frequency
// "always"), which is the earliest point userdata can act. It can still be
// late for a timer unit already started by systemd, so the script masks the
// units (so nothing restarts them), stops them, TERMs a job that is already
// running (unattended-upgrade finishes the dpkg call in flight on SIGTERM)
// and waits, bounded, until it is gone.
const quiesceAptBootCmd = `if command -v systemctl >/dev/null 2>&1; then
  systemctl mask --now apt-daily.timer apt-daily-upgrade.timer apt-daily.service apt-daily-upgrade.service unattended-upgrades.service >/dev/null 2>&1 || true
fi
pkill -TERM -x unattended-upgr >/dev/null 2>&1 || true
pkill -TERM -x apt.systemd.dai >/dev/null 2>&1 || true
i=0
while { pgrep -x unattended-upgr || pgrep -x apt.systemd.dai; } >/dev/null 2>&1 && [ "$i" -lt 120 ]; do
  sleep 1
  i=$((i + 1))
done`

const (
	installScriptPath = "/install_runner.sh"
	installScriptSu   = "su -l -c /install_runner.sh runner"
	installScriptChwn = "chown runner:runner /install_runner.sh"
)

// withPrivateInstallScript makes /install_runner.sh readable by root and the
// runner user only. Upstream writes it 0755 root:root, and the script embeds
// the bearer tokens, so any local user could read them.
//
// The file is written 0700 root:root, and a runcmd entry hands it to runner
// just before the su that runs it. The chown cannot be a write_files owner:
// in the stock cloud.cfg write-files runs in the init stage before
// users-groups creates runner (an unknown owner makes cloud-init keep root),
// while runcmd runs in the final stage, after the user exists. Mode 0700
// owned by runner lets "su -l runner" read and execute it.
//
// It fails closed: a document that lacks the file or the su entry is refused.
func withPrivateInstallScript(udata string) (string, error) {
	var doc yaml.MapSlice
	if err := yaml.Unmarshal([]byte(udata), &doc); err != nil {
		return "", fmt.Errorf("parsing cloud-config: %w", err)
	}
	fileDone, cmdDone := false, false
	for i, item := range doc {
		switch item.Key {
		case "write_files":
			files, _ := item.Value.([]interface{})
			for _, f := range files {
				entry, ok := f.(yaml.MapSlice)
				if !ok {
					continue
				}
				if !mapSliceHas(entry, "path", installScriptPath) {
					continue
				}
				for j := range entry {
					if entry[j].Key == "permissions" {
						entry[j].Value = "0700"
						fileDone = true
					}
				}
			}
		case "runcmd":
			cmds, _ := item.Value.([]interface{})
			var out []interface{}
			for _, c := range cmds {
				if s, ok := c.(string); ok && s == installScriptSu && !cmdDone {
					out = append(out, installScriptChwn)
					cmdDone = true
				}
				out = append(out, c)
			}
			doc[i].Value = out
		}
	}
	if !fileDone || !cmdDone {
		return "", fmt.Errorf("cloud-config has no %s entry to restrict (file %t, su %t)", installScriptPath, fileDone, cmdDone)
	}
	out, err := marshalYAML(doc)
	if err != nil {
		return "", fmt.Errorf("serializing cloud-config: %w", err)
	}
	return cloudConfigHeader + "\n" + strings.TrimLeft(string(out), "\n"), nil
}

func mapSliceHas(m yaml.MapSlice, key, val string) bool {
	for _, it := range m {
		if it.Key == key && it.Value == val {
			return true
		}
	}
	return false
}

// privateInstallScript is a variable so tests can reach the error path of
// ComposeUserData.
var privateInstallScript = withPrivateInstallScript

// quiesceApt is a variable so tests can reach the error path of
// ComposeUserData, which a well-formed cloud-config never takes.
var quiesceApt = withQuiescedApt

// marshalYAML is a variable for the same reason: yaml.Marshal cannot fail on
// the plain values withQuiescedApt hands it.
var marshalYAML = yaml.Marshal

// withQuiescedApt returns the cloud-config document udata with
// quiesceAptBootCmd placed first in its bootcmd list, ahead of any bootcmd the
// document already carries (the proxy configuration).
func withQuiescedApt(udata string) (string, error) {
	var doc yaml.MapSlice
	if err := yaml.Unmarshal([]byte(udata), &doc); err != nil {
		return "", fmt.Errorf("parsing cloud-config: %w", err)
	}

	cmds := []interface{}{quiesceAptBootCmd}
	found := false
	for i, item := range doc {
		if item.Key != "bootcmd" {
			continue
		}
		found = true
		existing, ok := item.Value.([]interface{})
		if !ok && item.Value != nil {
			return "", fmt.Errorf("cloud-config bootcmd is %T, expected a list", item.Value)
		}
		doc[i].Value = append(cmds, existing...)
	}
	if !found {
		doc = append(doc, yaml.MapItem{Key: "bootcmd", Value: cmds})
	}

	out, err := marshalYAML(doc)
	if err != nil {
		return "", fmt.Errorf("serializing cloud-config: %w", err)
	}
	return cloudConfigHeader + "\n" + strings.TrimLeft(string(out), "\n"), nil
}
