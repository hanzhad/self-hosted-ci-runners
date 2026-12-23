#!/usr/bin/env bash
# One-shot cross-platform installer for ci-runners (macOS Lima, native Linux, WSL2).
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
REPO_ROOT=$(cd "$SCRIPT_DIR/.." && pwd)

DRY_RUN=0
PROFILE=""
PROFILE_EXPLICIT=0
LIMA_NAME="ci-runners"
BIN_PATH=""
GUEST_BIN_PATH=""
GUEST_TMP_DIR=""
REMOTE_GUEST_TMP=""
SKIP_VM=0
SKIP_COMPOSE=0

cleanup() {
  if [ -n "${REMOTE_GUEST_TMP:-}" ]; then
    limactl shell "$LIMA_NAME" -- rm -f "$REMOTE_GUEST_TMP" >/dev/null 2>&1 || true
  fi
  if [ -n "${GUEST_TMP_DIR:-}" ] && [ -d "$GUEST_TMP_DIR" ]; then
    rm -rf "$GUEST_TMP_DIR"
  fi
}
trap cleanup EXIT

log() {
  printf '[install] %s\n' "$*"
}

die() {
  printf '[install] error: %s\n' "$*" >&2
  exit 1
}

usage() {
  cat <<'EOF'
Usage: scripts/install.sh [options]

Install ci-runners on macOS (Lima), native Linux (sysbox), or WSL2 (kata-dragonball).

Options:
  --dry-run                  Print planned actions and exit with zero side effects.
  --profile <profile>        Override runtime profile: kata-dragonball, kata-vz, or sysbox.
  --lima-name <name>         Set the macOS Lima VM name (default: ci-runners).
  --bin-path <path>          Install a prebuilt ci-runners binary instead of building.
  --guest-bin-path <path>    Stage a prebuilt Linux arm64 ci-runners binary into the macOS Lima VM.
  --skip-vm                  Skip Homebrew Lima installation and VM startup on macOS.
  --skip-compose             Skip docker compose startup on Linux and WSL2.
  -h, --help                 Show this help text and exit.
EOF
}

parse_args() {
  while [ "$#" -gt 0 ]; do
    case "$1" in
      -h|--help)
        usage
        exit 0
        ;;
      --dry-run)
        DRY_RUN=1
        shift
        ;;
      --skip-vm)
        SKIP_VM=1
        shift
        ;;
      --skip-compose)
        SKIP_COMPOSE=1
        shift
        ;;
      --profile)
        [ "$#" -ge 2 ] || die "--profile requires a value"
        [ -n "$2" ] && [[ "$2" != -* ]] || die "--profile requires a value"
        PROFILE="$2"
        PROFILE_EXPLICIT=1
        shift 2
        ;;
      --profile=*)
        PROFILE="${1#--profile=}"
        [ -n "$PROFILE" ] || die "--profile requires a value"
        PROFILE_EXPLICIT=1
        shift
        ;;
      --lima-name)
        [ "$#" -ge 2 ] || die "--lima-name requires a value"
        [ -n "$2" ] && [[ "$2" != -* ]] || die "--lima-name requires a value"
        LIMA_NAME="$2"
        shift 2
        ;;
      --lima-name=*)
        LIMA_NAME="${1#--lima-name=}"
        [ -n "$LIMA_NAME" ] || die "--lima-name requires a value"
        shift
        ;;
      --bin-path)
        [ "$#" -ge 2 ] || die "--bin-path requires a value"
        [ -n "$2" ] || die "--bin-path requires a value"
        BIN_PATH="$2"
        shift 2
        ;;
      --bin-path=*)
        BIN_PATH="${1#--bin-path=}"
        [ -n "$BIN_PATH" ] || die "--bin-path requires a value"
        shift
        ;;
      --guest-bin-path)
        [ "$#" -ge 2 ] || die "--guest-bin-path requires a value"
        [ -n "$2" ] || die "--guest-bin-path requires a value"
        GUEST_BIN_PATH="$2"
        shift 2
        ;;
      --guest-bin-path=*)
        GUEST_BIN_PATH="${1#--guest-bin-path=}"
        [ -n "$GUEST_BIN_PATH" ] || die "--guest-bin-path requires a value"
        shift
        ;;
      *)
        die "unknown argument: $1"
        ;;
    esac
  done
}

