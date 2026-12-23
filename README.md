# self-hosted-ci-runners

[![CI](https://github.com/hanzhad/self-hosted-ci-runners/actions/workflows/ci.yml/badge.svg)](https://github.com/hanzhad/self-hosted-ci-runners/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

Standalone, isolated, single-use GitHub Actions runners inside micro-VMs or Sysbox sandboxes with RAM-only credentials.

## Overview

`self-hosted-ci-runners` runs single-use GitHub Actions jobs across `1` to `10+` independent machines. Supported hosts include WSL2, macOS Apple Silicon via Lima, and native Linux or VPS servers. Each host operates without Kubernetes, cloud lock-in, inbound webhooks, or a central coordinator. Every host polls GitHub outbound over HTTPS using a unique `host_tag` and ephemeral single-use JIT tokens. Long-lived GitHub PATs stay only in `tmpfs` RAM (`/run/ci-runners/pat.d`).

- **`orchestrator` (`ci-runners`):** Polls queued jobs outbound and exposes the Control API (`127.0.0.1:47291` and `/run/ci-runners/api.sock`). It stores PATs only in `/run/ci-runners/pat.d` and spawns one pod per job.
- **`ci-runner`:** Boots under `tini` and `ci-pod-init` with lazy inner `dockerd`, shared `ci-runner-cache` symlinks (`/mnt/cache`), and one-way `.git` mirror seeding. Each pod executes one job with a single-use JIT token and exits.
- **`egress` (`ci-egress`):** Filters pod HTTP and HTTPS traffic on port `3128` across per-pod `/29` bridges (`cipod-<hex8>`) in `allowlist` mode. It enforces IPv4-only egress and blocks private, link-local, CGNAT, and loopback ranges.
- **`registry` (`registry:2`):** Serves an internal pull-through container cache on port `5000` through `ci-egress`.
- **`cidirect0` (`direct` mode):** Connects pods directly to public WAN endpoints using `1.1.1.1` and `8.8.8.8` while host iptables drop local and private traffic.

## Architecture

```mermaid
flowchart LR
  GH["GitHub Actions Queue"] <-- "Outbound HTTPS polling (host_tag)" --> Orchestrator["orchestrator: ci-runners (tmpfs PAT + Control API)"]
  Unlock["pin-vault / stdin unlock"] -->|"RAM-only PAT"| Orchestrator
  Orchestrator -->|"Spawn pod + JIT token"| Runner["ci-runner (little / big / mega)"]
  Runner -->|"HTTP/HTTPS :3128"| Egress["egress: ci-egress (IPv4 proxy)"]
  Egress -->|"Registry mirror :5000"| Registry["registry (registry:2)"]
  Egress -->|"Port 80/443 (public IPv4)"| Internet["GitHub & Package Registries"]
```

## Quick Start

> [!WARNING]
> Store GitHub PATs only in `tmpfs` RAM and never write tokens to config files or shell history.

1. Run `ci-runners setup` to check host prerequisites for your OS and runtime profile.
2. Create `~/.config/ci-runners/config.yaml` with `host_tag`, `runtime_profile`, `repos`, and `slots`.
3. Export `DOCKER_GID`, `CI_RUNNERS_CONFIG_DIR`, and `CI_RUNNERS_STATE_DIR`.
4. Run `docker compose pull` and `docker compose up -d` to start `orchestrator`, `egress`, and `registry`.
5. Pipe your fine-grained PAT into `ci-runners unlock --owner <owner> --stdin`.
6. Run `ci-runners status` and `ci-runners doctor` to verify daemon readiness.

Run `ci-runners doctor` on the host to inspect host runtime checks (`sysbox-runc`, `/dev/kvm`, firewall, and `daemon.json`). Inside the `orchestrator` container, `ci-runners doctor` runs container-mode checks only (config validation and `/health` reachability).

On macOS (`darwin`), `ci-runners unlock --stdin` forwards stdin into the Lima VM via `limactl shell`. On Linux or VPS hosts using [`pin-vault`](https://github.com/hanzhad/pin-vault), pass `--unwrap` with `PIN_VAULT_WRAP` set.

Existing workflows with `runs-on: self-hosted` route to `big` slots by default. You do not need to edit workflow files. Read [Optimizing CI Jobs](docs/optimizing-jobs.md) to configure slot classes, host tags, and multi-host priority.

## Release Installation

GitHub Releases publishes static `ci-runners` binaries for `linux/amd64`, `linux/arm64`, `darwin/arm64`, and `windows/arm64`.
GHCR hosts multi-arch images for `orchestrator`, `egress`, and `runner`.

### Prebuilt Binary Installation

> [!WARNING]
> Verify each downloaded binary against `sha256sums.txt` before you run `scripts/install.sh`.

1. Download the `ci-runners` binary for your OS and architecture from GitHub Releases.
2. Download `sha256sums.txt` from the same release.
3. Run `sha256sum -c --ignore-missing sha256sums.txt` to verify the binary checksum.
4. Run `grep <binary> sha256sums.txt | sha256sum -c -` if your `sha256sum` lacks `--ignore-missing`.
5. Run `chmod +x <binary>` to make the binary executable.
6. Run `scripts/install.sh --bin-path <path>` to install the CLI binary.
7. Pass `--sysbox-deb <path>` on Linux or WSL2 (`sysbox` profile) to unpack and configure a local `sysbox-ce` `.deb` safely without removing containers.
8. Pass `--profile kata-dragonball` to override the auto-selected WSL2 `sysbox` profile.
9. Pass `--guest-bin-path <linux-arm64-path>` on macOS to stage the Linux `arm64` guest binary.

### Prebuilt GHCR Container Images

`docker-compose.yml` defaults to `ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator`, `egress`, and `runner` at tag `latest`.
Set `CI_RUNNERS_VERSION` to `1.0.0`, `v1.0.0`, or `1.0` to pin a release version.
Set `CI_RUNNER_IMAGE` to override the runner image independently.

> [!WARNING]
> Build `images/ci-runner/Dockerfile` manually when you build from local source because `runner` is not a Compose service.

1. Run `docker compose pull` to fetch `orchestrator`, `egress`, and `registry`.
2. Run `docker compose up -d` to start the prebuilt Compose stack.
3. Run `docker compose up -d --build` to build `orchestrator` and `egress` from local source.
4. Build the runner image with `docker build -f images/ci-runner/Dockerfile -t ci-runner:local .`.
5. Export `CI_RUNNER_IMAGE=ci-runner:local` before you start `orchestrator`.

## Dual Egress Modes (`allowlist` and `direct`)

Configure pod egress globally with `egress_mode` and override per repository with `repo_egress_modes` in `~/.config/ci-runners/config.yaml`:

```yaml
egress_mode: allowlist
repo_egress_modes:
  acme/e2e-app: direct
```

- **`allowlist` (default):** Attaches each pod to an isolated `/29` bridge (`cipod-<hex8>`) and routes HTTP/HTTPS through `ci-egress:3128`. `ci-pod-init` runs a local `dnsmasq` NXDOMAIN sinkhole (`127.0.0.1`) and exports `CI_RUNNERS_EGRESS_MODE=allowlist`. `ci-egress` rejects blocked targets with HTTP `403 Forbidden` and header `X-CI-Egress-Block: allowlist`.
- **`direct`:** Attaches pods to `cidirect0`, omits proxy variables, writes public DNS (`1.1.1.1`, `8.8.8.8`), and exports `CI_RUNNERS_EGRESS_MODE=direct`. The daemon fails closed if `cidirect0` or `ci-runners-firewall.service` rules are missing.

See [Architecture](docs/architecture.md) and [Operations Runbook](docs/operations.md) for firewall layers and troubleshooting.

## Host Runtime Profiles

| Profile | OCI Runtime | Target Hosts | Notes |
| --- | --- | --- | --- |
| `sysbox` | `sysbox-runc` | Default/recommended on WSL2 (`kernel >= 6.3` + `ext4`/`btrfs`/`zfs`/`xfs ftype=1`) and Linux/VPS; Apple M1/M2 via Lima `vz` | `28-40x` faster small I/O and `2.5x` faster `fork/exec` vs `kata-dragonball`; Sysbox `>= 0.7.2` |
| `kata-dragonball` | `io.containerd.kata-rs.v2` | WSL2 fallback (`kernel < 6.3` or unsupported FS) and explicit `--profile kata-dragonball` override with `/dev/kvm` | Sparse ext4 ephemeral disk per micro-VM |
| `kata-vz` | `io.containerd.kata.v2` | Apple M3/M4 macOS (`darwin`) via Lima `vz` | Nested virtualization with `mounts: []` |

## Runner Slot Classes and Guardrails

Each slot class enforces fixed `--cpus` and `--memory` limits per pod without legacy aliases.

| Slot Class | Default Slots | Default Resources | Scheduling Behavior |
| --- | --- | --- | --- |
| `little` | `2` | `4` CPUs, `4096` MiB | Runs lint, typecheck, and unit suites |
| `big` | `2` | `4` CPUs, `8192` MiB | Runs heavy builds; steals `little` jobs after `steal_after_seconds` |
| `mega` | `0` | `numCPU - 2` CPUs, `16384` MiB | Drains active pods before claiming full machine capacity |

Automatic guardrails pause new pod launches when host capacity tightens:

- **`memory_floor_mib`:** Pauses spawning when host `MemAvailable` falls below this MiB floor (default `2048`).
- **`max_load_avg`:** Pauses spawning when host load average exceeds this ceiling (default `numCPU`).
- **`steal_after_seconds`:** Lets idle `big` slots claim queued `little` jobs after the wait threshold.
- **Drain mode (`mega`):** Halts new launches and drains active pods when a `mega` job queues.
- **`cache_max_gb`:** Caps the shared `ci-runner-cache` volume (`/mnt/cache`) at `20` GiB by default (minimum `1`). `orchestrator` prunes oldest entries asynchronously in an isolated `--rm --network none` helper container down to `80%` while protecting entries used within `3600` seconds. Run `docker volume rm ci-runner-cache` when idle to reset the cache safely.

## Zero-Unlock Upgrades

Once `/run/ci-runners` is provisioned as a host `tmpfs` (`sudo ci-runners setup --install-runtime-dir`), upgrade `runner`, `egress`, and `orchestrator` without re-unlocking credentials:

```sh
ci-runners upgrade --dry-run
ci-runners upgrade --version v1.2.3
ci-runners upgrade --only runner,egress --json
ci-runners upgrade --detach --version v1.2.3
```

See [Operations Runbook](docs/operations.md#zero-unlock-upgrades-ci-runners-upgrade) for all flags, exit codes (`0`/`1`/`2`/`3`), detached helper isolation, and cross-platform forwarding (`wsl.exe` / `limactl shell`).

## Control API, Status Schema, and MCP

- **`status.schema.json`:** `GET /status` and `ci-runners status --json` emit a `schema: 1` JSON payload. It reports lock state, slots, pods, queue depth, `cache_bytes`, `cache_max_bytes`, rate limits, memory floor, and load.
- **`ci-runners mcp`:** Runs a stdio JSON-RPC 2.0 MCP server exposing `ci_status`, `ci_doctor`, and `ci_job_logs`.
- **`delivery-gate`:** Routes PR workflows on `little`, `big`, and `mega` labels to isolated `ci-runners` pods.

## Documentation and Verification

- [Architecture](docs/architecture.md) — `tini` + `ci-pod-init`, runtime profiles, `ci-runner-cache`, firewalls, `ci-egress`, `registry`, `.git` mirror seeding, and Control API.
- [GitHub Apps Guide](docs/github-apps.md) — recommended App topologies (solo, untrusted VPS, team/org), double opt-in, `PEM` key lifecycle, `pin-vault` setup, and PAT migration cleanup.
- [Operations Runbook](docs/operations.md) — WSL2, Linux Sysbox, macOS Lima setup, `PIN_VAULT_WRAP` / `--unwrap`, `ci-runners setup --install-firewall`, and `delivery-gate`.
- [Optimizing CI Jobs](docs/optimizing-jobs.md) — slot classes (`little`, `big`, `mega`), `steal_after_seconds`, `mega` drain mode, `host_tag` targeting, `claim_delay_seconds`, `label_aliases`, and `vars.CI_RUNNER`.
- [Security Policy](SECURITY.md) & [Contributing](CONTRIBUTING.md)

Run these commands to test, build, and scan the repository:

```sh
go test -race ./...
go vet ./...
GOOS=darwin go vet ./...
GOOS=windows go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...
python3 -m unittest discover -s tests -v
bash tests/test-install-sh.sh
bash tests/test-unlock-sh.sh
python3 scripts/scan.py --tree .
python3 scripts/scan.py --history
```

## Local Agentic Engineering Stack

| Repository | Role |
| --- | --- |
| [`agent-dev-slots`](https://github.com/hanzhad/agent-dev-slots) | Isolated, leased dev containers for parallel coding agents |
| [`pin-vault`](https://github.com/hanzhad/pin-vault) | PIN-protected, machine-bound credential vault with `stdin` daemon unlock |
| [`self-hosted-ci-runners`](https://github.com/hanzhad/self-hosted-ci-runners) *(this repo)* | Standalone single-use GitHub Actions runners with RAM-only credentials |
| [`pr-auto-review`](https://github.com/hanzhad/pr-auto-review) | Sandboxed continuous PR auto-reviewer across repositories |
| [`delivery-gate`](https://github.com/hanzhad/delivery-gate) | Deterministic PR delivery gate, workspace router, and NDJSON watcher |
| [`ops-console`](https://github.com/hanzhad/ops-console) | Local operations console for slots, runner queue, and GitHub API quota |
