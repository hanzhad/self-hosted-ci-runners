# Operations Runbook

This runbook covers multi-host setup, configuration, RAM-only PAT unlock, troubleshooting, and `delivery-gate` integration for `self-hosted-ci-runners`. Every host runs standalone without Kubernetes, inbound webhooks, or a central coordinator, and polls GitHub outbound with a unique `host_tag`.

## 1. Host Prerequisites by Runtime Profile

Select one runtime profile for each independent machine (`1` to `10+` hosts):

- `sysbox`: Default/recommended on WSL2 (`kernel >= 6.3` + `ext4`, `btrfs`, `zfs`, or `xfs` with `ftype=1`), native Linux/VPS (`Sysbox >= 0.7.2`), or Apple M1/M2 via Lima.
- `kata-dragonball`: WSL2 fallback (`kernel < 6.3` or unsupported Docker `data-root` filesystem) or explicit `--profile kata-dragonball` override with `/dev/kvm` and Kata Containers `4.4.0`.
- `kata-vz`: Apple M3/M4 macOS (`darwin`) via Lima `vz`.

### WSL2 + Sysbox (Recommended, kernel >= 6.3)

`scripts/install.sh` selects `sysbox` automatically on WSL2 when the kernel is `6.3` or newer and the Docker `data-root` filesystem is `ext4`, `btrfs`, `zfs`, or `xfs` with `ftype=1`. Compared with `kata-dragonball`, `sysbox` delivers roughly `28-40x` faster small I/O and `2.5x` faster `fork/exec`.

> [!WARNING]
> Do not run `docker rm -f` to satisfy the `sysbox-ce` `postinst` script. Stop Docker before running `dpkg --configure -a` so existing containers stay intact.

1. Verify systemd is enabled in `/etc/wsl.conf`:

```ini
[boot]
systemd=true
```

2. Run `wsl --shutdown` in PowerShell if you changed `/etc/wsl.conf`.
3. Install `sysbox-ce` safely with `scripts/install.sh --sysbox-deb <path>`, or run the sequence manually:

```sh
sudo cp -p /etc/docker/daemon.json /etc/docker/daemon.json.bak
sudo DEBIAN_FRONTEND=noninteractive dpkg --unpack ./sysbox-ce.deb
sudo systemctl stop docker.socket docker.service
sudo DEBIAN_FRONTEND=noninteractive dpkg --configure -a
sudo systemctl start docker.socket docker.service
```

4. Register the `ci-runner keepalive` scheduled task once from PowerShell if needed:

```powershell
.\windows\install-tasks.ps1
```

5. Install the firewall service below, then run `ci-runners setup --profile sysbox`.
6. Pass `--profile kata-dragonball` to `scripts/install.sh` if you want to stay on Kata micro-VMs.

### WSL2 + Kata 4.4.0 (Fallback / Override, `kata-dragonball`)

1. Add `nestedVirtualization=true` under `[wsl2]` in `%USERPROFILE%\.wslconfig`.
2. Add `[boot]` and `systemd=true` to `/etc/wsl.conf`.
3. Run `wsl --shutdown` in PowerShell to restart WSL2.
4. Verify `/dev/kvm` exists and permits read and write access for your user.
5. Register `io.containerd.kata-rs.v2` in `/etc/docker/daemon.json`:

```json
{
  "runtimes": {
    "kata": {
      "runtimeType": "io.containerd.kata-rs.v2"
    }
  }
}
```

6. Set `default_maxmemory = 0` and `default_maxvcpus = 0` under `[hypervisor.dragonball]` in `/etc/kata-containers/configuration-dragonball.toml`.
7. Run `sudo systemctl restart docker`.
8. Register the `ci-runner keepalive` scheduled task once from PowerShell:

```powershell
.\windows\install-tasks.ps1
```

### Native Linux and VPS Without KVM (`sysbox`)

1. Verify your Linux kernel is `6.3` or newer (`uname -r`).
2. Install Sysbox `0.7.2` or newer and configure `/etc/docker/daemon.json`:

```json
{
  "firewall-backend": "iptables",
  "runtimes": {
    "sysbox-runc": {
      "path": "/usr/bin/sysbox-runc"
    }
  }
}
```

3. Verify the Docker `data-root` uses `ext4`, `btrfs`, `zfs`, or `xfs` with `ftype=1`.
4. Run `sudo systemctl restart docker`.
5. Install the firewall service below, then run `ci-runners setup --profile sysbox`.