validate_args() {
  if [ -n "$PROFILE" ]; then
    case "$PROFILE" in
      kata-dragonball|kata-vz|sysbox) ;;
      *) die "invalid --profile '$PROFILE' (expected kata-dragonball, kata-vz, or sysbox)" ;;
    esac
  fi

  if [ -n "$BIN_PATH" ]; then
    [ -f "$BIN_PATH" ] && [ -r "$BIN_PATH" ] || die "--bin-path does not exist or is unreadable: $BIN_PATH"
  fi

  if [ -n "$GUEST_BIN_PATH" ]; then
    [ -f "$GUEST_BIN_PATH" ] && [ -r "$GUEST_BIN_PATH" ] || die "--guest-bin-path does not exist or is unreadable: $GUEST_BIN_PATH"
  fi

  case "$LIMA_NAME" in
    ""|*[!A-Za-z0-9._-]*)
      die "invalid --lima-name '$LIMA_NAME' (use letters, digits, dots, underscores, or hyphens)"
      ;;
  esac
}

is_wsl2() {
  local proc_ver="${CI_RUNNERS_PROC_VERSION:-/proc/version}"
  if printf '%s\n' "$KERNEL_REL" | grep -qiE 'microsoft|wsl'; then
    return 0
  fi
  if [ -r "$proc_ver" ] && grep -qiE 'microsoft|wsl' "$proc_ver"; then
    return 0
  fi
  return 1
}

detect_darwin_profile() {
  case "$ARCH_NAME" in
    arm64|aarch64) ;;
    *) die "macOS requires Apple Silicon (arm64); detected $ARCH_NAME" ;;
  esac

  local hv_support brand gen
  hv_support=$(sysctl -n kern.hv_support 2>/dev/null || true)
  if [ -n "$hv_support" ] && [ "$hv_support" != "1" ]; then
    die "Apple Hypervisor.framework is unavailable (kern.hv_support=$hv_support)"
  fi

  brand=$(sysctl -n machdep.cpu.brand_string 2>/dev/null || true)
  if [[ "$brand" =~ Apple[[:space:]]+M([0-9]+) ]]; then
    gen="${BASH_REMATCH[1]}"
    if [ "$gen" -ge 3 ]; then
      printf 'kata-vz\n'
      return 0
    fi
  fi
  printf 'sysbox\n'
}

detect_platform() {
  OS_NAME=$(uname -s)
  KERNEL_REL=$(uname -r)
  ARCH_NAME=$(uname -m)

  case "$OS_NAME" in
    Darwin)
      PLATFORM="darwin"
      local detected
      detected=$(detect_darwin_profile)
      if [ -z "$PROFILE" ]; then
        PROFILE="$detected"
      fi
      if [ "$PROFILE" = "kata-dragonball" ]; then
        die "profile kata-dragonball is not supported on macOS; use kata-vz or sysbox"
      fi
      ;;
    Linux)
      if is_wsl2; then
        PLATFORM="wsl2"
        if [ -z "$PROFILE" ]; then
          PROFILE="kata-dragonball"
        fi
      else
        PLATFORM="linux"
        if [ -z "$PROFILE" ]; then
          PROFILE="sysbox"
        fi
      fi
      ;;
    *)
      die "unsupported operating system: $OS_NAME"
      ;;
  esac
}

lima_template_for_profile() {
  case "$PROFILE" in
    kata-vz) printf '%s/lima/ci-runners-kata-vz.yaml\n' "$REPO_ROOT" ;;
    sysbox)  printf '%s/lima/ci-runners-sysbox.yaml\n' "$REPO_ROOT" ;;
    *)       die "no Lima template for profile '$PROFILE'" ;;
  esac
}

