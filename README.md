# Garm External Provider For OpenStack

> **cloud-pool-managers fork.** This repository carries the patches we run on our own CI
> before they are offered upstream (`cloudbase/garm-provider-openstack`, kept as the upstream
> remote). `.github/workflows` is replaced by `cpm-ci.yml` and `cpm-release.yml`.
>
> **Tags.** Fork releases use plain SemVer `vMAJOR.MINOR.PATCH`, starting at `v0.100.0`, a
> range upstream (currently `v0.1.x`) is not expected to reach, so a fork tag cannot collide
> with an upstream tag. The release notes name the upstream commit each release is based on.
> Each release attaches `SHA256SUMS` and the linux/amd64 tarball. `v0.100.0` has no assets
> (the release workflow tried to create a release `ghrelease` had already created); deploy
> `v0.100.1` or later.

The OpenStack external provider allows [garm](https://github.com/cloudbase/garm) to create Linux and Windows runners on top of OpenStack virtual machines. [OpenBSD](#openbsd-runners-experimental)
support is experimental: **no job has yet run on OpenBSD**.

## JIT runners are required

This provider only creates **JIT runners** (the bootstrap must carry `jit_config_enabled=true`,
the default for current GARM pools). `CreateInstance` fails before any OpenStack call otherwise,
on Linux and Windows.

Why: for a non-JIT bootstrap, the user data rendered by `garm-provider-common` runs
`./config.sh ... --token "$GITHUB_TOKEN"` (Linux) and `./config.cmd ... --token ...
--windowslogonpassword ...` (Windows). That puts the GitHub registration token and the Windows
logon password on a command line, where any local user can read them in the process table, and
where they can end up in the boot log. The JIT templates fetch the runner credentials from the
GARM metadata service instead. We enforce this in the provider rather than patching the vendored
templates.

What this guarantees: the GitHub registration token and the Windows logon password are never on a
command line, because a non-JIT bootstrap is refused.

### Tokens stay off the command line and out of the boot log (Linux)

The upstream Linux template (`garm-provider-common` v0.1.10, `cloudconfig/templates.go`) passes the
instance bearer token and the `TempDownloadToken` in `curl -H` arguments, and `enable_boot_debug`
(`set -x`) writes them to the console log. The provider therefore renders its own JIT-only
adapted copy of that template (`provider/runner_template.go`, Apache 2.0 notice kept) through the
`runner_install_template` extra spec. Each token is written from a quoted heredoc into a `0600`
file in a private `mktemp -d` directory, `curl` reads it with `-K` (`header = "Authorization: ..."`),
`set -x` is only switched on after the files exist, and an `EXIT` trap removes them. The tokens
must match `[A-Za-z0-9._~+/=-]*`, otherwise the provider refuses to create the instance.
A pool that sets its own `runner_install_template` extra spec keeps it, and then its safety is
the operator's.

`curl -K` (`--config`) is used rather than `curl -H @file` because the latter needs curl 7.55.0 (curl
man page, `-H, --header`: "added in 7.55.0"), which would exclude older distribution images.

### Known limitation

The instance token (not the GitHub registration token) is rendered into the script itself. The
provider rewrites the cloud-config so that `/install_runner.sh` is written `0700` `root:root`, and
a `chown runner:runner /install_runner.sh` run command, placed right before the
`su -l -c /install_runner.sh runner` that executes it, hands it to `runner` (the chown is a run
command because `write_files` runs before the `runner` user is created, in the stock
`cloud.cfg`, while `runcmd` runs in the final stage). Until the script is removed by the later
`rm -f`, only `root` and `runner` can read the token there. The same token is also served in the
instance user data by the metadata service, which any local process can query. The token is passed
to `curl` only through the `0600` files described above.

## OpenBSD runners (experimental)

**No job has yet run on OpenBSD.** The user data is checked against the parser and schema of
[`hcl2eval`](https://github.com/cloud-boot/hcl2eval) v0.2.0, the version used by
[`guest-init`](https://github.com/cloud-boot/guest-init) v0.3.0, but it has not booted a machine.

Requirements:

* a GARM that knows the `openbsd` OS type (`cloud-pool-managers/garm`) and a pool with
  `os_type=openbsd`. GARM supplies the install script; Gitea is refused there. The provider
  writes `runner_install_template` to the guest as it receives it: no template is expanded and
  `extra_context` is ignored.
* an image that runs `guest-init` (`guest-init` refuses cloud-config).
* a runner build. GitHub publishes **no OpenBSD runner**: the install script expects
  [`github-act-runner`](https://github.com/ChristopherHX/github-act-runner), a third-party runner.
  Pin the archive per architecture in the provider configuration. There is no default, and the
  tools GARM offers are never used for OpenBSD:

```toml
[openbsd_runner.amd64]
url = "https://example.org/binary-openbsd-amd64.tar.gz"
sha256 = "<64 lowercase hexadecimal characters>"
```

The URL must be `https`, without credentials or query string, because it is written to a
world-readable file on the runner.

The user data is a `#guest-init` HCL2 document. It writes the URL and checksum to
`/etc/garm-runner/`, the install script (which holds the instance token) to
`/var/db/garm-runner/bootstrap.sh` with mode `0700`, and runs it. Also supported:
`ca_cert_bundle` (appended once to `/etc/ssl/cert.pem`), `extra_packages` (`pkg_add -I`) and
`pre_install_scripts` (run in name order). `enable_boot_debug` and `disable_updates` are ignored,
and `offline_hostname` is refused. The document is limited to 65535 bytes.

As on Linux, the instance token is also in the user data served by the metadata service, which
any local process, a job included, can query. The install script creates the runner account
without any `doas` rule.

## Build

Clone the repo:

```bash
git clone https://github.com/cloudbase/garm-provider-openstack
```

Build the binary:

```bash
cd garm-provider-openstack
go build .
```

Copy the binary on the same system where ```garm``` is running, and [point to it in the config](https://github.com/cloudbase/garm/blob/main/doc/providers.md#the-external-provider).

## Operating with Taskfile

[`Taskfile.yml`](Taskfile.yml) records the commands used to build, deploy and
operate the provider, so they are documented and repeatable. It needs
[Task](https://taskfile.dev) v3; the cloud tasks also need
[`osvm`](https://github.com/go-fleettools/fleettools).

Site values (GARM host login, known_hosts file, clouds.yaml entry, build
directory) are never committed. Put them in `~/.config/garm-ci/garm.env`:

```bash
GARM_SSH=debian@garm.example.org
GARM_KNOWN_HOSTS=/home/me/.config/garm-ci/known_hosts
OS_CLOUD_NAME=myproject@mycloud
BUILD_DIR=/home/me/src/garm-builds
GARM_API_URL=https://garm.example.org:9997   # OPTIONAL: the garm-cli profile URL (task garm:cli:profiles)
```

`GARM_API_URL` is optional. When it is unset, the tasks that need it (deploy,
activate, rollback, restart, ready) use the BASE URL of the garm-cli profile
marked `(current)` on the host, read with one `garm-cli profile list`; they
fail with a clear message when there is no current profile or when more than
one row is marked `(current)`. A set `GARM_API_URL` always wins. With it unset,
even `task --dry` of these five tasks opens one read-only, host-key-pinned ssh
to read the profile list.

List the tasks with `task --list`. A release is built from a clean clone of its
tag, deployed next to the previous versions, then made active through a hard
link. GARM runs the provider per call, so no restart is needed:

```bash
task release:build VERSION=v0.101.0     # linux/amd64, static; prints go version -m
task provider:deploy VERSION=v0.101.0   # install and activate; the replaced binary stays as -previous
task provider:installed                 # same inode as the active name = active version
task provider:activate VERSION=previous # rollback to what the last deploy replaced
task provider:activate VERSION=v0.100.2 # or to any installed version
```

Operations: `garm:pools`, `garm:pool:show POOL=…`, `garm:pool:min-idle POOL=… N=…`,
`garm:pool:enabled POOL=… ENABLED=true|false`,
`garm:pool:extra-specs POOL=… SPECS=file.json`, `garm:runners`, `garm:runner:show NAME=…`,
`garm:runner:rm NAME=…`, `garm:logs SINCE='1 hour ago'`, `cloud:quota`,
`cloud:inventory`, `cloud:console NAME=<server name or id> [LINES=200]`
(read-only: the tail of the Nova console log of one server, to see where a
runner stops booting; refuses an unknown or ambiguous name, a `NAME` outside
`[A-Za-z0-9._-]{1,128}`, and a `LINES` below 1 or above 2000, removes terminal
escapes from the guest's text and shows every non-printable character
escaped, not stripped: `\uNNNN`, or `\UNNNNNNNN` above U+FFFF; see Output
hardening below). It builds its compute client with gophercloud's
`clientconfig.NewServiceClient`: the region (`OS_REGION_NAME`, overridden by the
entry's `region_name`), the endpoint interface, `verify`, the client certificate
and an existing `cacert` (entry or `OS_CACERT`; `~/` is expanded, and inline PEM
text is accepted, as gophercloud does) keep their usual meaning. For
verification, `OS_INSECURE` never turns it off for a `clouds.yaml` entry:
clientconfig sets `verify` to true when the entry has none (vendored
`clientconfig/requests.go:307-310`) and the entry's `verify` always overrides
`OS_INSECURE` (`:797-801`). Only `verify: false` in the entry disables
verification; the task adds no switch of its own. One case differs: a `cacert` file that does not exist, whether it comes from
`clouds.yaml`, `secure.yaml`, `clouds-public.yaml` or `OS_CACERT`, is ignored
with one warning on stderr, printed only for the selected `--cloud` (its own
entry, and the public profile it names) and not for another cloud of the same
files (`console: warning: cacert <path> not found; ignoring
it`); verification stays on, against `OS_CACERT` if that file exists, else the
system roots. A `cacert` that exists but is unreadable or malformed still fails. Unlike the osvm
tasks it needs a Go toolchain. A Windows guest boots on VGA, not on the serial console, so the
console log of a `garm-win` runner shows little or nothing; read its screen with
`osvm screen-timeline --server <name>` (fleettools). Output hardening: the
guest's text is untrusted. Terminal escapes are removed. Every character that
is not printable (Go's `unicode.IsPrint`: the C1 controls, Unicode format
characters such as bidirectional overrides and zero-width characters, private
use, unassigned code points and noncharacters, the line and paragraph
separators U+2028 / U+2029, and every space but U+0020, such as U+00A0 and
U+3000), and the four Hangul fillers (U+115F, U+1160, U+3164, U+FFA0, which
print as blanks), is not removed but shown escaped, as `\uNNNN` up to U+FFFF
and as `\UNNNNNNNN` (8 hex digits, Go's rune-literal forms) above it, so an
escape is never ambiguous with the text that follows it. Other control
characters are shown as `\xNN`, and a backslash in the guest's text is doubled
(`\\`), so every backslash in the output starts one of our escapes and guest
text cannot imitate them; the printable look-alikes of the backslash are
escaped too: every source of Unicode UTS #39 `confusables.txt` (Version 18.0.0,
2026-08-06) whose skeleton starts with `\` (U+244A, U+2216, U+2572, U+27C8, U+27CD,
U+29F5, U+29F9, U+2CF9, U+2F02, U+31D4, U+4E36, U+FE68, U+FF3C, U+1D20F,
U+1D23B), plus U+1F67D, U+29F7, U+3035, and two classes of marks that draw
over the character before them (a backslash included): every enclosing mark
(`Me`, e.g. U+20E0) and every code point of canonical combining class 1
(Overlay, e.g. U+0334, U+20EB), plus any mark whose name says OVERLAY at class
0 (U+10EFC), taken from UnicodeData 18.0.0 (table generated by
`internal/console/gen`, checked against `testdata/UnicodeData-overlay.txt`).
Any combining mark (`Mn`/`Mc`/`Me`) right after a `\` or one of our escapes
(`\n` of an error text included), or after another escaped mark, is escaped
as well. Trust only an ASCII `\`.
The byte caps (256 KiB of output, 2048 bytes of an error text) cut on a
boundary between escapes, never inside one. A string escape (OSC, DCS,
SOS, PM, APC) that is never terminated is replaced by a marker
`[unterminated escape <16 hex digits>]` whose digits are random per run. The
command prints the genuine marker on stderr before the log and again after its
last line
(`console: a genuine marker in the output reads "[unterminated escape ...]"`),
so a reader can tell it from guest text that imitates it: a forged announce
inside the log can never be the last one, since the guest cannot write after the
last line. Error texts are one
line (LF and CR shown as `\n` and `\r`) and capped at 2048 bytes. Known limits:
Keystone responses (initial authentication and re-authentication) are outside
the budget below;
the HTTP response bodies read from Nova are capped at 4 MiB in total for one
run (`MaxResponseBytes`, counted across the name lookup and the console call,
by the announced length and by the bytes actually read); one byte more is an
error (`response body exceeds the size limit`), also when the status is an
error, never a partial result. Nova's
`length` counts lines, so it does not bound the byte size by itself, and
sanitising can expand the text before the byte cap on the output (256 KiB, the
tail is kept) applies, by up to about 13x in the worst case (the 3 bytes
`ESC P LF` become a 38-byte marker plus the newline).
`cloud:volume:delete ID=…` is always a dry run; the deletion
is the separate task `cloud:volume:delete:confirm ID=…`, so no variable can turn
one into the other. A named volume has the same pair, with both `ID` and `NAME`
required: `cloud:volume:delete:named` and `cloud:volume:delete:named:confirm`.
The read-only `cloud:volume:list` (optional `UNATTACHED=true`, `JSON=true`) and
`cloud:volume:show ID=…` wrap `osvm volume list` and `osvm volume show`; every
volume task runs one `osvm volume <verb>`, so they need osvm v0.244.0 or later
(fleettools). `UNATTACHED` and `JSON` switch on only for the literal value
`true`; `false`, `1`, `yes` or empty leave them off. An empty `ID`, `NAME`,
`IMAGE`, `SIZE_GB`, `VOLUME` or `OS_CLOUD_NAME` is refused before osvm runs, and
`ID` is passed after `--` so a value such as `--json` stays an id. A value
made only of whitespace, Unicode separators `\p{Z}`, format characters `\p{Cf}`,
controls `\p{Cc}`, combining marks `\p{M}`, the other Unicode
`Default_Ignorable_Code_Point` characters (U+115F, U+1160, U+2065, U+3164,
U+FFA0, U+FFF0-FFF8, U+E0000-E0FFF) or U+2800 (Braille blank) is refused like an
empty one. This is not every value that renders blank: the set is open and
depends on the font (U+1D159 and U+FFFC still pass). Separately, a value that is
not well-formed UTF-8 (a lone or truncated byte, an overlong form, an encoded
surrogate; Unicode D92, RFC 3629 section 4) is refused, without being echoed,
whatever else it holds. The value itself is never modified. Task also expands
templates in a value given on the command line
(`ID='{{.OS_CLOUD_NAME}} --confirm'` becomes the cloud name followed by
`--confirm`), before any precondition runs, so a `{{` cannot be refused in the
Taskfile. The result is one quoted shell word, so it does not turn into a flag
or into `--confirm`, but it is not inert: a template in a value is expanded by
Task and can read Task variables, environment variables and dotenv variables
(`ID='{{env "HOME"}}'` expands to the home directory path), whose values then
appear in the printed command and in osvm's arguments. Never paste a name you
did not type, and never pass `{{…}}`. See
<https://taskfile.dev/reference/templating/>.

Windows runner image, built with `osvm image-build-windows` (osvm v0.250.0 or
later for `--specialized`; the checks above apply to every variable):

```sh
task cloud:image:build-windows ISO=<installer.iso> ISO_SHA256=<hex> NETWORK=<network> SECURITY_GROUP=<group> [NAME=<image>] [FLAVOR=<flavor>] [SPECIALIZED=true]
task cloud:image:build-windows:confirm <same variables>
```

`cloud:image:build-windows` always passes `--dry-run`: it prints the answer
file and creates nothing. The build is the separate task
`cloud:image:build-windows:confirm`, so no variable can turn one into the other.
It uploads the ISO, boots a builder VM and takes up to 2 hours. `ISO`,
`ISO_SHA256`, `NETWORK` and `SECURITY_GROUP` are required (`ISO_SHA256` must be
64 lowercase hexadecimal digits, as `sha256sum` prints them); `NAME` and `FLAVOR`
are passed only when set and non-empty (a whitespace-only value is refused),
and `SPECIALIZED` must be unset, `true` or `false` (anything else is refused).
Values are passed as `--flag=value`, so a leading `-` stays part of the value.
Variables exported in the environment are read too: check the dry run's output. A specialized image skips sysprep: use
it for a pool whose extra-specs set `offline_hostname`.

Golden boot volume, so runners clone a Ceph volume instead of converting the
image at every boot:

```sh
task cloud:volume:create IMAGE=<image id> NAME=win-golden SIZE_GB=80
task cloud:volume:snapshot VOLUME=<volume id> NAME=win-golden-snap
# then set "boot_source_snapshot_id": "<snapshot id>" with garm:pool:extra-specs
```

Both are idempotent, and neither deletes anything:

- `cloud:volume:create` reuses the volume named `NAME`, waiting if it is
  still being built. It refuses that volume if it has no
  `volume_image_metadata` image id (its source cannot be confirmed), if it
  was made from another image, if it is smaller than `SIZE_GB`, or if it is in
  any status other than creating, downloading or available (so a golden volume
  left attached, `in-use`, is refused). It also refuses when several volumes
  share that name. A new volume needs an `active` image and a `SIZE_GB` of at
  least the image's `min_disk`.
- `cloud:volume:snapshot` reuses a snapshot only when both its name and its
  volume match: a snapshot named `NAME` of another volume is not reused, and
  a new one is created. It waits for a snapshot that is still being created.
  It refuses when several snapshots of that volume share the name, or when the
  existing one is in any status other than creating or available (error,
  deleting, …). A new snapshot needs the volume to be `available`.

### GARM server

The GARM server itself runs a release of
[cloud-pool-managers/garm](https://github.com/cloud-pool-managers/garm). GARM
links against SQLite through cgo, so it is not cross-built here: the deploy
downloads the `linux-amd64` archive that the fork's CI attaches to the release,
and checks it against the release's `SHA256SUMS` before extracting it.
Releases are kept side by side under `/opt/garm/releases/garm-<tag>/`, and
`/opt/garm/garm` is a hard link to the active one:

```bash
task garm:installed                     # unit, drop-ins, and the inode of each release
task garm:release:fetch VERSION=v0.100.0   # once per host, before adopt: the release the unit runs today
task garm:release:install VERSION=v0.100.0
task garm:adopt VERSION=v0.100.0        # once per host: link that release, install the drop-in
task garm:deploy VERSION=v0.100.2       # fetch, verify, install, keep the old one as garm-previous, restart
task garm:rollback                      # back to garm-previous, restart
```

`VERSION` must be a release tag `vMAJOR.MINOR.PATCH`; anything else (`../x`,
`latest`) is refused before any command runs. The release binaries need glibc
≥ 2.35 and the checksum step coreutils ≥ 9 (`sha256sum --ignore-missing`):
`task garm:host:check` prints both.

`garm-previous` is whatever was active when the last `garm:deploy` ran (after
`garm:adopt`, the adopted release itself), so deploy a release other than the
active one: deploying again over a release that failed to start would keep the
failed one as previous. Every release stays unpacked: after a bad start, go back with
`task garm:activate VERSION=<a good tag>` (or `garm:rollback` right away), then
deploy again. A rollback does not undo a database migration the newer release
applied.

`garm:adopt` installs [`deploy/garm.service.d/10-fork.conf`](deploy/garm.service.d/10-fork.conf),
which starts `/opt/garm/garm`, so a deploy never edits the unit. The steps are
also tasks of their own: `garm:release:fetch`, `garm:release:install`,
`garm:activate`, `garm:unit:install`, `garm:restart`.

The drop-in also resets `SupplementaryGroups=`, so the unit no longer runs in a
group the base unit grants, such as the root-equivalent `incus-admin`: garm's
only provider is this external one (`task garm:providers` lists them), which
never talks to Incus. The groups the unit user holds in `/etc/group` still
apply (`garm-disks`, see below); remove a group from there with
`task garm:user:leave-group GARM_UNIT_USER=<user> GROUP=incus-admin` (it refuses
`garm-disks`), then `garm:unit:install` and `garm:restart`. `id` shows
`/etc/group`, not what the running process got: `task garm:unit:groups` shows
the user and supplementary groups of the unit's main process, and refuses when
the unit has none.

`garm:restart` (and so deploy, activate and rollback) ends with `garm:ready`,
which fails unless the API answers 2xx within about 65 s; these tasks refuse to
start unless the API URL (`GARM_API_URL`, else the current garm-cli profile's)
is `https://HOST[:PORT]`, rather than restart the
service and fail afterwards. It requests `<API URL>/webhooks/` on the host
with `curl --fail --noproxy '*'`, sent to 127.0.0.1 with `--connect-to`, so the
TLS certificate is checked against the name it covers, and a proxy's 5xx or
another program's 404 fails the check. garm must therefore listen on loopback
or on all addresses, and serve TLS: a garm reached over plain `http://` cannot
use deploy, activate, rollback or restart. Whether the restart or the check passes or fails, `garm:restart` then
shows `systemctl status garm` and the active binaries; on a failure, read
`garm:logs` and consider `garm:rollback`. `garm:config:apiserver` shows the
listen address, port and certificate lines, and `garm:cli:profiles` the URL to use.

#### Enabling the garbage-collect interval

garm (v0.101.0 and later) runs the provider command `GarbageCollect` every
`garbage_collect_interval` of a `[[provider]]` block of `/etc/garm/config.toml`:
a Go duration of at least `1m`; `0` or an absent key disables it. Two tasks
handle it, so nobody edits the file by hand over ssh:

```
task garm:config:providers                                     # name and interval of each [[provider]], nothing else
task garm:config:gc-interval PROVIDER=openstack INTERVAL=30m   # set the key in that block
task garm:restart                                              # apply it
```

`garm:config:gc-interval` fetches the file, edits it locally with the small Go
program `deploy/gcconfig` (it changes only that key in the named block, keeps
every other byte, refuses an unknown or duplicated provider name and a duration
under `1m` other than the exact value `0`, and never prints other values: the
file holds secrets). Before it returns the edit, the program decodes the old and
the new file with a TOML decoder and refuses unless they are identical except for
that one key, so an edit can never land inside a string or another table. The
task then saves the old file as `/etc/garm/config.toml.bak-<stamp>`, checks that
the file on the host is still byte for byte the one it read (otherwise it stops
before writing: someone else edited it), and installs the new one with the owner
and mode of the old one through an atomic rename. It finishes by listing the
intervals of the file read back from the host. It does NOT restart garm: the
change applies only after `task garm:restart`. `INTERVAL=0` writes
`garbage_collect_interval = "0"` and disables the collection.

The local copies live in `build/` (mode 0700, files 0600) and are removed at the
end, as are the temporary files on the host (`garm-config.new`,
`garm-config.orig`, `/etc/garm/config.toml.new`), also after a failure. Backups
are not pruned: every run adds one `config.toml.bak-<stamp>` (root, same mode as
the config); remove old ones by hand with `sudo rm` when they pile up.

What the collection may delete is bounded by the provider, not by the interval:
see the rules in "Orphan volume garbage collection" below.

Every value is shell-quoted for the local shell, and quoted again when it is
sent over ssh, where the remote login shell parses it a second time. ssh trusts
only the host key in `GARM_KNOWN_HOSTS`, never the system-wide known_hosts.
The tasks share one ssh connection (`ControlMaster`, kept 60 s): the host
resets bursts of new connections, and a deploy opens about ten.

## Configure

The config file for this external provider is a simple toml used to configure the credentials needed to connect to your OpenStack cloud and some additional information about your environment.

A sample config file can be found [in the testdata folder](./testdata/config.toml).

## Tweaking the provider

Garm supports sending opaque json encoded configs to the IaaS providers it hooks into. This allows the providers to implement some very provider specific functionality that doesn't necessarily translate well to other providers. Features that may exists on Azure, may not exist on AWS or OpenStack and vice versa.

To this end, this provider supports the following extra specs schema:

```json

{
    "$schema": "http://cloudbase.it/garm-provider-openstack/schemas/extra_specs#",
    "type": "object",
    "description": "Schema defining supported extra specs for the Garm OpenStack Provider",
    "properties": {
        "security_groups": {
            "type": "array",
            "items": {
                "type": "string"
            }
        },
        "network_id": {
            "type": "string",
            "description": "The tenant network to which runners will be connected to."
        },
        "storage_backend": {
            "type": "string",
            "description": "The cinder backend to use when creating volumes."
        },
        "boot_from_volume": {
            "type": "boolean",
            "description": "Whether to boot from volume or not. Use this option if the root disk size defined by the flavor is not enough."
        },
        "boot_disk_size": {
            "type": "integer",
            "description": "The size of the root disk in GB. Default is 50 GB."
        },
        "use_config_drive": {
            "type": "boolean",
            "description": "Use config drive."
        },
        "enable_boot_debug": {
            "type": "boolean",
            "description": "Enable cloud-init debug mode. Adds 'set -x' into the cloud-init script."
        },
        "allowed_image_owners": {
            "type": "array",
            "items": {
                "type": "string"
            },
            "description": "A list of image owners to allow when creating the instance. If not specified, all images will be allowed." 
        },
        "image_visibility": {
            "type": "string",
            "description": "The visibility of the image to use."
        },
        "disable_updates": {
            "type": "boolean",
            "description": "Disable automatic updates on the VM. On Linux this also masks and stops apt-daily.timer, apt-daily-upgrade.timer and unattended-upgrades in a cloud-init bootcmd, so the dpkg lock is free when the first job starts."
        },
        "create_timeout_seconds": {
            "type": "integer",
            "minimum": 1,
            "description": "Seconds to wait for the server to reach ACTIVE. Default is 120. With boot from volume the provider also waits up to this long for the boot volume to become available (5 minutes when unset): the two waits are separate, so the worst case is twice this value. Raise it for boot from volume with large disks."
        },
        "boot_source_snapshot_id": {
            "type": "string",
            "description": "The ID (UUID) of a Cinder volume snapshot to boot from. Each runner's root volume is created from this snapshot instead of from the pool image. Requires boot_from_volume to be true."
        },
        "extra_packages": {
            "type": "array",
            "description": "Extra packages to install on the VM.",
            "items": {
                "type": "string"
            }
        },
        "runner_install_template": {
            "type": "string",
            "description": "This option can be used to override the default runner install template. If used, the caller is responsible for the correctness of the template as well as the suitability of the template for the target OS. Use the extra_context extra spec if your template has variables in it that need to be expanded."
        },
        "extra_context": {
            "type": "object",
            "description": "Extra context that will be passed to the runner_install_template.",
            "additionalProperties": {
                "type": "string"
            }
        },
        "pre_install_scripts": {
            "type": "object",
            "description": "A map of pre-install scripts that will be run before the runner install script. These will run as root and can be used to prep a generic image before we attempt to install the runner. The key of the map is the name of the script as it will be written to disk. The value is a byte array with the contents of the script.",
            "additionalProperties": {
                "type": "string"
            }
        }
    },
	"additionalProperties": false
}
```

An example extra specs json would look like this:

```json
{
    "boot_from_volume": true,
    "security_groups": ["allow_ssh", "allow_web"],
    "network_id": "542b68dd-4b3d-459d-8531-34d5e779d4d6",
    "storage_backend": "cinder_nvme",
    "boot_disk_size": 150,
    "use_config_drive": false,
    "disable_updates": true,
    "enable_boot_debug": true,
    "extra_context": {
        "GolangDownloadURL": "https://go.dev/dl/go1.22.4.linux-amd64.tar.gz"
    },
    "extra_packages": [
        "apg",
        "tmux"
    ],
    "pre_install_scripts": {
        "01-script": "IyEvYmluL2Jhc2gKCgplY2hvICJIZWxsbyBmcm9tICQwIiA+PiAvMDEtc2NyaXB0LnR4dAo=",
        "02-script": "IyEvYmluL2Jhc2gKCgplY2hvICJIZWxsbyBmcm9tICQwIiA+PiAvMDItc2NyaXB0LnR4dAo="
    },
    "runner_install_template": "IyEvYmluL2Jhc2gKCnNldCAtZQpzZXQgLW8gcGlwZWZhaWwKCnt7LSBpZiAuRW5hYmxlQm9vdERlYnVnIH19CnNldCAteAp7ey0gZW5kIH19CgpDQUxMQkFDS19VUkw9Int7IC5DYWxsYmFja1VSTCB9fSIKTUVUQURBVEFfVVJMPSJ7eyAuTWV0YWRhdGFVUkwgfX0iCkJFQVJFUl9UT0tFTj0ie3sgLkNhbGxiYWNrVG9rZW4gfX0iCgppZiBbIC16ICIkTUVUQURBVEFfVVJMIiBdO3RoZW4KCWVjaG8gIm5vIHRva2VuIGlzIGF2YWlsYWJsZSBhbmQgTUVUQURBVEFfVVJMIGlzIG5vdCBzZXQiCglleGl0IDEKZmkKCmZ1bmN0aW9uIGNhbGwoKSB7CglQQVlMT0FEPSIkMSIKCVtbICRDQUxMQkFDS19VUkwgPX4gXiguKikvc3RhdHVzKC8pPyQgXV0gfHwgQ0FMTEJBQ0tfVVJMPSIke0NBTExCQUNLX1VSTH0vc3RhdHVzIgoJY3VybCAtLXJldHJ5IDUgLS1yZXRyeS1kZWxheSA1IC0tcmV0cnktY29ubnJlZnVzZWQgLS1mYWlsIC1zIC1YIFBPU1QgLWQgIiR7UEFZTE9BRH0iIC1IICdBY2NlcHQ6IGFwcGxpY2F0aW9uL2pzb24nIC1IICJBdXRob3JpemF0aW9uOiBCZWFyZXIgJHtCRUFSRVJfVE9LRU59IiAiJHtDQUxMQkFDS19VUkx9IiB8fCBlY2hvICJmYWlsZWQgdG8gY2FsbCBob21lOiBleGl0IGNvZGUgKCQ/KSIKfQoKZnVuY3Rpb24gc3lzdGVtSW5mbygpIHsKCWlmIFsgLWYgIi9ldGMvb3MtcmVsZWFzZSIgXTt0aGVuCgkJLiAvZXRjL29zLXJlbGVhc2UKCWZpCglPU19OQU1FPSR7TkFNRTotIiJ9CglPU19WRVJTSU9OPSR7VkVSU0lPTl9JRDotIiJ9CglBR0VOVF9JRD0kezE6LW51bGx9CgkjIHN0cmlwIHN0YXR1cyBmcm9tIHRoZSBjYWxsYmFjayB1cmwKCVtbICRDQUxMQkFDS19VUkwgPX4gXiguKikvc3RhdHVzKC8pPyQgXV0gJiYgQ0FMTEJBQ0tfVVJMPSIke0JBU0hfUkVNQVRDSFsxXX0iIHx8IHRydWUKCVNZU0lORk9fVVJMPSIke0NBTExCQUNLX1VSTH0vc3lzdGVtLWluZm8vIgoJUEFZTE9BRD0ie1wib3NfbmFtZVwiOiBcIiRPU19OQU1FXCIsIFwib3NfdmVyc2lvblwiOiBcIiRPU19WRVJTSU9OXCIsIFwiYWdlbnRfaWRcIjogJEFHRU5UX0lEfSIKCWN1cmwgLS1yZXRyeSA1IC0tcmV0cnktZGVsYXkgNSAtLXJldHJ5LWNvbm5yZWZ1c2VkIC0tZmFpbCAtcyAtWCBQT1NUIC1kICIke1BBWUxPQUR9IiAtSCAnQWNjZXB0OiBhcHBsaWNhdGlvbi9qc29uJyAtSCAiQXV0aG9yaXphdGlvbjogQmVhcmVyICR7QkVBUkVSX1RPS0VOfSIgIiR7U1lTSU5GT19VUkx9IiB8fCB0cnVlCn0KCmZ1bmN0aW9uIHNlbmRTdGF0dXMoKSB7CglNU0c9IiQxIgoJY2FsbCAie1wic3RhdHVzXCI6IFwiaW5zdGFsbGluZ1wiLCBcIm1lc3NhZ2VcIjogXCIkTVNHXCJ9Igp9CgpmdW5jdGlvbiBzdWNjZXNzKCkgewoJTVNHPSIkMSIKCUlEPSR7MjotbnVsbH0KCWNhbGwgIntcInN0YXR1c1wiOiBcImlkbGVcIiwgXCJtZXNzYWdlXCI6IFwiJE1TR1wiLCBcImFnZW50X2lkXCI6ICRJRH0iCn0KCmZ1bmN0aW9uIGZhaWwoKSB7CglNU0c9IiQxIgoJY2FsbCAie1wic3RhdHVzXCI6IFwiZmFpbGVkXCIsIFwibWVzc2FnZVwiOiBcIiRNU0dcIn0iCglleGl0IDEKfQoKIyBUaGlzIHdpbGwgZWNobyB0aGUgdmVyc2lvbiBudW1iZXIgaW4gdGhlIGZpbGVuYW1lLiBHaXZlbiBhIGZpbGUgbmFtZSBsaWtlOiBhY3Rpb25zLXJ1bm5lci1vc3gteDY0LTIuMjk5LjEudGFyLmd6CiMgdGhpcyB3aWxsIG91dHB1dDogMi4yOTkuMQpmdW5jdGlvbiBnZXRSdW5uZXJWZXJzaW9uKCkgewoJRklMRU5BTUU9Int7IC5GaWxlTmFtZSB9fSIKCVtbICRGSUxFTkFNRSA9fiAoWzAtOV0rXC5bMC05XStcLlswLTkrXSkgXV0KCWVjaG8gJEJBU0hfUkVNQVRDSAp9CgpmdW5jdGlvbiBnZXRDYWNoZWRUb29sc1BhdGgoKSB7CglDQUNIRURfUlVOTkVSPSIvb3B0L2NhY2hlL2FjdGlvbnMtcnVubmVyL2xhdGVzdCIKCWlmIFsgLWQgIiRDQUNIRURfUlVOTkVSIiBdO3RoZW4KCQllY2hvICIkQ0FDSEVEX1JVTk5FUiIKCQlyZXR1cm4gMAoJZmkKCglWRVJTSU9OPSQoZ2V0UnVubmVyVmVyc2lvbikKCWlmIFsgLXogIiRWRVJTSU9OIiBdOyB0aGVuCgkJcmV0dXJuIDAKCWZpCgoJQ0FDSEVEX1JVTk5FUj0iL29wdC9jYWNoZS9hY3Rpb25zLXJ1bm5lci8kVkVSU0lPTiIKCWlmIFsgLWQgIiRDQUNIRURfUlVOTkVSIiBdO3RoZW4KCQllY2hvICIkQ0FDSEVEX1JVTk5FUiIKCQlyZXR1cm4gMAoJZmkKCXJldHVybiAwCn0KCmZ1bmN0aW9uIGRvd25sb2FkQW5kRXh0cmFjdFJ1bm5lcigpIHsKCXNlbmRTdGF0dXMgImRvd25sb2FkaW5nIHRvb2xzIGZyb20ge3sgLkRvd25sb2FkVVJMIH19IgoJaWYgWyAhIC16ICJ7eyAuVGVtcERvd25sb2FkVG9rZW4gfX0iIF07IHRoZW4KCVRFTVBfVE9LRU49IkF1dGhvcml6YXRpb246IEJlYXJlciB7eyAuVGVtcERvd25sb2FkVG9rZW4gfX0iCglmaQoJY3VybCAtLXJldHJ5IDUgLS1yZXRyeS1kZWxheSA1IC0tcmV0cnktY29ubnJlZnVzZWQgLS1mYWlsIC1MIC1IICIke1RFTVBfVE9LRU59IiAtbyAiL2hvbWUve3sgLlJ1bm5lclVzZXJuYW1lIH19L3t7IC5GaWxlTmFtZSB9fSIgInt7IC5Eb3dubG9hZFVSTCB9fSIgfHwgZmFpbCAiZmFpbGVkIHRvIGRvd25sb2FkIHRvb2xzIgoJbWtkaXIgLXAgL2hvbWUve3sgLlJ1bm5lclVzZXJuYW1lIH19L2FjdGlvbnMtcnVubmVyIHx8IGZhaWwgImZhaWxlZCB0byBjcmVhdGUgYWN0aW9ucy1ydW5uZXIgZm9sZGVyIgoJc2VuZFN0YXR1cyAiZXh0cmFjdGluZyBydW5uZXIiCgl0YXIgeGYgIi9ob21lL3t7IC5SdW5uZXJVc2VybmFtZSB9fS97eyAuRmlsZU5hbWUgfX0iIC1DIC9ob21lL3t7IC5SdW5uZXJVc2VybmFtZSB9fS9hY3Rpb25zLXJ1bm5lci8gfHwgZmFpbCAiZmFpbGVkIHRvIGV4dHJhY3QgcnVubmVyIgoJIyBjaG93biB7eyAuUnVubmVyVXNlcm5hbWUgfX06e3sgLlJ1bm5lckdyb3VwIH19IC1SIC9ob21lL3t7IC5SdW5uZXJVc2VybmFtZSB9fS9hY3Rpb25zLXJ1bm5lci8gfHwgZmFpbCAiZmFpbGVkIHRvIGNoYW5nZSBvd25lciIKfQoKQ0FDSEVEX1JVTk5FUj0kKGdldENhY2hlZFRvb2xzUGF0aCkKaWYgWyAteiAiJENBQ0hFRF9SVU5ORVIiIF07dGhlbgoJZG93bmxvYWRBbmRFeHRyYWN0UnVubmVyCglzZW5kU3RhdHVzICJpbnN0YWxsaW5nIGRlcGVuZGVuY2llcyIKCWNkIC9ob21lL3t7IC5SdW5uZXJVc2VybmFtZSB9fS9hY3Rpb25zLXJ1bm5lcgoJc3VkbyAuL2Jpbi9pbnN0YWxsZGVwZW5kZW5jaWVzLnNoIHx8IGZhaWwgImZhaWxlZCB0byBpbnN0YWxsIGRlcGVuZGVuY2llcyIKZWxzZQoJc2VuZFN0YXR1cyAidXNpbmcgY2FjaGVkIHJ1bm5lciBmb3VuZCBpbiAkQ0FDSEVEX1JVTk5FUiIKCXN1ZG8gY3AgLWEgIiRDQUNIRURfUlVOTkVSIiAgIi9ob21lL3t7IC5SdW5uZXJVc2VybmFtZSB9fS9hY3Rpb25zLXJ1bm5lciIKCXN1ZG8gY2hvd24ge3sgLlJ1bm5lclVzZXJuYW1lIH19Ont7IC5SdW5uZXJHcm91cCB9fSAtUiAiL2hvbWUve3sgLlJ1bm5lclVzZXJuYW1lIH19L2FjdGlvbnMtcnVubmVyIiB8fCBmYWlsICJmYWlsZWQgdG8gY2hhbmdlIG93bmVyIgoJY2QgL2hvbWUve3sgLlJ1bm5lclVzZXJuYW1lIH19L2FjdGlvbnMtcnVubmVyCmZpCgoKc2VuZFN0YXR1cyAiY29uZmlndXJpbmcgcnVubmVyIgp7ey0gaWYgLlVzZUpJVENvbmZpZyB9fQpmdW5jdGlvbiBnZXRSdW5uZXJGaWxlKCkgewoJY3VybCAtLXJldHJ5IDUgLS1yZXRyeS1kZWxheSA1IFwKCQktLXJldHJ5LWNvbm5yZWZ1c2VkIC0tZmFpbCAtcyBcCgkJLVggR0VUIC1IICdBY2NlcHQ6IGFwcGxpY2F0aW9uL2pzb24nIFwKCQktSCAiQXV0aG9yaXphdGlvbjogQmVhcmVyICR7QkVBUkVSX1RPS0VOfSIgXAoJCSIke01FVEFEQVRBX1VSTH0vJDEiIC1vICIkMiIKfQoKc2VuZFN0YXR1cyAiZG93bmxvYWRpbmcgSklUIGNyZWRlbnRpYWxzIgpnZXRSdW5uZXJGaWxlICJjcmVkZW50aWFscy9ydW5uZXIiICIvaG9tZS97eyAuUnVubmVyVXNlcm5hbWUgfX0vYWN0aW9ucy1ydW5uZXIvLnJ1bm5lciIgfHwgZmFpbCAiZmFpbGVkIHRvIGdldCBydW5uZXIgZmlsZSIKZ2V0UnVubmVyRmlsZSAiY3JlZGVudGlhbHMvY3JlZGVudGlhbHMiICIvaG9tZS97eyAuUnVubmVyVXNlcm5hbWUgfX0vYWN0aW9ucy1ydW5uZXIvLmNyZWRlbnRpYWxzIiB8fCBmYWlsICJmYWlsZWQgdG8gZ2V0IGNyZWRlbnRpYWxzIGZpbGUiCmdldFJ1bm5lckZpbGUgImNyZWRlbnRpYWxzL2NyZWRlbnRpYWxzX3JzYXBhcmFtcyIgIi9ob21lL3t7IC5SdW5uZXJVc2VybmFtZSB9fS9hY3Rpb25zLXJ1bm5lci8uY3JlZGVudGlhbHNfcnNhcGFyYW1zIiB8fCBmYWlsICJmYWlsZWQgdG8gZ2V0IGNyZWRlbnRpYWxzX3JzYXBhcmFtcyBmaWxlIgpnZXRSdW5uZXJGaWxlICJzeXN0ZW0vc2VydmljZS1uYW1lIiAiL2hvbWUve3sgLlJ1bm5lclVzZXJuYW1lIH19L2FjdGlvbnMtcnVubmVyLy5zZXJ2aWNlIiB8fCBmYWlsICJmYWlsZWQgdG8gZ2V0IHNlcnZpY2UgbmFtZSBmaWxlIgpzZWQgLWkgJ3MvJC9cLnNlcnZpY2UvJyAvaG9tZS97eyAuUnVubmVyVXNlcm5hbWUgfX0vYWN0aW9ucy1ydW5uZXIvLnNlcnZpY2UKClNWQ19OQU1FPSQoY2F0IC9ob21lL3t7IC5SdW5uZXJVc2VybmFtZSB9fS9hY3Rpb25zLXJ1bm5lci8uc2VydmljZSkKCnNlbmRTdGF0dXMgImdlbmVyYXRpbmcgc3lzdGVtZCB1bml0IGZpbGUiCmdldFJ1bm5lckZpbGUgInN5c3RlbWQvdW5pdC1maWxlP3J1bkFzVXNlcj17eyAuUnVubmVyVXNlcm5hbWUgfX0iICIkU1ZDX05BTUUiIHx8IGZhaWwgImZhaWxlZCB0byBnZXQgc2VydmljZSBmaWxlIgpzdWRvIG12ICRTVkNfTkFNRSAvZXRjL3N5c3RlbWQvc3lzdGVtLyB8fCBmYWlsICJmYWlsZWQgdG8gbW92ZSBzZXJ2aWNlIGZpbGUiCnN1ZG8gY2hvd24gcm9vdDpyb290IC9ldGMvc3lzdGVtZC9zeXN0ZW0vJFNWQ19OQU1FIHx8IGZhaWwgImZhaWxlZCB0byBjaGFuZ2Ugb3duZXIiCmlmIFsgLWUgIi9zeXMvZnMvc2VsaW51eCIgXTt0aGVuCglzdWRvIGNoY29uIC1oIHN5c3RlbV91Om9iamVjdF9yOnN5c3RlbWRfdW5pdF9maWxlX3Q6czAgL2V0Yy9zeXN0ZW1kL3N5c3RlbS8kU1ZDX05BTUUgfHwgZmFpbCAiZmFpbGVkIHRvIGNoYW5nZSBzZWxpbnV4IGNvbnRleHQiCmZpCgpzZW5kU3RhdHVzICJlbmFibGluZyBydW5uZXIgc2VydmljZSIKY3AgL2hvbWUve3sgLlJ1bm5lclVzZXJuYW1lIH19L2FjdGlvbnMtcnVubmVyL2Jpbi9ydW5zdmMuc2ggL2hvbWUve3sgLlJ1bm5lclVzZXJuYW1lIH19L2FjdGlvbnMtcnVubmVyLyB8fCBmYWlsICJmYWlsZWQgdG8gY29weSBydW5zdmMuc2giCnN1ZG8gY2hvd24ge3sgLlJ1bm5lclVzZXJuYW1lIH19Ont7IC5SdW5uZXJHcm91cCB9fSAtUiAvaG9tZS97eyAuUnVubmVyVXNlcm5hbWUgfX0gfHwgZmFpbCAiZmFpbGVkIHRvIGNoYW5nZSBvd25lciIKc3VkbyBzeXN0ZW1jdGwgZGFlbW9uLXJlbG9hZCB8fCBmYWlsICJmYWlsZWQgdG8gcmVsb2FkIHN5c3RlbWQiCnN1ZG8gc3lzdGVtY3RsIGVuYWJsZSAkU1ZDX05BTUUKe3stIGVsc2V9fQoKR0lUSFVCX1RPS0VOPSQoY3VybCAtLXJldHJ5IDUgLS1yZXRyeS1kZWxheSA1IC0tcmV0cnktY29ubnJlZnVzZWQgLS1mYWlsIC1zIC1YIEdFVCAtSCAnQWNjZXB0OiBhcHBsaWNhdGlvbi9qc29uJyAtSCAiQXV0aG9yaXphdGlvbjogQmVhcmVyICR7QkVBUkVSX1RPS0VOfSIgIiR7TUVUQURBVEFfVVJMfS9ydW5uZXItcmVnaXN0cmF0aW9uLXRva2VuLyIpCgpzZXQgK2UKYXR0ZW1wdD0xCndoaWxlIHRydWU7IGRvCglFUlJPVVQ9JChta3RlbXApCgl7ey0gaWYgLkdpdEh1YlJ1bm5lckdyb3VwIH19CgkuL2NvbmZpZy5zaCAtLXVuYXR0ZW5kZWQgLS11cmwgInt7IC5SZXBvVVJMIH19IiAtLXRva2VuICIkR0lUSFVCX1RPS0VOIiAtLXJ1bm5lcmdyb3VwIHt7LkdpdEh1YlJ1bm5lckdyb3VwfX0gLS1uYW1lICJ7eyAuUnVubmVyTmFtZSB9fSIgLS1sYWJlbHMgInt7IC5SdW5uZXJMYWJlbHMgfX0iIC0tbm8tZGVmYXVsdC1sYWJlbHMgLS1lcGhlbWVyYWwgMj4kRVJST1VUCgl7ey0gZWxzZX19CgkuL2NvbmZpZy5zaCAtLXVuYXR0ZW5kZWQgLS11cmwgInt7IC5SZXBvVVJMIH19IiAtLXRva2VuICIkR0lUSFVCX1RPS0VOIiAtLW5hbWUgInt7IC5SdW5uZXJOYW1lIH19IiAtLWxhYmVscyAie3sgLlJ1bm5lckxhYmVscyB9fSIgLS1uby1kZWZhdWx0LWxhYmVscyAtLWVwaGVtZXJhbCAyPiRFUlJPVVQKCXt7LSBlbmR9fQoJaWYgWyAkPyAtZXEgMCBdOyB0aGVuCgkJcm0gJEVSUk9VVCB8fCB0cnVlCgkJc2VuZFN0YXR1cyAicnVubmVyIHN1Y2Nlc3NmdWxseSBjb25maWd1cmVkIGFmdGVyICRhdHRlbXB0IGF0dGVtcHQocykiCgkJYnJlYWsKCWZpCglMQVNUX0VSUj0kKGNhdCAkRVJST1VUKQoJZWNobyAiJExBU1RfRVJSIgoKCSMgaWYgdGhlIHJ1bm5lciBpcyBhbHJlYWR5IGNvbmZpZ3VyZWQsIHJlbW92ZSBpdCBhbmQgdHJ5IGFnYWluLiBJbiB0aGUgcGFzdCBjb25maWd1cmluZyBhIHJ1bm5lcgoJIyBtYW5hZ2VkIHRvIHJlZ2lzdGVyIGl0IGJ1dCB0aW1lZCBvdXQgbGF0ZXIsIHJlc3VsdGluZyBpbiBhbiBlcnJvci4KCS4vY29uZmlnLnNoIHJlbW92ZSAtLXRva2VuICIkR0lUSFVCX1RPS0VOIiB8fCB0cnVlCgoJaWYgWyAkYXR0ZW1wdCAtZ3QgNSBdO3RoZW4KCQlybSAkRVJST1VUIHx8IHRydWUKCQlmYWlsICJmYWlsZWQgdG8gY29uZmlndXJlIHJ1bm5lcjogJExBU1RfRVJSIgoJZmkKCglzZW5kU3RhdHVzICJmYWlsZWQgdG8gY29uZmlndXJlIHJ1bm5lciAoYXR0ZW1wdCAkYXR0ZW1wdCk6ICRMQVNUX0VSUiAocmV0cnlpbmcgaW4gNSBzZWNvbmRzKSIKCWF0dGVtcHQ9JCgoYXR0ZW1wdCsxKSkKCXJtICRFUlJPVVQgfHwgdHJ1ZQoJc2xlZXAgNQpkb25lCnNldCAtZQoKc2VuZFN0YXR1cyAiaW5zdGFsbGluZyBydW5uZXIgc2VydmljZSIKc3VkbyAuL3N2Yy5zaCBpbnN0YWxsIHt7IC5SdW5uZXJVc2VybmFtZSB9fSB8fCBmYWlsICJmYWlsZWQgdG8gaW5zdGFsbCBzZXJ2aWNlIgp7ey0gZW5kfX0KCmlmIFsgLWUgIi9zeXMvZnMvc2VsaW51eCIgXTt0aGVuCglzdWRvIGNoY29uIC1SIC1oIHVzZXJfdTpvYmplY3RfcjpiaW5fdDpzMCAvaG9tZS9ydW5uZXIvIHx8IGZhaWwgImZhaWxlZCB0byBjaGFuZ2Ugc2VsaW51eCBjb250ZXh0IgpmaQoKQUdFTlRfSUQ9IiIKe3stIGlmIC5Vc2VKSVRDb25maWcgfX0Kc3VkbyBzeXN0ZW1jdGwgc3RhcnQgJFNWQ19OQU1FIHx8IGZhaWwgImZhaWxlZCB0byBzdGFydCBzZXJ2aWNlIgp7ey0gZWxzZX19CnNlbmRTdGF0dXMgInN0YXJ0aW5nIHNlcnZpY2UiCnN1ZG8gLi9zdmMuc2ggc3RhcnQgfHwgZmFpbCAiZmFpbGVkIHRvIHN0YXJ0IHNlcnZpY2UiCgpzZXQgK2UKQUdFTlRfSUQ9JChncmVwICJhZ2VudElkIiAvaG9tZS97eyAuUnVubmVyVXNlcm5hbWUgfX0vYWN0aW9ucy1ydW5uZXIvLnJ1bm5lciB8ICB0ciAtZCAtYyAwLTkpCmlmIFsgJD8gLW5lIDAgXTt0aGVuCglmYWlsICJmYWlsZWQgdG8gZ2V0IGFnZW50IElEIgpmaQpzZXQgLWUKe3stIGVuZH19CnN5c3RlbUluZm8gJEFHRU5UX0lECgpzdWNjZXNzICJydW5uZXIgc3VjY2Vzc2Z1bGx5IGluc3RhbGxlZCIgJEFHRU5UX0lECnt7LSBpZiAuRXh0cmFDb250ZXh0LkdvbGFuZ0Rvd25sb2FkVVJMIH19CmN1cmwgLUxPIHt7IC5FeHRyYUNvbnRleHQuR29sYW5nRG93bmxvYWRVUkwgfX0Kcm0gLXJmIC91c3IvbG9jYWwvZ28gJiYgc3VkbyB0YXIgLUMgL3Vzci9sb2NhbCAteHpmIGdvMS4yMi40LmxpbnV4LWFtZDY0LnRhci5negpleHBvcnQgUEFUSD0kUEFUSDovdXNyL2xvY2FsL2dvL2Jpbgp7ey0gZW5kIH19"
}
```

*NOTE*: `boot_source_snapshot_id` boots each runner from a clone of a Cinder volume snapshot instead of converting the pool image into a new volume for every runner. This is much faster for large images (for example a 23 GB Windows qcow2 that Cinder would otherwise download and convert per runner, exceeding Nova's volume creation timeout). Create a golden volume from the image once, snapshot it, and set the snapshot UUID here. It is only valid together with `"boot_from_volume": true` and must be a UUID, otherwise the spec is refused. The root volume uses `storage_backend` as its volume type. `boot_disk_size` is optional here: when it is not set (neither in the provider config nor in the extra specs) no size is sent and Nova uses the snapshot's size; when set, it must be at least the snapshot's size. GARM still requires a pool image: the provider still resolves it (existence, `allowed_image_owners`, `os_distro`/`os_version` metadata), but it is not sent to Nova as `imageRef` and no longer sources the root disk. Note that `allowed_image_owners` checks the pool image, not the snapshot, and that `os_distro`/`os_version` come from the pool image, so keep it consistent with the snapshot's content. Keep the snapshot on the same volume type as `storage_backend`. While runner volumes cloned from a snapshot exist, Ceph keeps that snapshot from being deleted; to rotate the golden image, create a new snapshot and update the pool's `boot_source_snapshot_id`, then delete the old snapshot once no runner uses it. Example: `"boot_from_volume": true, "boot_source_snapshot_id": "3f1c9a52-7b8e-4c0d-9a41-0e2d5b6c7f88"`.

### Offline hostname (`offline_hostname`)

*NOTE*: `"offline_hostname": true` renames a Windows runner offline, before its first boot, which removes the rename reboot. It requires `"boot_from_volume": true` and `boot_source_snapshot_id` (otherwise the spec is refused). It also needs `flock(2)` on the machine running the provider: on a platform without it (the Windows build of the provider, for instance) the spec is refused before any volume is created. For each runner the provider:

1. creates a Cinder volume from the snapshot, named after the runner, with the pool metadata;
2. waits for `available` and attaches it to the provider's own server (Nova), then waits for `in-use`;
3. finds the disk under `/dev/disk/by-id` by its serial, checks its size, and calls the offline editor with the runner name;
4. fsyncs, detaches, waits for `available`;
5. creates the server with that volume as root (`source_type=volume`, `delete_on_termination=true`).

Any failure after the volume exists detaches and deletes it. Every wait is bounded (volume 10 min, attach 2 min, device 60 s).

Provider config keys (top level of the provider TOML file, not overridable by extra specs):

* `provider_server_id`: the Nova UUID of the server running the provider. When unset it is read from the instance metadata (`meta_data.json`, `uuid`); when neither is available the spec is refused.
* `metadata_url`: overrides the metadata URL (default `http://169.254.169.254/openstack/latest/meta_data.json`).

Host setup: the udev rule gives the group `garm-disks` (never the root-equivalent `disk` group) read/write access to a disk, and it FAILS CLOSED: access is granted only when every condition of a grant line holds (whole disk, virtio-blk `vd*` or QEMU SCSI, and a serial shaped like a Cinder volume serial, the first 20 characters of a lowercase UUID), and a disk whose serial is on the exclusion list never matches. The serial is read from the key each bus really provides: a virtio-blk disk (`vd[a-z]*`) matches `ATTRS{serial}` (the kernel's sysfs attribute; udev never sets `ID_SERIAL_SHORT` for it), a QEMU SCSI disk (`sd*`) matches `ENV{ID_SERIAL_SHORT}` (set by `scsi_id --export`, systemd v257 `src/udev/scsi_id/scsi_id.c` line 441), and the exclusion list is written for both keys. `rulegen` refuses a serials file that lists no disk (the host always has one, so an empty list means `lsblk` failed) unless `-allow-empty` is passed. No probe (no `lsblk`, no mount test) takes part in the decision, so a probe that fails cannot grant. `task garm:udev:install GARM_SSH=... GARM_KNOWN_HOSTS=... GARM_UNIT_USER=<user of the garm unit>` reads the serial of every disk present on the host at that moment (`lsblk --nodeps --output SERIAL`), generates the rule with `deploy/udev/rulegen` (golden-file tested), writes those serials into it as explicit exclusions, installs it as a root-owned file, creates the group, adds that user to it and reloads udev. Disks used by fstab, LVM, ZFS or md are therefore never matched. `GARM_UNIT_USER` has no default: set it to the user the garm unit really runs as, and restart garm so the group membership applies. Residual risk: a Cinder-shaped volume attached to the host AFTER the install (for example a new data volume of the host itself) is not on the exclusion list and would be granted to `garm-disks`; re-run the task after attaching any volume to the host. The rule file is owned by root, so the garm user cannot grant itself access to a serial; no further root-owned marker is required.

Cleanup: every volume created for an offline rename carries the volume metadata `garm-offline=<runner name>`, `garm-offline-created=<RFC 3339 UTC time>` and `garm-offline-host=<Nova server id of the GARM host>` (all set last, so a user property cannot backdate or re-assign them). A volume is detached and deleted in all paths of a call, including when the context is cancelled. A process killed by SIGKILL can still leave a volume behind. The next `CreateInstance` runs a reaper that lists the volumes in ANY state and reaps only a volume that (1) carries the `garm-offline` metadata AND a `garm-offline-host` equal to this host's server id (two GARM hosts sharing a project never reap each other's volumes; a volume with no such stamp, such as one created by an earlier build, is left alone and must be removed by hand), (2) is `available`, in `error*`, or `in-use` attached to this host (a tagged volume attached to another server, an untagged one, and one in `creating` or `deleting` are left alone), (3) is older than an age floor (the sum of the bounded waits of a create plus 5 minutes). The age is the `created_at` that Cinder reports, replaced by the `garm-offline-created` stamp when that stamp parses as RFC 3339; a volume whose age can be read from neither is never old enough, and (4) whose lock it can take. Each create holds an exclusive `flock` on `/run/garm-offline/<volume id>.lock` from the creation of the volume until the hand-off to Nova; the reaper uses `LOCK_EX|LOCK_NB` and skips a volume it cannot lock, so a create running in another process (GARM starts one provider process per command) never loses its volume. The kernel drops the lock when its holder dies, SIGKILL included. The directory must be private to the user of the garm unit (mode 0700): the unit file `deploy/garm.service.d/10-fork.conf` sets `RuntimeDirectory=garm-offline` and `RuntimeDirectoryMode=0700`, and a create refuses to start when the directory is missing, not owned by that user or open to others. One call reaps at most 5 volumes; a reap error is logged even when the create succeeds. A lost Cinder reply is covered because the metadata travels in the create request itself: the volume exists with its tags, and the reaper finds it in `available` or `error` once it is old enough. NOT covered: a volume younger than the age floor (a later call reaps it, so reaping happens only while GARM keeps creating runners); a volume whose metadata was removed by someone else; lock files of volumes that no longer exist (`/run` is cleared at reboot).

### Boot volumes created by the provider (`garm-boot`)

With `"boot_from_volume": true` and either `boot_source_snapshot_id` or a pool image, the provider creates the Cinder root volume itself instead of letting Nova build it from a block device mapping. Nova waits for a volume to become `available` for about 183 s (`block_device_allocate_retries` 60 x `block_device_allocate_retries_interval` 3 s) and then aborts the build; the volume stays behind and fills the project quota. The provider instead:

1. creates the volume with the metadata `garm-boot=<runner name>`, `garm-boot-host=<Nova server id of the GARM host>`, `garm-boot-created=<RFC 3339 UTC time>` and `garm-boot-timeout=<seconds>` in the create request itself (set last, so user properties cannot override them);
2. holds an exclusive `flock` on `/run/garm-offline/<volume id>.lock` (same private directory as the offline rename, mode 0700) from the creation until the server create returned;
3. waits for `available`, bounded by `create_timeout_seconds` (5 minutes when unset);
4. boots the server from that volume (`source_type=volume`, `delete_on_termination=true`);
5. on any failure after the volume exists, deletes it in the same call. A volume still `creating` cannot be deleted: it is logged and left in place, to be reaped by `GarbageCollect` (#33) once that is deployed.

When the host server id cannot be determined (no `provider_server_id`; the metadata service is asked up to 4 times, 2 s apart, before giving up) or the lock directory is unusable, the provider falls back to the former Nova-built volume (no tags, no cleanup). The fallback is recorded on the server itself: the runner server is created with the property `garm-boot-volume=untagged:<reason code>`, the code being `lock-dir` (the lock directory is unusable) or `no-host-id` (the host server id is unknown). Only the code is stored, never the error text: the runner guest can read its own metadata, and an error can carry a user, a host or a query string. That property is the durable signal. Nova's server list has no metadata filter, so list the properties and look for the `garm-boot-volume` key: `openstack server list --long -c ID -c Name -c Properties -f json` (add `--all-projects` if you are an admin and the runners live in another project), or read one server with `openstack server show <server> -c properties`. The full reason is logged on the provider's stderr and returned as the `provider_fault` of the instance, but neither lasts: the `provider_fault` is TRANSIENT (GARM overwrites it on the instance's first status callback or heartbeat), and GARM discards the provider's stderr when the call exits zero, so stderr is seen only when the call fails. Fix the cause (set `provider_server_id`, make `/run/garm-offline` private to the garm user) rather than living with the fallback.

Timeouts: `create_timeout_seconds` (T, default 120 for the server, 5 minutes for the volume when unset) now bounds BOTH the wait for the volume to become `available` AND, separately, the wait for the server to reach `ACTIVE`, so one `CreateInstance` can take up to 2 x T plus the API calls, not T. Check that 2 x T stays under GARM's runner bootstrap timeout (`runner_bootstrap_timeout` of the pool, which GARM counts from the instance's creation) and under the provider's `exec_timeout_seconds` in GARM's provider config, otherwise GARM kills the provider process or the runner while the provider is still waiting, and the volume then depends on the cleanup path (a killed process cannot delete it; `GarbageCollect` would). A failed create also runs its in-path cleanup before the provider returns: deleting the server (up to 120 s) and waiting for the volume to become deletable (up to 5 minutes), so the worst case is 2 x T + 120 s + 300 s plus the API calls. Rule: `exec_timeout_seconds` > 2 x T + 480 s (2 x T + 120 + 300 + 60 s of margin).

The boot volume is created without an availability zone (image-sourced volumes in particular): Cinder uses its default, and a Nova availability zone that differs from it is not honoured for the volume. The same holds for snapshot-sourced volumes: the provider sends no zone.

### Orphan volume garbage collection (`GarbageCollect`)

A volume can still leak (a crash between the volume create and the server create, a volume stuck in `creating`). The provider answers the command `GarbageCollect`, which GARM (or an operator) runs with `GARM_COMMAND=GarbageCollect`, `GARM_CONTROLLER_ID`, `GARM_PROVIDER_CONFIG_FILE` and `GARM_INTERFACE_VERSION` set (no `GARM_POOL_ID`). It is handled in `main.go` before the garm-provider-common dispatcher.

* stdin: `{"known_instances":["<runner name>", ...],"snapshot_time":"<RFC 3339 time at which GARM read its list>"}`, at most 16 MiB (room for the 50000 names of at most 256 characters), 50000 names, each 1 to 256 characters. Unknown fields are IGNORED (GARM's contract may grow the request); a duplicate top-level key (compared case-insensitively, even for an unknown field), any top-level key with a non-ASCII byte (the JSON decoder folds U+017F to `s` and U+212A to `k`, so such a key could shadow a real one) and trailing data are refused. `snapshot_time` is required: it is refused when missing, not RFC 3339, or more than 5 minutes ahead of this host's clock. A missing, empty or invalid stdin makes the command exit non-zero and reap nothing (OpenStack is not even contacted).
* stdout: `{"reaped":[{"kind":"volume","id":"...","name":"...","reason":"..."}],"skipped":N,"failed":[{"id":"...","name":"...","error":"..."}]}`. `skipped` counts volumes stamped for this host, of an unknown runner, that were left alone because of their state, age, lock, a change seen under the lock or the per-call bound. `failed` lists volumes whose lock, re-read or delete failed. When the pass ran, the full result is written and the exit status is ZERO, even with entries in `failed` (each one is also logged on stderr, but GARM discards stderr after an exit of zero, so those lines surface only when every attempt failed; a partial failure is visible only in the stdout JSON and in the next pass, which retries the volume), EXCEPT when at least one delete was tried and every tried delete failed: the full result is still written, but the exit status is NON-ZERO so that GARM warns (a partial failure stays zero; a dry run never fails this way). A pass where every Get or lock fails, so that no delete was attempted, also exits zero: its volumes are all in `failed`, but only the stdout JSON shows it, so check that array when GARM reports nothing reaped for a long time. The exit status is non-zero only when the pass could not run (bad input or environment, OpenStack unreachable) or was stopped by a cancelled context (the partial result is still written).

A volume is reaped only when ALL of these hold:

1. it carries the metadata `garm-boot` (or `garm-offline`); an untagged volume is never touched;
2. its host stamp (`garm-boot-host` / `garm-offline-host`) equals the Nova server id of this host;
3. its runner name is NOT in `known_instances`;
4. its status is `available` or `error*` (never `creating`, `downloading`, `deleting`, `in-use`) and it has no attachment;
5. it is older than the age floor: for `garm-boot`, the larger of 30 minutes and twice the stamped `garm-boot-timeout` (capped at 24 h) plus 15 minutes; for `garm-offline`, the offline floor. The creation time is the LATER of the stamp and Cinder's `created_at` (a forged stamp cannot make a volume look older); no creation time means no reap;
5b. that creation time is strictly BEFORE `snapshot_time`: a volume created at or after GARM's snapshot may belong to a runner that is alive but absent from the list;
6. the exclusive non-blocking `flock` on `/run/garm-offline/<volume id>.lock` is obtained, so a volume of a call still in flight is never taken. Under the lock the volume is read again and rules 1 to 5b are re-checked on the fresh state;
7. if it carries a controller stamp (`garm-controller-id`), that stamp equals `GARM_CONTROLLER_ID`; a volume stamped for another controller is left alone and not counted. An unstamped volume follows the rules above.

At most 10 volumes are ATTEMPTED per call (failed deletes count, not only successes); run it again for more. The context is checked before each delete; a delete already in flight may finish. `GARM_PROVIDER_GC_DRY_RUN=1` lists what would be reaped without deleting anything (the `reason` is prefixed with `dry-run:`). The host id comes from `provider_server_id` or the metadata service, as for the boot volume.

Whatever interval is set in garm, these provider-side limits bound each pass: the age floor of rule 5 (so a short interval never reaps a young volume), `snapshot_time`, the state and attachment checks, the host and controller stamps, the lock, the 10-volume cap per call, and `GARM_PROVIDER_GC_DRY_RUN=1` to try a pass without deleting.

Security: anyone in the OpenStack project who can write volume metadata can add or remove a tag, so a tag alone proves nothing. The host stamp, the controller stamp and the volume name are FORGEABLE by any project member. The real defence is the combination of state (available or error), no attachment, age, `snapshot_time` and the lock. Consequence: the credentials GARM uses could delete an old, unattached volume that someone forged the tags of; an untagged volume is never deleted, and a volume stamped for another host or controller is skipped.

Golden image prerequisites: the offline editor (`internal/winedit`) opens the disk the provider attached (the whole disk, through the `/dev/disk/by-id` device) and walks the chain `GPT` -> one Basic Data partition (type `EBD0A0A2-B9E5-4433-87C0-68B6B72699C7`) -> NTFS, read-only -> the extent map of `/Windows/System32/config/SYSTEM`. It writes ONLY the bytes of that file, through that extent map, flushes the hive and the device, then re-opens and re-reads the hive to check every value. It never formats, never replays a journal and never grows a value, so the image must be prepared as follows:

* the volume holds exactly one Basic Data partition with a Windows NTFS volume (a Basic Data partition that is not a Windows volume is ignored; two Windows volumes are refused as ambiguous). A partition whose NTFS open fails, or in which `/Windows/System32/config/SYSTEM` cannot be found, is skipped as "not a Windows volume", so a corrupt Windows partition is reported as `no NTFS Basic Data partition holds /Windows/System32/config/SYSTEM (partition N: not a Windows volume: ...)` (`ErrNoWindows`) and not as corruption. Only the parenthesised driver error after `not a Windows volume:` shows the corruption: when that error appears for a disk that should hold Windows, read it and check the filesystem of the golden image first;
* the image was shut down cleanly: no hibernation, Fast Startup off, no pending `SYSTEM.LOG1`/`SYSTEM.LOG2` to replay. A volume with the NTFS dirty flag, and a hive whose sequence numbers differ, are refused and nothing is written;
* the SYSTEM hive file is non-resident, not compressed, not encrypted and not sparse (the NTFS driver refuses it otherwise). Its NTFS initialized size may be below its data size, which is how Windows leaves a hive it has just grown: the bytes past the initialized size are read as zeros, whatever the clusters hold, and are never written. A value stored there is refused in the rehearsal, before anything is written;
* in EVERY `ControlSet00N`, `Control\ComputerName\ComputerName`\`ComputerName` (the NetBIOS name) and `Services\Tcpip\Parameters`\`Hostname` and `NV Hostname` exist as `REG_SZ` values, already sized for the longest runner name: a placeholder of 15 characters for `ComputerName`, of 63 for `Hostname` and `NV Hostname` (a value is rewritten in place and never reallocated). A value that does not fit is reported as an error naming the golden-image requirement, and nothing is written because the whole edit is first rehearsed on a memory copy of the hive;
* the cloudbase-init `SetHostNamePlugin` must be removed and NetBIOS over TCP/IP must be off;
* the image must NOT be generalized: it is an installed, specialized Windows kept as it is, with no `sysprep /generalize` run on it (the specialize pass of the next boot would set another computer name, which is what the editor exists to avoid). The editor refuses an image whose `SYSTEM\Setup` key has a non-zero `SystemSetupInProgress`, `OOBEInProgress` or `SetupType` value (error `ErrGeneralized`, nothing is written); one of those values with a type other than DWORD is a malformed hive (`ErrMalformedHive`), not a generalized image. The editor only opens the SYSTEM hive: it cannot read `ImageState` under `SOFTWARE\Microsoft\Windows\CurrentVersion\Setup\State` (the state the Microsoft Windows Setup states page documents), so a generalized image that left those SYSTEM values at zero is not detected;
* the SYSTEM hive is bounded like a real one: at most 256 subkeys under the root and at most 8 `ControlSet00N` keys, each name once (`ErrTooManyKeys`, `ErrDuplicateControlSet`), and the NTFS driver materialises at most 8 MiB per directory read (`Editor.MaxNTFSRead` changes the bound; a read over it fails with `ErrReadLimit`, a limit and not a wrong disk; a partition that hits it was not read and may hold the real hive, so the disk is refused even when another partition yields a hive);
* the whole offline edit runs under a deadline: `OfflineSpec.EditTimeout`, `DefaultEditTimeout` (5 minutes, far above the seconds a 12 MB SYSTEM hive takes) when zero. The deadline is checked before every read of the disk: a slow device is cut at its next read, the edit is refused with `context.DeadlineExceeded` and nothing is written. A single read that never returns is not interrupted, since a block read has no cancellation; that case is left to the detach and volume timeouts. Once the first byte is written the apply phase runs to the end, so the deadline never leaves a half write, and the verification re-read runs under its own bound (`VerifyTimeout`, one minute, checked between targets), detached from the edit deadline: a deadline that expires after a complete write does not discard a good volume.

Runner names must be 1 to 63 characters of letters, digits and hyphens, not starting or ending with a hyphen; they are stored lowercase in `Hostname` and `NV Hostname`.

The GARM unit runs as `User=garm` / `Group=garm`, so that user (through the `garm-disks` group of the udev rule above) needs read and write access to the attached `/dev/disk/by-id` device; without it the edit fails before anything is written.

Runner name length: GARM names runners `<prefix>-<id>` (`runner/pool/pool.go:1101` in cloudbase/garm), the default prefix being `garm` (`params/const.go:32`) and the id the base62 form of a 9-character shortid (`util.NewID`, garm-provider-common `util/util.go:272`), at most 13 characters. With the default prefix a name is at most 18 characters; no prefix length limit was found in GARM, so a longer `runner_prefix` can exceed the 15-character NetBIOS name, which the editor shortens to its last 15 characters (uppercase, a leading `-` or `.` stripped) while the full lowercase name (at most 63) goes to `Hostname`. The last characters are kept because the id is the big-endian base62 form of the shortid bytes (`shortid.go:182-204`, `util/util.go:266-278`): its leading digits are the slowly changing high part of the timestamp, so runners created close together share them and only the trailing digits tell them apart.

*NOTE*: The `extra_context` spec adds a map of key/value pairs that may be expected in the `runner_install_template`.
The `runner_install_template` allows us to completely override the script that installs and starts the runner. In the example above, I have added a copy of the current template from `garm-provider-common`, with the adition of:

```bash
{{- if .ExtraContext.GolangDownloadURL }}
curl -LO {{ .ExtraContext.GolangDownloadURL }}
rm -rf /usr/local/go && sudo tar -C /usr/local -xzf go1.22.4.linux-amd64.tar.gz
export PATH=$PATH:/usr/local/go/bin
{{- end }}
```

*NOTE*: `runner_install_template` is a [golang template](https://pkg.go.dev/text/template), which is used to install the runner. An example on how you can extend the currently existing template with a function that downloads, extracts and installs Go on the runner is provided above.


To set it on an existing pool, simply run:

```bash
garm-cli pool update --extra-specs='{"network_id": "542b68dd-4b3d-459d-8531-34d5e779d4d6"}' <POOL_ID>
```

You can also set a spec when creating a new pool, using the same flag.

Workers in that pool will be created taking into account the specs you set on the pool.