Outside WSL2, `ci-runners setup --profile sysbox` skips `/dev/kvm`, `wsl_systemd`, and `windows_keepalive_task` checks.

### Install the Pod Isolation Firewall Service (Linux and WSL2)

> [!WARNING]
> Verify Docker uses `iptables`, `ufw` and `firewalld` are inactive, and `xt_physdev` is loaded before enabling the firewall.

1. Inspect the firewall script and systemd unit without root:

```sh
ci-runners setup --print-firewall
```

2. Install `/usr/local/sbin/ci-runners-firewall.sh`, enable `ci-runners-firewall.service`, and create the `cidirect0` Docker network:

```sh
sudo ci-runners setup --install-firewall
```

3. Run `ci-runners setup` (or `ci-runners setup --profile sysbox`) to verify all checks pass.

### macOS Apple Silicon via Lima (`kata-vz` and `sysbox`)

> [!WARNING]
> Keep `mounts: []` empty in Lima and never mount macOS host directories into the runner VM.

1. Install Lima (`limactl`) on your Apple Silicon (`arm64`) Mac.
2. Start the VM for your chip:
   - **Apple M3/M4 (`kata-vz`):** `limactl start --name=ci-runners lima/ci-runners-kata-vz.yaml`
   - **Apple M1/M2 (`sysbox`):** `limactl start --name=ci-runners lima/ci-runners-sysbox.yaml`
3. Verify guest `127.0.0.1:47291` forwards to host `127.0.0.1:47291` and `/usr/local/bin/ci-runners` exists.
4. Export `CI_RUNNERS_LIMA_INSTANCE` if your VM name differs from `ci-runners`.
5. Run `ci-runners setup` to check `lima_cli`, `macos_chip_profile`, `lima_instance`, `lima_no_mounts`, and `lima_guest_runtime`.

## 2. Configuration, Guardrails, and Startup

1. Create `~/.config/ci-runners/config.yaml` (or inside the Lima guest on macOS) with a unique `host_tag`:

```yaml
host_tag: my-host
runtime_profile: kata-dragonball
egress_mode: allowlist
repo_egress_modes:
  acme/e2e-app: direct
repos:
  - acme/demo
  - acme/e2e-app
cache_max_gb: 20
memory_floor_mib: 2048
max_load_avg: 8
slots:
  little:
    count: 2
    cpus: 4
    memory_mib: 4096
  big:
    count: 2
    cpus: 4
    memory_mib: 8192
    steal_after_seconds: 30
  mega:
    count: 0
```

> [!WARNING]
> Run `sudo ci-runners setup --install-firewall` (which installs `ci-runners-firewall.service` and creates the `cidirect0` Docker network) before enabling `egress_mode: direct`.

`config.yaml` defaults `runtime_profile` to `kata-dragonball`, while `ci-runners setup` and `ci-runners doctor` auto-select `kata-vz` or `sysbox` on macOS. `cache_max_gb` defaults to `20` GiB and rejects values `< 1`. Spawning pauses when available RAM drops below `memory_floor_mib` or load exceeds `max_load_avg`. Idle `big` slots steal queued `little` jobs after `steal_after_seconds`, and `mega` jobs drain active pods first.

### Automatic Configuration Hot-Reload

`orchestrator` checks `config.yaml` by SHA-256 hash on every poll tick and reloads changes without a container restart. `docker-compose.yml` mounts the parent directory (`${CI_RUNNERS_CONFIG_DIR:-./config}:/etc/ci-runners:ro`) so atomic editor saves propagate immediately. Keeping the container running preserves RAM-only GitHub PATs in `/run/ci-runners/pat.d` (`tmpfs`).

- **Live-reloaded fields:** `host_tag`, `egress_mode`, `repo_egress_modes`, `cache_max_gb`, `repos`, `slots`, `label_aliases`, `memory_floor_mib`, `max_load_avg`, `poll_interval_seconds`, `idle_poll_interval_seconds`, `boot_grace_seconds`, `claim_delay_seconds`, `cold_quiet_ticks`, `mega_drain_warn_seconds`, and `max_busy_seconds`.
- **Startup-bound fields (require restart):** `runtime_profile`, `control_addr`, `control_socket`, and `paths`. `orchestrator` logs a warning and keeps the startup values when these fields change on disk.
- **Invalid-config retention:** If `config.yaml` fails read, YAML parse, or validation, `orchestrator` logs the error and retains the last valid config.
- **Active pod safety:** Reloads never stop or kill running runner pods; new scheduling, polling, status, and cache-pruning ticks use the reloaded values.