print_dry_run_plan() {
  log "dry-run mode: no changes will be made"
  log "platform=$PLATFORM os=$OS_NAME arch=$ARCH_NAME profile=$PROFILE"
  if [ -n "$BIN_PATH" ]; then
    log "would install prebuilt binary from $BIN_PATH to $DATA_BIN_PATH"
  elif command -v go >/dev/null 2>&1; then
    log "would build ci-runners with local go to $DATA_BIN_PATH"
  elif command -v docker >/dev/null 2>&1; then
    log "would build ci-runners with docker golang:1.25 to $DATA_BIN_PATH"
  else
    log "would fail: neither --bin-path, go, nor docker is available"
  fi
  log "would symlink $SYMLINK_PATH -> $DATA_BIN_PATH"

  if [ "$PLATFORM" = "darwin" ]; then
    if [ "$SKIP_VM" -eq 1 ]; then
      log "would skip Lima VM setup (--skip-vm)"
    else
      local tpl
      tpl=$(lima_template_for_profile)
      if ! command -v limactl >/dev/null 2>&1; then
        log "would run: brew install lima"
      fi
      log "would run: limactl start --tty=false --name=$LIMA_NAME $tpl"
      if [ -n "$GUEST_BIN_PATH" ]; then
        log "would stage Linux arm64 binary from $GUEST_BIN_PATH into Lima VM '$LIMA_NAME' at /usr/local/bin/ci-runners"
      elif command -v go >/dev/null 2>&1; then
        log "would cross-build Linux arm64 ci-runners with local go and stage into Lima VM '$LIMA_NAME' at /usr/local/bin/ci-runners"
      elif command -v docker >/dev/null 2>&1; then
        log "would cross-build Linux arm64 ci-runners with docker golang:1.25 and stage into Lima VM '$LIMA_NAME' at /usr/local/bin/ci-runners"
      else
        log "would skip Linux arm64 guest binary staging (neither --guest-bin-path, go, nor docker is available)"
      fi
    fi
  fi

  if [ -f "$CONFIG_FILE" ]; then
    log "would preserve existing config at $CONFIG_FILE"
  else
    log "would write starter config at $CONFIG_FILE (runtime_profile: $PROFILE)"
  fi

  log "would run: $SYMLINK_PATH setup --profile $PROFILE --config $CONFIG_FILE"

  if [ "$PLATFORM" != "darwin" ]; then
    if [ "$SKIP_COMPOSE" -eq 1 ]; then
      log "would skip docker compose startup (--skip-compose)"
    else
      log "would run: docker compose -f $REPO_ROOT/docker-compose.yml up -d --build"
    fi
  fi
}

install_binary() {
  mkdir -p "$DATA_BIN_DIR" "$SYMLINK_DIR"

  if [ -n "$BIN_PATH" ]; then
    log "installing prebuilt binary from $BIN_PATH"
    cp "$BIN_PATH" "$DATA_BIN_PATH"
    chmod 0755 "$DATA_BIN_PATH"
  elif command -v go >/dev/null 2>&1; then
    log "building ci-runners with local Go toolchain"
    (
      cd "$REPO_ROOT"
      CGO_ENABLED=0 go build -o "$DATA_BIN_PATH" ./cmd/ci-runners
    )
    chmod 0755 "$DATA_BIN_PATH"
  elif command -v docker >/dev/null 2>&1; then
    local goos goarch
    goos=$(printf '%s' "$OS_NAME" | tr '[:upper:]' '[:lower:]')
    case "$ARCH_NAME" in
      x86_64|amd64)  goarch="amd64" ;;
      arm64|aarch64) goarch="arm64" ;;
      *)             die "unsupported architecture for docker build: $ARCH_NAME" ;;
    esac
    log "building ci-runners with docker golang:1.25 ($goos/$goarch)"
    docker run --rm \
      --user "$(id -u):$(id -g)" \
      -v "$REPO_ROOT:/src:ro" \
      -v "$DATA_BIN_DIR:/out" \
      -w /src \
      -e CGO_ENABLED=0 \
      -e "GOOS=$goos" \
      -e "GOARCH=$goarch" \
      -e HOME=/tmp \
      -e GOCACHE=/tmp/go-build \
      -e GOMODCACHE=/tmp/go-mod \
      golang:1.25 \
      go build -o /out/ci-runners ./cmd/ci-runners
    chmod 0755 "$DATA_BIN_PATH"
  else
    die "cannot install binary: provide --bin-path, or install go or docker"
  fi

  ln -sfn "$DATA_BIN_PATH" "$SYMLINK_PATH"
  log "installed binary at $DATA_BIN_PATH and linked $SYMLINK_PATH"
}

setup_darwin_vm() {
  local tpl
  tpl=$(lima_template_for_profile)
  [ -f "$tpl" ] || die "Lima template not found: $tpl"
  grep -Eq '^mounts: \[\]$' "$tpl" || die "Lima template must enforce mounts: []: $tpl"

  if ! command -v limactl >/dev/null 2>&1; then
    command -v brew >/dev/null 2>&1 || die "limactl and brew are missing; install Homebrew or Lima first"
    log "installing Lima with Homebrew"
    brew install lima
  fi

  if limactl list --quiet 2>/dev/null | grep -Fxq -- "$LIMA_NAME"; then
    log "starting existing Lima instance '$LIMA_NAME'"
    limactl start --tty=false "$LIMA_NAME"
  else
    log "creating Lima instance '$LIMA_NAME' from $tpl"
    limactl start --tty=false --name="$LIMA_NAME" "$tpl"
  fi
}

