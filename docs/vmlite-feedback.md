# vmlite feedback: running a persistent test VM

Feedback gathered while using **vmlite v0.3.0** to host a long-lived Ubuntu
24.04 guest as an agint Git remote. The setup is intentionally closer to
infrastructure than to a demo: persistent state, a systemd service inside the
guest, a reserved address, and reboot survival.

| | |
| --- | --- |
| vmlite | v0.3.0 |
| Host | Ubuntu / kernel 6.8.0-149, libvirt 10.0.0, QEMU 8.2.2 |
| Guest | Ubuntu 24.04 cloud image, 1.5 GiB RAM, 2 vCPU, 4 GiB disk |
| Storage | VM disk and image cache on an NFS mount (`/mnt/totalnet/archivos`) |
| Networking | libvirt `default` NAT network, bridged to the host |
| Goal | `git push`/`clone` and JSON API calls against the VM from the host |

> These reports are filed on the test instance as issues **#1–#17** in
> `vmlite/vmlite`. This document remains the upstream-ready writeup; the issues
> are the live tracker.

## Summary

| ID | Priority | Issue |
| --- | --- | --- |
| VML-01 | P0 | State directory is not discoverable; every command needs `-state-dir` |
| VML-02 | P0 | `vmlite list` reports no VMs for non-default state directories |
| VML-03 | P0 | `init --template cloud-image` produces a config that fails validation |
| VML-04 | P0 | URL sources require a SHA-256 but there is no helper |
| VML-05 | P0 | No supported way to get a stable guest IP or MAC |
| VML-06 | P0 | No autostart or boot-ordering support for persistent VMs |
| VML-07 | P0 | No generated SSH config for guest access |
| VML-08 | P0 | No scripted/stdin mode for `vmlite ssh`; background processes hang |
| VML-09 | P1 | Name-based commands are inconsistent across subcommands |
| VML-10 | P1 | No JSON output for automation |
| VML-11 | P1 | `scp` can only upload |
| VML-12 | P1 | Image cache layout is undocumented and hard to reuse offline |
| VML-13 | P1 | Provisioner lifecycle and logging are unclear |
| VML-14 | P1 | `destroy` does not accept a managed VM name |
| VML-15 | P2 | `status` hides the address until SSH is ready |
| VML-16 | P2 | Low-memory warning is noisy for small test guests |
| VML-17 | P2 | QEMU startup failures are not surfaced in `status`/`inspect` |

---

## P0 — setup blockers

### VML-01: State directory is not discoverable

`up`, `ssh`, `scp`, `status`, `inspect`, and `destroy` all need the same
`-state-dir` value. The value is not stored in the config, so a wrapper script
must thread it through every invocation and remember it across sessions.

```sh
vmlite up -state-dir /mnt/totalnet/archivos/agint-vm vm.json
vmlite ssh -state-dir /mnt/totalnet/archivos/agint-vm vm.json   # required
vmlite status -state-dir /mnt/totalnet/archivos/agint-vm vm.json # required
```

**Request**

- Accept `state_dir` in the config, or honor `VMLITE_STATE_DIR`.
- Alternatively, record the chosen state dir next to the config or in a central
  registry and infer it from the VM name.
- Make `vmlite list -state-dir …` work (see VML-02).

**Workaround used**: a shell wrapper that injects `-state-dir` for every
subcommand.

### VML-02: `vmlite list` reports no VMs for non-default state directories

With a VM created using `-state-dir`, `vmlite list` prints `no VMs`, while
libvirt knows about the running domain. This is confusing because it looks like
the VM was lost.

```sh
vmlite up -state-dir /mnt/totalnet/archivos/agint-vm vm.json
vmlite list
# no VMs

virsh -c qemu:///system list --all
# 4  agint-test  running
```

**Request**

- List domains found across known state dirs, or consult libvirt and map domains
  back to configs.
- At minimum, accept `-state-dir` and document that `list` is scoped to the
  default location.

### VML-03: The cloud-image template is not runnable out of the box

`vmlite init --template cloud-image` writes a source path under
`/var/cache/vmlite/`, but that file does not exist on a fresh install, and
`validate` rejects the config:

```sh
vmlite init --template cloud-image vm.json
vmlite validate vm.json
# vmlite: source.path "/var/cache/vmlite/ubuntu-24.04.img" is not accessible:
#   stat /var/cache/vmlite/ubuntu-24.04.img: no such file or directory
```

**Request**

- Make the template use a URL + digest and let `up` populate the cache, or add an
  explicit `init --download` / `--url` mode.
- `validate` should accept a URL source whose cache is not populated yet; the
  current behavior forces users to hand-edit the config before they can validate.

### VML-04: URL sources require a SHA-256 but there is no helper

For URL media, validation requires a 64-character digest:

```text
vmlite: invalid config "vm.json": source.sha256 must be a 64-character hex
digest for URL media
```

The digest exists next to the image, but users must find it manually:

```sh
curl -fsS https://cloud-images.ubuntu.com/noble/current/SHA256SUMS
```

**Request**

- `vmlite image digest <url>` that resolves the matching `SHA256SUMS` entry.
- A `source.sha256: "auto"` mode for well-known cloud-image layouts.
- Include the `SHA256SUMS` URL in the validation error message.
- Keep the digest requirement itself: it caught a stale template reference.

### VML-05: No supported way to get a stable guest IP or MAC

`network` supports only `mode`, `bridge`, and `model`. A persistent test remote
needs a stable address; the only way we found was manipulating libvirt directly
and rebooting the guest:

```sh
virsh -c qemu:///system net-update default add ip-dhcp-host \
  "<host mac='52:54:00:36:19:e7' name='agint-test' ip='192.168.122.50'/>" \
  --live --config
```

**Request**

- `network.ip` and optional `network.mac` fields, applied as a persistent DHCP
  reservation.
- `vmlite ip <name>` (with `--wait`) to print the current address.
- If user-mode networking is preferred, expose host port forwarding
  (`hostfwd`) so the host can reach guest SSH/HTTP without a NAT address.

### VML-06: No autostart or boot-ordering support

`vmlite up` does not enable libvirt autostart, so a VM described as permanent
disappears after a host reboot unless the user runs `virsh autostart`.

A state directory on a network mount adds another failure mode: the domain can
start before the mount is available, and QEMU cannot open the qcow2.

**Request**

- `autostart: true` in the config, or `vmlite autostart <name>`.
- `vmlite install-service <name>` generating a systemd unit with
  `RequiresMountsFor=<state-dir>` and `After=network-online.target`, instead of
  relying on libvirt autostart ordering.
- Warn during `up` when the state dir is on a network filesystem and autostart
  is enabled.

### VML-07: No generated SSH config for guest access

The guest key, port, and address are known to vmlite but not exposed to tools
such as `git`, so a fresh clone fails host-key verification unless the user
writes an SSH config block by hand:

```text
Host agint-test
  HostName 192.168.122.50
  Port 2222
  User agint
  IdentityFile ~/.local/share/agint-vm/client_ed25519
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
```

**Request**

- `vmlite ssh-config <name> [--alias NAME]` that writes or prints a managed
  block.
- Or `vmlite remote <name>` that emits a ready-to-use `git remote add` command.
- Support `ssh.key`/`ssh.user` overrides consistently with the generated block.

### VML-08: `vmlite ssh` has no script or stdin mode; background processes hang

Two related problems:

1. Multi-line setup had to be uploaded as a file and executed with
   `sudo bash /tmp/bootstrap.sh`; there is no `--script` or stdin mode.
2. A server started in the guest without full detachment made the SSH command
   hang, because the background process inherited the session's stdio.

**Request**

- `vmlite ssh --script bootstrap.sh <name>` (or accept stdin) and document that
  `-command` runs through a shell.
- A `--background`/`--detach` helper that redirects stdio and uses `setsid`.
- A short docs section showing how to keep a daemon running after the command
  returns.

**Workaround used**:

```sh
setsid sh -c "/usr/local/bin/agint serve ... >/var/log/agint.log 2>&1" \
  </dev/null >/dev/null 2>&1 &
```

---

## P1 — workflow improvements

### VML-09: Name-based commands are inconsistent

The help text says `start`, `stop`, and `restart` accept a managed VM name in
place of a config path. `ssh`, `scp`, `status`, `inspect`, and `destroy` still
require a config path, and they also require `-state-dir` (VML-01).

**Request**: accept the managed name everywhere, resolving the config and state
dir from the registry.

### VML-10: No JSON output

Automation currently parses human output:

```sh
vmlite inspect vm.json | awk '/^IP:/ { print $2; exit }'
```

**Request**: `--json` for `list`, `status`, and `inspect`, with stable fields:
`name`, `state`, `ip`, `mac`, `disk`, `domain`, `provisioners`.

### VML-11: `scp` only uploads

`vmlite scp` copies a host file into the guest. There is no supported way to
retrieve logs, tokens, or artifacts.

**Request**: a download direction (`vmlite scp --download <remote> <local>`) or a
`vmlite cp` command, ideally with `--recursive`.

### VML-12: Image cache layout is undocumented

The cache path behaves as a directory. The stored file is named
`<shortsha>-<basename>`, which we discovered only by inspecting the resulting
path. To reuse a pre-downloaded image with `--offline`, we had to copy it to the
exact generated name:

```text
<cache>/04e8f2461a16a44e-noble-server-cloudimg-amd64.img
```

**Request**

- Document the cache layout and `--offline` behavior.
- Accept a directory or a direct file path for `source.cache`.
- Add `vmlite cache add <url>` and `vmlite prune` for cleanup.

### VML-13: Provisioner lifecycle and logging are unclear

The schema exposes `run: once|always`, uploads, inline scripts, and env, but the
documentation does not answer practical questions:

- Does `run: always` execute on `vmlite up`, on `vmlite provision`, or both?
- Where does provisioner output go?
- Are uploads re-applied when a `once` provisioner is skipped?
- Is there a per-provisioner timeout, or only the global `vmlite provision
  --timeout`?

**Request**: per-provisioner timeout, streamed logs, and a clear lifecycle
section with examples. `vmlite provision --dry-run` and the recorded provisioner
state are already useful.

### VML-14: `destroy` does not accept a managed VM name

`vmlite destroy vm.json -force` works, but the docs style for `start`/`stop`
suggests names should work. Make `vmlite destroy <name> -force` resolve the config
and state automatically.

---

## P2 — polish

### VML-15: `status` hides the address until SSH is ready

`vmlite inspect` showed the IP while `vmlite status` did not print it until the
guest was reachable. For boot debugging, showing the libvirt DHCP lease and
domain state early is useful.

### VML-16: Low-memory warning is noisy for small test guests

Ubuntu 24.04 at 1.5 GiB prints:

```text
WARNING  Requested memory 1536 MiB is less than the recommended 3072 MiB
```

The guest ran the forge, Git, and OpenSSH comfortably. Consider allowing
`--quiet`/`--no-warn` or making the recommendation advisory per workload.

### VML-17: QEMU startup failures need visibility

If QEMU cannot open a disk (permissions, network mount not ready, AppArmor), the
failure should be visible in `status`/`inspect` with the QEMU log path and the
last error lines, rather than only in libvirt logs. We did not hit this with the
NFS state directory, but it is the likely failure mode for persistent setups.

---

## Suggested configuration and commands

```json
{
  "name": "agint-test",
  "memory": 1536,
  "cpus": 2,
  "os_variant": "ubuntu24.04",
  "state_dir": "/mnt/totalnet/archivos/agint-vm",
  "autostart": true,
  "source": {
    "type": "cloud_image",
    "url": "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img",
    "sha256": "auto",
    "cache": "/mnt/totalnet/archivos/agint-vm/cache"
  },
  "disk": { "size": 4, "format": "qcow2" },
  "network": {
    "mode": "auto",
    "mac": "52:54:00:36:19:e7",
    "ip": "192.168.122.50"
  },
  "ssh": {
    "user": "ubuntu",
    "key": "~/.local/share/agint-vm/client_ed25519",
    "alias": "agint-test"
  }
}
```

```sh
vmlite up vm.json
vmlite ip agint-test --wait
vmlite ssh-config agint-test
vmlite ssh --script bootstrap.sh agint-test
vmlite status --json agint-test
vmlite scp --download agint-test:/var/log/agint.log ./agint.log
vmlite install-service agint-test
vmlite destroy --force agint-test
```

## What worked well

- `vmlite doctor` is a useful preflight; it caught nothing missing and gave
  confidence about KVM/libvirt.
- `vmlite validate` rejects bad configs early and the error messages are precise
  (the SHA-256 message in particular).
- `vmlite init --stdout` and `--list` make templates discoverable.
- `-state-dir` works as advertised; disks and seed ISOs land where expected.
- URL + digest verification prevented silently using a stale image.
- `vmlite scp`, `vmlite ssh -command`, `vmlite restart`, and
  `vmlite destroy -force` behaved reliably.
- A qcow2 disk on an NFS mount worked without extra libvirt/AppArmor
  configuration.
- Cloud-image first boot and SSH key injection worked on the first try.

## Appendix: working setup

Host-side sequence that eventually worked (redacted paths):

```sh
# Image cache and state on persistent storage
mkdir -p /mnt/totalnet/archivos/agint-vm/cache
cp <cached-image> /mnt/totalnet/archivos/agint-vm/cache/04e8f2461a16a44e-noble-server-cloudimg-amd64.img

# Create and boot
vmlite up -offline -state-dir /mnt/totalnet/archivos/agint-vm vm.json

# Fix the address
virsh -c qemu:///system net-update default add ip-dhcp-host \
  "<host mac='52:54:00:36:19:e7' name='agint-test' ip='192.168.122.50'/>" \
  --live --config
vmlite restart -state-dir /mnt/totalnet/archivos/agint-vm vm.json

# Keep it across host reboots
virsh -c qemu:///system autostart agint-test
```

Guest service used for the forge:

```ini
[Unit]
Description=agint test forge
After=network-online.target
Wants=network-online.target

[Service]
User=agint
Group=agint
StateDirectory=agint
StateDirectoryMode=0750
ExecStart=/usr/local/bin/agint serve -data-dir /var/lib/agint \
  -ssh-addr 0.0.0.0:2222 -http-addr 0.0.0.0:8080
Restart=always
RestartSec=2
Environment=AGINT_LOG_LEVEL=info

[Install]
WantedBy=multi-user.target
```

Reproduction scripts for this setup live in `scripts/vm.sh` in the agint
repository.