### Binary Release Installation

> [!WARNING]
> Verify each downloaded binary against `sha256sums.txt` before you run `scripts/install.sh`.

1. Download the `ci-runners` binary (`linux/amd64`, `linux/arm64`, `darwin/arm64`, or `windows/arm64`) from GitHub Releases.
2. Download `sha256sums.txt` from the same release.
3. Run `sha256sum -c --ignore-missing sha256sums.txt` to verify a single binary download.
4. Run `grep <binary> sha256sums.txt | sha256sum -c -` if `sha256sum` rejects `--ignore-missing`.
5. Run `chmod +x <binary>` to grant execute permission.
6. Run `scripts/install.sh --bin-path <path>` to install the host binary.
7. Add `--sysbox-deb <path>` on Linux or WSL2 (`sysbox` profile) to safely unpack, stop Docker, configure, and restore Docker units with rollback on failure.
8. Add `--profile kata-dragonball` on WSL2 to override automatic `sysbox` selection.
9. Add `--guest-bin-path <linux-arm64-path>` on macOS to install the Linux `arm64` guest binary.

### Prebuilt GHCR Container Startup

`docker-compose.yml` uses `ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator`, `egress`, and `runner` at tag `latest` by default.
Export `CI_RUNNERS_VERSION` as `1.0.0`, `v1.0.0`, or `1.0` to pin a release version.
Export `CI_RUNNER_IMAGE` to override the spawned runner image independently.

1. Export the host Docker socket GID and directories:

```sh
export DOCKER_GID="$(stat -c '%g' /var/run/docker.sock)"
export CI_RUNNERS_CONFIG_DIR="$HOME/.config/ci-runners"
export CI_RUNNERS_STATE_DIR="$HOME/.local/state/ci-runners"
```

2. Export `CI_RUNNERS_VERSION` if you pin a specific release tag:

```sh
export CI_RUNNERS_VERSION="1.0.0"
```

3. Pull and start the prebuilt Compose services:

```sh
docker compose pull
docker compose up -d
```

### Local Source Container Builds

> [!WARNING]
> Build `images/ci-runner/Dockerfile` separately because `runner` is not a service in `docker-compose.yml`.

1. Build the runner image locally:

```sh
docker build -f images/ci-runner/Dockerfile -t ci-runner:local .
```

2. Export `CI_RUNNER_IMAGE=ci-runner:local` and start `orchestrator`, `egress`, and `registry` from source:

```sh
export CI_RUNNER_IMAGE="ci-runner:local"
docker compose up -d --build
```

`docker-compose.yml` bind-mounts the host `tmpfs` `${CI_RUNNERS_RUN_DIR:-/run/ci-runners}` to `/run/ci-runners` (`create_host_path: false`), binds `127.0.0.1:47291`, and starts `orchestrator`, `egress`, and `registry`.

### Host `tmpfs` Runtime Directory and One-Time Migration

`orchestrator` expects `/run/ci-runners` on the host to be a dedicated `tmpfs` (`rw,nosuid,nodev,noexec,size=16m,mode=0755,uid=65532,gid=65532`). This keeps RAM-only credentials (`pat.d/` and `secrets.d/`), the `paused` marker, and `api.sock` across `ci-runners` container recreations until host reboot. `egress` and `registry` never mount `/run/ci-runners`.

> [!WARNING]
> On existing hosts migrating from the legacy anonymous container `tmpfs`, follow this one-time cutover:

1. Provision and mount the host `tmpfs` (Linux VPS or WSL2):

```sh
sudo ci-runners setup --install-runtime-dir
```

2. Recreate the `ci-runners` container with the updated `docker-compose.yml`:

```sh
docker compose up -d --force-recreate orchestrator
```

3. Run one final `ci-runners unlock` (or `scripts/unlock.sh`) to restore RAM-only tokens in `/run/ci-runners/pat.d` (and `secrets.d/` if using GitHub Apps via `pin-vault`). Future container recreations preserve them until host reboot. Set `CI_RUNNERS_SOCKET` to override the socket path or `CI_REGISTRY_CACHE_CAP_GB` to cap registry disk usage. Set `CI_ORCHESTRATOR_IMAGE` to override the helper image used for isolated `ci-runner-cache` pruning.