stage_darwin_guest_binary() {
  local src_bin=""

  if [ -n "$GUEST_BIN_PATH" ]; then
    src_bin="$GUEST_BIN_PATH"
    log "staging prebuilt Linux arm64 binary from $src_bin into Lima VM '$LIMA_NAME'"
  elif command -v go >/dev/null 2>&1; then
    GUEST_TMP_DIR=$(mktemp -d)
    src_bin="$GUEST_TMP_DIR/ci-runners"
    log "cross-building Linux arm64 ci-runners with local Go toolchain for Lima VM '$LIMA_NAME'"
    (
      cd "$REPO_ROOT"
      GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o "$src_bin" ./cmd/ci-runners
    )
  elif command -v docker >/dev/null 2>&1; then
    GUEST_TMP_DIR=$(mktemp -d)
    src_bin="$GUEST_TMP_DIR/ci-runners"
    log "cross-building Linux arm64 ci-runners with docker golang:1.25 for Lima VM '$LIMA_NAME'"
    docker run --rm \
      --user "$(id -u):$(id -g)" \
      -v "$REPO_ROOT:/src:ro" \
      -v "$GUEST_TMP_DIR:/out" \
      -w /src \
      -e CGO_ENABLED=0 \
      -e GOOS=linux \
      -e GOARCH=arm64 \
      -e HOME=/tmp \
      -e GOCACHE=/tmp/go-build \
      -e GOMODCACHE=/tmp/go-mod \
      golang:1.25 \
      go build -o /out/ci-runners ./cmd/ci-runners
  else
    log "warning: skipping Linux arm64 guest binary staging (provide --guest-bin-path, or install go or docker)"
    return 0
  fi

  REMOTE_GUEST_TMP="/tmp/ci-runners.install.$$"
  limactl copy "$src_bin" "${LIMA_NAME}:${REMOTE_GUEST_TMP}"
  limactl shell "$LIMA_NAME" -- sudo install -m 0755 "$REMOTE_GUEST_TMP" /usr/local/bin/ci-runners
  limactl shell "$LIMA_NAME" -- rm -f "$REMOTE_GUEST_TMP" >/dev/null 2>&1 || true
  REMOTE_GUEST_TMP=""
  log "staged /usr/local/bin/ci-runners inside Lima VM '$LIMA_NAME'"
}

