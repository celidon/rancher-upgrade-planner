# Rancher Upgrade Planner (`plan-upgrade`)

A fast, standalone CLI tool that generates actionable, sequential upgrade plans for **SUSE Rancher**, **local management Kubernetes clusters**, and **downstream Kubernetes clusters** directly against the live SUSE Support Matrix.

> Developed as part of **openSUSE Hack Week 26** — [Rancher Upgrade Planner Project](https://hackweek.opensuse.org/projects/rancher-upgrade-planner).

---

## Features

- **Latest-to-Latest Sequential Hop Resolution:** Automatically discovers the latest published patch for each intermediate Rancher minor version and builds a supported step-by-step upgrade path.
- **Interleaved Local & Downstream Kubernetes Upgrades:** Schedules required Kubernetes minor upgrades (`v1.x -> v1.y`) for both the local management cluster and downstream clusters before any Rancher hop that requires a newer Kubernetes baseline.
- **Maintenance Window & Weekend Scheduling:** Supports relative step offsets (`+0h`, `+48h`, ...) or concrete maintenance timestamps (`-s`), customizable soak/testing windows (`24h` to `1w`), and a `--weekends` constraint to align upgrades to Saturday/Sunday windows.
- **Backup, Storage & Hypervisor Readiness:**
  - Identifies the matching `rancher-backup-operator` chart minor line (e.g., `110.0.x`) per hop.
  - Surfaces compatible **Longhorn** versions and links to the **SUSE Rancher** and **SUSE Harvester** support matrices on Rancher upgrade steps.
- **Node OS Verification:** Checks your current host operating system (e.g., `SLES 15 SP5`, `RHEL 8.10`) against the target Rancher support matrix and flags required OS upgrades.
- **Zero External Runtime Dependencies:** Single self-contained Go binary (also includes a companion `plan-upgrade.sh` Bash script).

---

# NOTE

The bash script version of the tool is reliant on https://github.com/celidon/get-comp

---

## Installation

### Download Pre-Built Binary
Download the latest binary for Linux, macOS, or Windows from the [Releases](../../releases) page:

```bash
chmod +x plan-upgrade-linux-amd64
sudo mv plan-upgrade-linux-amd64 /usr/local/bin/plan-upgrade
```

### Build from Source
Requires Go 1.22+:

```bash
git clone https://github.com/<YOUR_USERNAME>/plan-upgrade.git
cd plan-upgrade
go build -ldflags="-s -w" -o plan-upgrade .
```

---

## Usage

```bash
plan-upgrade -c <current_rancher> -k <current_k8s> [options]
```

### Options

| Flag | Description | Default |
| :--- | :--- | :--- |
| `-c`, `--current-rancher` | **Required.** Current Rancher version (e.g., `2.11.5`) | — |
| `-k`, `--current-k8s` | **Required.** Current local/Rancher Kubernetes minor version (e.g., `v1.31`) | — |
| `-t`, `--target-rancher` | Target Rancher version | `latest` |
| `--target-k8s` | Target local/Rancher Kubernetes minor version | Min required by target Rancher |
| `-d`, `--downstream-k8s` | Current downstream cluster Kubernetes minor version | Same as `-k` |
| `--target-downstream-k8s` | Target downstream cluster Kubernetes minor version | Same as `--target-k8s` |
| `--os` | Current node OS & version (e.g., `"SLES 15 SP5"`) | — |
| `-w`, `--window` | Testing/soak window between steps (`24h` to `168h` / `1w`) | `48h` |
| `-s`, `--start` | Start date/time for maintenance windows (`"YYYY-MM-DD HH:MM"`) | Relative offsets (`+0h`, `+48h`, ...) |
| `--weekends` | Constrain all scheduled maintenance steps to weekends (Sat/Sun) | `false` |
| `--json` | Output the upgrade plan as structured JSON | `false` |

---

## Examples

**Basic upgrade plan to the latest Rancher release with OS validation:**
```bash
./plan-upgrade -c 2.11.5 -k v1.31 --os "SLES 15 SP5"
```

**Custom downstream Kubernetes version with weekend-only maintenance windows:**
```bash
./plan-upgrade \
  -c 2.11.5 \
  -k v1.32 \
  -d v1.30 \
  --target-downstream-k8s v1.35 \
  -s "2026-12-05 22:00" \
  --weekends
```

**Export structured JSON for automation or ticketing pipelines:**
```bash
./plan-upgrade -c 2.11.5 -k v1.31 --json
```