### Zero-Unlock Upgrades (`ci-runners upgrade`)

With `/run/ci-runners` mounted as a host `tmpfs` bind mount, upgrades keep RAM-only credentials (`pat.d/` and `secrets.d/`) intact across container recreations:

```sh
# Preview planned changes without pulling or modifying containers
ci-runners upgrade --dry-run

# Upgrade runner, egress, and orchestrator to a specific release tag (or @sha256:...)
ci-runners upgrade --version v1.2.3

# Upgrade a subset of components with custom timeouts and JSON output
ci-runners upgrade --only runner,egress --timeout 15m --health-timeout 45s --json

# Run the upgrade inside an isolated detached helper container (mounts only docker.sock and state dir, never /run/ci-runners)
ci-runners upgrade --detach --version v1.2.3
```

Key flags:
- `--version <tag>`: Target image tag or `@sha256:...` digest (omitting re-pulls the current tag).
- `--only <csv>`: Subset of `runner,egress,orchestrator` (always applied in order: `runner`, `egress`, `orchestrator`).
- `--timeout <duration>` / `--health-timeout <duration>`: Drain wait (default `30m`) and post-start readiness timeout (default `60s`).
- `--dry-run`: Read-only plan without pulling images or modifying containers.
- `--no-rollback`: Keep a failed container for inspection instead of rolling back.
- `--allow-pat-wipe`: Explicitly allow recreating a legacy anonymous container `tmpfs`.
- `--detach`: Launch a detached `--rm` helper container from the current orchestrator image ID.
- `--json`: Emit machine-readable JSON (`exit_code`, `updated_components`, `skipped_components`, `warnings`, `rolled_back`).
- `--orchestrator-container`, `--egress-container`, `--socket`, `--addr`, `--token-file`: Override container names and Control API transport.

Exit codes: `0` success/up-to-date/dry-run, `1` preflight/pull/drain/clean-rollback failure, `2` CLI usage error, `3` partial failure (rollback also failed). On Windows and macOS (without local Docker), `ci-runners upgrade` forwards automatically to `wsl.exe` or `limactl shell`.

### Host Cache (`ci-runner-cache`) and Safe Reset

Each runner pod mounts the shared `ci-runner-cache` Docker volume at `/mnt/cache` without manual volume creation. `ci-pod-init` links `/home/runner/.cache` to `/mnt/cache/xdg` and `/opt/hostedtoolcache` to `/mnt/cache/toolcache`, keeping `AGENT_TOOLSDIRECTORY` and `XDG_CACHE_HOME` active without per-language cache overrides.

1. Set `cache_max_gb` in `config.yaml` (default `20`, minimum `1`) to control the host cache ceiling.
2. Inspect `cache_bytes` and `cache_max_bytes` in `ci-runners status` or `ci-runners status --json`.
3. Run `ci-runners pause` and wait for active pods to finish before resetting the cache.
4. Run `docker volume rm ci-runner-cache` to delete all cached data safely.
5. Run `ci-runners resume` so the next runner pod recreates `/mnt/cache/xdg` and `/mnt/cache/toolcache` automatically.

## 3. Token Permissions and RAM-Only Unlock

> [!TIP]
> **Recommended:** Use GitHub Apps instead of long-lived PATs. See the [GitHub Apps Guide](github-apps.md) for recommended topologies (solo, untrusted VPS, team/org), double opt-in, `PEM` key lifecycle, `pin-vault` setup, and post-migration PAT cleanup.

If you still use PAT fallback during migration, create one fine-grained GitHub PAT per owner or organization with these permissions:

- **Administration:** Read & Write (registers single-use JIT runners).
- **Actions:** Read & Write (polls queued workflow jobs).
- **Metadata:** Read-only (required by GitHub API).
- **Contents:** Read (optional; enables bare `.git` mirror seeding).

### Direct `stdin` Unlock

> [!WARNING]
> Store GitHub PATs only in `tmpfs` RAM (`/run/ci-runners/pat.d`) and never write tokens to disk.

1. Pipe the PAT into `ci-runners unlock` or run `scripts/unlock.sh`:

```sh
printf '%s\n' "$GITHUB_RUNNER_PAT" | ci-runners unlock --owner <owner> --stdin
```

On macOS (`darwin`), `ci-runners unlock --stdin` forwards stdin via `limactl shell <instance> -- ci-runners unlock --stdin`.