read_existing_config_profile() {
  [ -f "$CONFIG_FILE" ] || return 0
  local line val
  line=$(grep -E '^[[:space:]]*runtime_profile:[[:space:]]*' "$CONFIG_FILE" | head -n 1 || true)
  [ -n "$line" ] || return 0
  val=${line#*:}
  val=${val%%#*}
  val=$(printf '%s' "$val" | sed -E 's/^[[:space:]]+//; s/[[:space:]]+$//; s/^"(.*)"$/\1/; s/^'\''(.*)'\''$/\1/')
  printf '%s\n' "$val"
}

reconcile_config_profile() {
  local existing
  existing=$(read_existing_config_profile)
  [ -n "$existing" ] || return 0

  case "$existing" in
    kata-dragonball|kata-vz|sysbox) ;;
    *)
      die "existing config $CONFIG_FILE has invalid runtime_profile '$existing' (expected kata-dragonball, kata-vz, or sysbox)"
      ;;
  esac

  if [ "$PROFILE_EXPLICIT" -eq 1 ]; then
    if [ "$PROFILE" != "$existing" ]; then
      die "profile mismatch: --profile '$PROFILE' conflicts with runtime_profile '$existing' in $CONFIG_FILE (pass --profile $existing or update $CONFIG_FILE)"
    fi
  else
    if [ "$PLATFORM" = "darwin" ] && [ "$existing" = "kata-dragonball" ]; then
      die "existing config $CONFIG_FILE sets runtime_profile 'kata-dragonball', which is not supported on macOS; update $CONFIG_FILE to kata-vz or sysbox"
    fi
    PROFILE="$existing"
  fi
}

write_starter_config() {
  if [ -f "$CONFIG_FILE" ]; then
    log "preserving existing config at $CONFIG_FILE"
    return 0
  fi

  mkdir -p "$CONFIG_DIR"
  local host_tag
  host_tag=$(hostname -s 2>/dev/null || hostname 2>/dev/null || printf 'ci-runners')
  host_tag=$(printf '%s' "$host_tag" | tr -cd 'A-Za-z0-9._-')
  [ -n "$host_tag" ] || host_tag="ci-runners"

  cat > "$CONFIG_FILE" <<EOF
host_tag: $host_tag
runtime_profile: $PROFILE
repos: []
slots:
  little:
    count: 2
    cpus: 4
    memory_mib: 4096
  big:
    count: 2
    cpus: 4
    memory_mib: 8192
  mega:
    count: 0
EOF
  log "wrote starter config at $CONFIG_FILE"
}

run_setup_check() {
  log "running ci-runners setup --profile $PROFILE"
  local setup_out=""
  local setup_rc=0
  if [ "$PLATFORM" = "darwin" ]; then
    setup_out=$(CI_RUNNERS_LIMA_INSTANCE="$LIMA_NAME" "$SYMLINK_PATH" setup --profile "$PROFILE" --config "$CONFIG_FILE" 2>&1) || setup_rc=$?
  else
    setup_out=$("$SYMLINK_PATH" setup --profile "$PROFILE" --config "$CONFIG_FILE" 2>&1) || setup_rc=$?
  fi
  if [ -n "$setup_out" ]; then
    printf '%s\n' "$setup_out"
  fi
  if printf '%s\n' "$setup_out" | grep -Eq '^\[FAIL\][[:space:]]+runtime_tmpfs:'; then
    die "runtime_tmpfs check failed. Run: sudo ci-runners setup --install-runtime-dir"
  fi
  if [ "$setup_rc" -ne 0 ]; then
    exit "$setup_rc"
  fi
}

start_compose_stack() {
  command -v docker >/dev/null 2>&1 || die "docker is required for compose startup; pass --skip-compose to skip"
  docker compose version >/dev/null 2>&1 || die "docker compose plugin is unavailable. Install docker-compose-plugin or re-run with --skip-compose"
  mkdir -p "$STATE_DIR"

  local docker_gid="999"
  if [ -S /var/run/docker.sock ]; then
    docker_gid=$(stat -c '%g' /var/run/docker.sock 2>/dev/null || printf '999')
  fi

  log "starting docker compose stack"
  (
    cd "$REPO_ROOT"
    DOCKER_GID="$docker_gid" \
    CI_RUNNERS_CONFIG_DIR="$CONFIG_DIR" \
    CI_RUNNERS_STATE_DIR="$STATE_DIR" \
    docker compose -f "$REPO_ROOT/docker-compose.yml" up -d --build
  )
}

main() {
  parse_args "$@"
  validate_args
  detect_platform

  DATA_HOME="${XDG_DATA_HOME:-$HOME/.local/share}"
  CONFIG_HOME="${XDG_CONFIG_HOME:-$HOME/.config}"
  STATE_HOME="${XDG_STATE_HOME:-$HOME/.local/state}"

  DATA_BIN_DIR="$DATA_HOME/ci-runners/bin"
  DATA_BIN_PATH="$DATA_BIN_DIR/ci-runners"
  SYMLINK_DIR="$HOME/.local/bin"
  SYMLINK_PATH="$SYMLINK_DIR/ci-runners"
  CONFIG_DIR="$CONFIG_HOME/ci-runners"
  CONFIG_FILE="$CONFIG_DIR/config.yaml"
  STATE_DIR="$STATE_HOME/ci-runners"

  reconcile_config_profile

  if [ "$DRY_RUN" -eq 1 ]; then
    print_dry_run_plan
    exit 0
  fi

  install_binary

  if [ "$PLATFORM" = "darwin" ] && [ "$SKIP_VM" -eq 0 ]; then
    setup_darwin_vm
    stage_darwin_guest_binary
  fi

  write_starter_config
  run_setup_check

  if [ "$PLATFORM" != "darwin" ] && [ "$SKIP_COMPOSE" -eq 0 ]; then
    start_compose_stack
  fi

  log "installation complete (profile: $PROFILE)"
  log "next steps: unlock a PAT via 'ci-runners unlock --owner <owner> --stdin' and run 'ci-runners doctor'"
}

main "$@"
