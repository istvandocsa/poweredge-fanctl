# poweredge-fanctl

[![ci](https://github.com/istvandocsa/poweredge-fanctl/actions/workflows/ci.yml/badge.svg)](https://github.com/istvandocsa/poweredge-fanctl/actions/workflows/ci.yml)

Temperature-curve fan control for Dell PowerEdge servers with iDRAC 6/7/8 (R710, R720, R730, R730xd, ...).
Runs on the host itself (bare metal or a hypervisor such as Proxmox), talks to the BMC over local IPMI.

> **Use at your own risk.** This takes fan control away from iDRAC. It is built to give control back
> whenever anything looks wrong (see Safety), but a wrong configuration can still let hardware run hotter
> than Dell intended. Start in dry-run (the default), compare its decisions with what you expect, and
> keep an eye on temperatures after switching it live. Tested on a PowerEdge R730xd (iDRAC 8) running
> Proxmox VE 9 with NVMe adapters and an HBA.

**The problem:** put any non-Dell PCIe card into a PowerEdge (an LSI HBA, an NVMe adapter, a GPU) and
iDRAC runs the fans near maximum, because it cannot read the card's temperature. An R730xd idling at
17,000 RPM is loud and wastes power.

**What this does:** a small daemon (one static Go binary) takes manual fan control over IPMI and sets one
speed from several sensor groups, each with its own curve. Whenever it cannot vouch for the result it
hands control back to iDRAC.

Configuration is one line, `profile = "quiet" | "balanced" | "cool"` (or nothing: balanced). It
**discovers** every temperature it can read (and re-checks for added/removed hardware every 10 minutes) and judges each
sensor by the **headroom to its own limit** (the limit the hardware reports); the profile decides how much
of that headroom may be used before the fans speed up:

| Group | Found via | Limit |
|---|---|---|
| cpu | hwmon `coretemp`, `k10temp`, `zenpower`, ... | `tempN_max` / `_crit` |
| nvme | hwmon `nvme` | the drive's warning temperature |
| disks | smartctl on every physical disk without hwmon (SAS, SATA); zvol/loop/dm/md/rbd skipped | SAS trip temperature, NVMe warning, 60 C default |
| disks_hwmon | hwmon `drivetemp` | `temp1_max` |
| gpu, nic, memory, chipset, other | hwmon (`amdgpu`, `i915`, `igb`, `bnxt_en`, `jc42`, `pch_*`, anything else) | their `max`/`crit` |
| bmc | every IPMI temperature sensor (inlet, exhaust, CPU, ...) | the BMC's upper non-critical threshold |
| airflow | exhaust - inlet | curve: 15 C -> min, 25 C -> 50 %, 30 C -> 100 % |

Per sensor: headroom >= `start` -> min %, headroom <= `full` -> max %, linear in between, headroom <=
`failsafe` -> iDRAC takes over. Defaults per group in `fanctl.example.toml`; every knob can be overridden,
sensors excluded, or a group replaced by a fixed curve.

```
 CPU packages (hwmon) ─┐
 NVMe (hwmon) ─────────┤  each sensor: headroom to its own limit (or a curve) -> wanted %
 disks (smartctl) ─────┤  highest wanted % wins, up at once, down slowly  ──> ipmitool raw 0x30 0x30 0x02 0xff <pct>
 BMC temps, airflow ───┘  missing/stale required group, at a limit, IPMI error, exit ──> iDRAC automatic
```

## Safety

| Situation | Result |
|---|---|
| a required group has no reading younger than `stale_s` | iDRAC automatic |
| any sensor of any group at or above its `critical` | iDRAC automatic |
| an IPMI write fails | iDRAC automatic |
| SIGTERM / SIGINT / panic | iDRAC automatic, then exit |
| crash, `kill -9`, OOM | systemd `ExecStopPost` sets iDRAC automatic |
| hung loop | systemd watchdog (`WatchdogSec`, 300 s: longer than a cycle whose ipmitool/smartctl calls all time out) kills it -> `ExecStopPost` |
| BMC reset (silently back to automatic) | manual mode + speed are re-sent every `reassert_s` |

It never goes below `min_percent`. What no software can see: PCIe cards without a sensor (most HBAs) and
devices passed through to a VM (their sensors live in the guest). The bmc/airflow groups and a sensible
`min_percent` cover them indirectly.

## Install

A static linux/amd64 binary is attached to every [release](https://github.com/istvandocsa/poweredge-fanctl/releases),
or build it (Go 1.24+):

```bash
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o poweredge-fanctl .
install -m 0755 poweredge-fanctl /usr/local/bin/
install -m 0644 fanctl.example.toml /etc/poweredge-fanctl.toml   # optional; defaults: discover all, dry-run
install -m 0644 poweredge-fanctl.service /etc/systemd/system/
systemctl enable --now poweredge-fanctl
journalctl -u poweredge-fanctl -f      # "fans 15 -> 22 % (nvme/nvme2/Composite 56 C) [dry-run]"
poweredge-fanctl -once                 # one look at the decision, never writes
```

When the dry-run decisions look right, set `dry_run = false` and restart. Needs `ipmitool` (local
`/dev/ipmi0`), `smartctl` for disk groups, root.

## Metrics

With `metrics_file` set (node_exporter / Grafana Alloy textfile collector): `fanctl_temperature_celsius
{group,sensor}`, `fanctl_group_demand_percent{group}`, `fanctl_target_percent`, `fanctl_applied_percent`,
`fanctl_fan_rpm{fan}`, `fanctl_automatic_mode`, `fanctl_dry_run`, `fanctl_last_cycle_timestamp_seconds`.

## IPMI commands used (Dell, iDRAC 6-8)

| | |
|---|---|
| manual fan control | `ipmitool raw 0x30 0x30 0x01 0x00` |
| automatic (iDRAC) | `ipmitool raw 0x30 0x30 0x01 0x01` |
| all fans to N % | `ipmitool raw 0x30 0x30 0x02 0xff 0xNN` |

iDRAC 9 (14th gen and later) firmware 3.30+ ignores these; use iDRAC's own "third-party PCIe card"
setting there.

## Tests

`go test ./...` covers the curve interpolation, the decision (highest demand wins, fail-safe on
missing/stale/critical) and the smoothing (up at once, down after a delay in steps).

License: MIT.