### Wrapped Unlock with `pin-vault` and `PIN_VAULT_WRAP`

> [!WARNING]
> Never combine `--unwrap` or `--wrap-cmd` with `--wait-worker`, and keep wrapped payloads off disk.

- **Plaintext pipe:** Configure [`pin-vault`](https://github.com/hanzhad/pin-vault) to pipe the unwrapped PAT into `ci-runners unlock --owner <owner> --stdin`.
- **Wrapped blob (`--unwrap`):** Export `PIN_VAULT_WRAP=/path/to/pin-vault` or pass `--wrap-cmd <path>`. Pipe up to `64` KiB into `ci-runners unlock --owner <owner> --stdin --unwrap` to unwrap without a shell.

## 4. Verification and Troubleshooting

Run these commands to verify readiness, control reachability, and active pods:

- `ci-runners setup [--profile <profile>] [--config <path>]`: checks host prerequisites for the selected profile.
- `ci-runners doctor [--profile <profile>] [--config <path>]`: checks host readiness, validates `config.yaml`, and probes `/health`.
- `ci-runners status [--json]`: prints lock state, pause state, `little`/`big`/`mega` usage, pods, queue, `cache_bytes`, `cache_max_bytes`, and rate limits (`status.schema.json`).
- `ci-runners pause` / `ci-runners resume`: pauses or resumes new pod launches without killing active jobs.
- `docker compose logs -f orchestrator`: streams polling, scheduling, and pod lifecycle logs.

### Troubleshooting & AI Agent Guide

Every runner job exports `CI_RUNNERS_EGRESS_MODE` (`allowlist` or `direct`) and prints a startup diagnostic banner to stderr:

| Symptom | Cause | Resolution |
| --- | --- | --- |
| `ssh-keyscan` or SSH port `22` fails with `NXDOMAIN` | Pod runs in `allowlist` mode: `dnsmasq` returns `NXDOMAIN` and `ci-egress` allows only `80` and `443`. | Use HTTPS (`git` over `443`), or switch the repo to `direct` under `repo_egress_modes`. |
| Playwright or Chromium tests time out on mocked domains | Chromium inherits `HTTP_PROXY`/`HTTPS_PROXY` in `allowlist` mode and routes mocked hosts to `ci-egress`. | Add mocked hosts to `NO_PROXY`, unset proxy vars in launch options, or switch repo to `direct`. |
| HTTP `403 Forbidden` with `X-CI-Egress-Block: allowlist` | `ci-egress` rejected a disallowed port or private IP range in `allowlist` mode. | Allow the host/port if supported, or switch the repository to `egress_mode: direct`. |
| Daemon refuses `direct` pod with `cidirect0` error | Fail-closed check found missing `cidirect0` network or missing `CI-RUNNERS-INPUT`/`DOCKER-USER` firewall rules. | Run `sudo ci-runners setup --install-firewall` and verify with `ci-runners doctor`. |
| `sysbox-ce` `postinst` exits `1` complaining about existing containers | Docker was still running during `dpkg --configure`, so `sysbox-ce` refused to mutate `daemon.json`. | Unpack first, stop `docker.socket` and `docker.service`, run `dpkg --configure -a`, then restart Docker (or use `scripts/install.sh --sysbox-deb <path>`). Never run `docker rm -f`. |
| `ci-runners doctor` skips host runtime checks inside container | Container-mode `ci-runners doctor` validates `config.yaml` and `/health` without inspecting host systemd or `/etc/docker/daemon.json`. | Run `ci-runners doctor` directly on the host to verify `sysbox-runc`, `/dev/kvm`, and firewall rules. |

### Inner `docker compose` Services and `NO_PROXY`

- Non-HTTP TCP services (such as Postgres or Redis) bypass `HTTP_PROXY` automatically.
- Add bare service names (such as `api`) to `NO_PROXY` or unset proxy variables in `allowlist` mode.

## 5. Integrating with `delivery-gate`

- **Runner routing:** Target self-hosted jobs at `little`, `big`, and `mega` labels (no legacy aliases).
- **Live queue inspection:** Run `delivery-gate <PR> --watch` on the host. Inspect queue pressure with `ci-runners status --json` or `ci-runners mcp` (`ci_status`, `ci_doctor`, `ci_job_logs`).
- **Security boundary:** `delivery-gate` coordinates pull request gates on the host while `orchestrator` isolates untrusted jobs inside single-use pods.
