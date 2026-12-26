# android-tailscaled

A Magisk / KernelSU / APatch module that runs **upstream tailscaled** on rooted Android (arm64) in kernel TUN mode, with a WebUI.

- **Up to date**: CI builds the latest [tailscale](https://github.com/tailscale/tailscale) release daily, applying a small patch set ([`patches/`](patches)).
- **Plain CLI**: `tailscale` works as-is (`su -c 'tailscale status'`), no wrappers or extra flags.
- **Coexists** with VPN apps and root TPROXY proxies (e.g. MaterialXray): Tailscale's packet marks and routing rules stay clear of Android's and theirs.
- **WebUI** (KernelSU / APatch / MMRL): status, devices, exit node, preferences, daemon settings, logs.

## Install

1. Download the zip from [Releases](https://github.com/AetherMagee/android-tailscaled/releases/latest) and install it in your root manager. The daemon starts right away.
2. Log in from the WebUI, or run `su -c 'tailscale up'` and open the printed link.

Updates arrive through the root manager's built-in module updater.

## Usage

| | |
|---|---|
| `tailscale ...` | the normal Tailscale CLI |
| `tailscaled.service {start\|stop\|restart\|status\|hosts-check\|log}` | manage the daemon and check Systemless Hosts |
| `/data/adb/tailscale/tailscaled.conf` | daemon settings (port, TUN/userspace, rule priority, extra flags) |
| `/data/adb/tailscale/` | node state, socket and logs; kept on uninstall |

On KernelSU, `tailscale` and `tailscaled.service` are on PATH only with a mounting metamodule (e.g. meta-overlayfs). Without one, the daemon, WebUI and Action button still work; call the CLI by full path: `/data/adb/modules/android-tailscaled/system/bin/tailscale`.

Toggling the module in the root manager stops/starts the daemon immediately. Marking it for removal also stops the daemon so it can clean up hosts before reboot. A module that was disabled at boot needs a reboot (or the WebUI's Start button) after re-enabling.

### Resolve tailnet hostnames

Enable a systemless hosts provider in your root manager and reboot. In the WebUI, go to **Daemon → Resolve tailnet hostnames → Save and restart**. You can also set `SYNC_HOSTS=1` in `tailscaled.conf` and restart the service. It's off by default.

The toggle requires a writable hosts file from an enabled module. Supported setups include direct file bind mounts, overlays on `/system/etc` with the module's `system/etc` as the upper directory, and NoMount (e.g. bindhosts on KernelSU). For NoMount, the helper checks for a single global rule redirecting `/system/etc/hosts` to the provider's `system/etc/hosts` file and writes directly to that file. Run `tailscaled.service hosts-check` to diagnose an unavailable toggle.

To use bindhosts without ad blocking, keep the module enabled, turn off scheduled blocklist updates and run `su -c 'sh /data/adb/modules/bindhosts/bindhosts.sh --force-reset'`. This resets the file to localhost and bindhosts custom entries. Running bindhosts' Action or updating its lists can restore blocking.

The helper subscribes to the local daemon's event stream and syncs names at startup, on reconnect and when devices or connection state change. It includes this device and offline peers in the current tailnet. Apps using Android's resolver can use short names like `nas` and full names like `nas.example.ts.net`. Existing hosts entries take priority. Short names can shadow LAN names, and apps that read the hosts file can see these device names and addresses.

The helper uses inotify to restore its marked block if a hosts manager rewrites the file. Disconnecting or logging out clears the block when the daemon reports the change. Stopping the service, disabling sync and restarting, or uninstalling clears it immediately while the provider is available. Turn off sync before removing the hosts provider.

### Cellular and idle behavior

The daemon uses Android's TCP keepalive defaults and skips captive portal probes on `rmnet` and `ccmni` cellular interfaces, including their `v4-` counterparts. After a brief sleep it checks for network changes locally. A Wi-Fi or cellular handoff still triggers network discovery, as does waking after 10 minutes or more.

Staying reachable still requires some traffic, including control and relay messages. Optional hosts sync waits for local socket and file events without polling, scheduling wakeups or pinging peers. If the socket or hosts provider becomes unavailable, the helper retries with exponential backoff.

### Routing priority

Tailscale installs one policy rule, `not fwmark 0x40000000/0x60000000 lookup 52`, at `IP_RULE_PRIORITY`:

- `9999` (default): after TPROXY proxies (MaterialXray's rule is at 9990, its probes at 9991-9998), before all of Android's own rules (10000+), so tailnet IPs win over VPN apps. Proxied apps reach the tailnet only if the proxy bypasses `100.64.0.0/10` (MaterialXray's "Bypass LAN"). With an exit node, the proxy's own upstream traffic goes through the exit node.
- `5270`: upstream's default, Tailscale before everything. MaterialXray refuses to start TPROXY with a rule ahead of its own.

## What the patches change

| Patch | Why |
|---|---|
| detect Android (`/dev/__properties__`) | gate the rest on Android |
| fwmark bits → 29-30 (`0x60000000`) | upstream's `0xff0000` overlaps netd's bits 16-20; MaterialXray uses 21-28 |
| connmark rules appended, not inserted at 1 | MaterialXray requires its guard first in mangle OUTPUT |
| single fall-through ip rule | Android keeps default routes in per-network tables, so upstream's `main` + `unreachable` rules cut tailscaled off |
| `TS_IP_POLICY_PREF_BASE` | make the priority configurable |
| socket/state in `/data/adb/tailscale` | `tailscale` CLI works without `--socket` |
| no-op OS DNS configurator | Android has no `resolv.conf` |
| netd's protected-from-VPN bit on tailscaled's sockets | VPN apps don't capture Tailscale's own traffic |
| mobile TCP keepalives, portal checks and wake handling | avoid redundant network probes on Android |
| Tailscale SSH as `root` | no `/etc/passwd`/`getent` on Android; toybox `id` lacks `-z`; Android PATH. Sessions start in `/data/adb/tailscale/home` with `/system/bin/sh` |

Also omitted from the build: `portlist` (no reporting of listening services to the control plane) and server-only features (AWS, Kubernetes, systemd, …).

## Limitations

- arm64 only.
- Hosts sync covers device names only. It doesn't configure split DNS, and apps with their own resolver can bypass it. Tailnet IPs work and 100.100.100.100 answers direct queries.
- Tailscale SSH supports only the `root` user (`ssh root@<device>`); allow it in your tailnet policy.
- Advertising an exit node or subnet routes is untested.
- Android's per-app background network restrictions apply to tailnet traffic, the same as for any VPN.

## Building

```sh
./build.sh            # latest upstream release
./build.sh v1.104.1   # specific tag
```

Needs Go and git. Produces `dist/android-tailscaled-<tag>-r<REVISION>.zip`. Bump `REVISION` to release module-only changes. `CHANGELOG.md` and release notes are generated by CI from `feat:`/`fix:` commit subjects since the previous release.
