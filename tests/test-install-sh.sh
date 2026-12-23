#!/usr/bin/env bash
# Test specification for scripts/install.sh (cross-platform ci-runners installer).
set -u

HERE=$(cd "$(dirname "$0")/.." && pwd)
INSTALLER="$HERE/scripts/install.sh"
ROOT=$(mktemp -d)
trap 'rm -rf "$ROOT"' EXIT

PASS=0
FAIL=0
OUT=""
RC=0

check() {
  local label=$1
  shift
  if "$@"; then
    printf 'ok    %s\n' "$label"
    PASS=$((PASS + 1))
  else
    printf 'FAIL  %s\n' "$label"
    if [ -n "${OUT:-}" ]; then
      printf '%s\n' "$OUT" | tail -5 | sed 's/^/        | /'
    fi
    FAIL=$((FAIL + 1))
  fi
}

rc_zero() { [ "$RC" -eq 0 ]; }
rc_nonzero() { [ "$RC" -ne 0 ]; }
out_has() { printf '%s\n' "$OUT" | grep -Eq -- "$1"; }
out_lacks_re() {
  local strip_root=${2:-$HERE}
  local sanitized=${OUT//"$strip_root"/<REPO>}
  ! printf '%s\n' "$sanitized" | grep -Eq -- "$1"
}
not_ok() { ! "$@"; }
called() { grep -Eq -- "$1" "$CALLS"; }
not_called() { ! grep -Eq -- "$1" "$CALLS"; }
called_before() {
  local first=$1 second=$2
  local l1 l2
  l1=$(grep -nE -- "$first" "$CALLS" | head -n 1 | cut -d: -f1)
  l2=$(grep -nE -- "$second" "$CALLS" | head -n 1 | cut -d: -f1)
  [ -n "$l1" ] && [ -n "$l2" ] && [ "$l1" -lt "$l2" ]
}
file_has() { [ -f "$1" ] && grep -Eq -- "$2" "$1"; }
file_lacks() { [ -f "$1" ] && ! grep -Eq -- "$2" "$1"; }

LEGACY_SLUG="ci-""gate"
LEGACY_PREFIX="CI_""GATE"
LEGACY_REPO="docker-${LEGACY_SLUG}"
LEGACY_RE="${LEGACY_SLUG}|${LEGACY_PREFIX}|${LEGACY_REPO}"
is_exec_file() { [ -f "$1" ] && [ ! -L "$1" ] && [ -x "$1" ]; }
is_symlink_to() { [ -L "$1" ] && [ "$(readlink "$1")" = "$2" ]; }

# Build a clean directory of core POSIX utilities so host go/docker/brew/limactl
# never leak into test PATHs.
SYSBIN="$ROOT/sysbin"
mkdir -p "$SYSBIN"
for tool in awk basename bash cat chmod cp cut date dirname env find grep head \
  hostname id install ln ls mkdir mktemp mv printf pwd readlink realpath rm \
  sed sh sort stat tail tr wc which; do
  if p=$(command -v "$tool" 2>/dev/null); then
    ln -sf "$p" "$SYSBIN/$tool"
  fi
done

fresh() {
  T=$(mktemp -d "$ROOT/case.XXXXXX")
  HOME_DIR="$T/home"
  MOCKBIN="$T/mockbin"
  CALLS="$T/calls.log"
  PREBUILT="$T/prebuilt-ci-runners"
  PROC_VER="$T/proc-version"
  CI_RUNNERS_DOCKER_DATA_ROOT=""
  CI_RUNNERS_DOCKER_DAEMON_JSON=""
  WSL_DISTRO_NAME=""
  mkdir -p "$HOME_DIR" "$MOCKBIN"
  : > "$CALLS"
  printf 'Linux version 6.8.0-generic (gcc)\n' > "$PROC_VER"
  cat > "$PREBUILT" <<'STUB'
#!/usr/bin/env bash
printf 'ci-runners_env CI_RUNNERS_LIMA_INSTANCE=%s\n' "${CI_RUNNERS_LIMA_INSTANCE:-}" >> "$CALLS"
printf 'ci-runners %s\n' "$*" >> "$CALLS"
STUB
  chmod +x "$PREBUILT"
  OUT=""
  RC=0
}

mock_hostname_fail() {
  cat > "$MOCKBIN/hostname" <<'EOF'
#!/usr/bin/env bash
exit 1
EOF
  chmod +x "$MOCKBIN/hostname"
}

mock_uname() {
  local sys=$1 rel=${2:-6.8.0-generic} mach=${3:-x86_64}
  cat > "$MOCKBIN/uname" <<EOF
#!/usr/bin/env bash
case "\${1:-}" in
  ""|-s) printf '%s\n' "$sys" ;;
  -r)    printf '%s\n' "$rel" ;;
  -m)    printf '%s\n' "$mach" ;;
  *)     printf '%s %s %s\n' "$sys" "$rel" "$mach" ;;
esac
EOF
  chmod +x "$MOCKBIN/uname"
}

mock_sysctl() {
  local brand=$1 hv=${2:-1}
  cat > "$MOCKBIN/sysctl" <<EOF
#!/usr/bin/env bash
case "\$*" in
  *machdep.cpu.brand_string*) printf '%s\n' "$brand" ;;
  *kern.hv_support*)          printf '%s\n' "$hv" ;;
  *)                          exit 1 ;;
esac
EOF
  chmod +x "$MOCKBIN/sysctl"
}

mock_limactl() {
  cat > "$MOCKBIN/limactl" <<'EOF'
#!/usr/bin/env bash
printf 'limactl %s\n' "$*" >> "$CALLS"
case "${1:-}" in
  --version) printf 'limactl version 1.0.0\n' ;;
  list)      exit 0 ;;
esac
exit 0
EOF
  chmod +x "$MOCKBIN/limactl"
}

mock_brew() {
  cat > "$MOCKBIN/brew" <<EOF
#!/usr/bin/env bash
printf 'brew %s\n' "\$*" >> "\$CALLS"
if [ "\${1:-}" = "install" ] && [ "\${2:-}" = "lima" ]; then
  cat > "$MOCKBIN/limactl" <<'LIMA'
#!/usr/bin/env bash
printf 'limactl %s\n' "\$*" >> "\$CALLS"
case "\${1:-}" in
  --version) printf 'limactl version 1.0.0\n' ;;
  list)      exit 0 ;;
esac
exit 0
LIMA
  chmod +x "$MOCKBIN/limactl"
fi
exit 0
EOF
  chmod +x "$MOCKBIN/brew"
}

mock_go() {
  cat > "$MOCKBIN/go" <<'EOF'
#!/usr/bin/env bash
printf 'go %s\n' "$*" >> "$CALLS"
if [ "${1:-}" = "build" ]; then
  out_arg=""
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "-o" ]; then
      out_arg="$arg"
      prev=""
      continue
    fi
    case "$arg" in
      -o) prev="-o" ;;
      -o=*) out_arg="${arg#-o=}" ;;
    esac
  done
  if [ -n "$out_arg" ]; then
    mkdir -p "$(dirname "$out_arg")"
    cat > "$out_arg" <<'STUB'
#!/usr/bin/env bash
printf 'ci-runners_env CI_RUNNERS_LIMA_INSTANCE=%s\n' "${CI_RUNNERS_LIMA_INSTANCE:-}" >> "$CALLS"
printf 'ci-runners %s\n' "$*" >> "$CALLS"
STUB
    chmod +x "$out_arg"
  fi
fi
exit 0
EOF
  chmod +x "$MOCKBIN/go"
}

mock_docker() {
  cat > "$MOCKBIN/docker" <<'EOF'
#!/usr/bin/env bash
if [ "${1:-}" = "compose" ]; then
  printf 'docker_env CI_RUNNERS_CONFIG_DIR=%s CI_RUNNERS_STATE_DIR=%s\n' "${CI_RUNNERS_CONFIG_DIR:-}" "${CI_RUNNERS_STATE_DIR:-}" >> "$CALLS"
fi
printf 'docker %s\n' "$*" >> "$CALLS"
if [ "${1:-}" = "run" ]; then
  declare -a mount_hosts=()
  declare -a mount_conts=()
  out_arg=""
  prev=""
  for arg in "$@"; do
    case "$prev" in
      -v|--volume)
        spec="${arg%%:ro}"
        spec="${spec%%:rw}"
        host_p="${spec%%:*}"
        cont_p="${spec#*:}"
        cont_p="${cont_p%%:*}"
        mount_hosts+=("$host_p")
        mount_conts+=("$cont_p")
        prev=""
        continue
        ;;
      -o)
        out_arg="$arg"
        prev=""
        continue
        ;;
    esac
    case "$arg" in
      -v|--volume|-o) prev="$arg" ;;
      -o=*) out_arg="${arg#-o=}" ;;
      -v=*)
        spec="${arg#-v=}"
        host_p="${spec%%:*}"
        cont_p="${spec#*:}"
        cont_p="${cont_p%%:*}"
        mount_hosts+=("$host_p")
        mount_conts+=("$cont_p")
        ;;
    esac
  done
  if [ -z "$out_arg" ]; then
    for arg in "$@"; do
      if printf '%s\n' "$arg" | grep -Eq -- '-o[= ]+[^ ]+'; then
        out_arg=$(printf '%s\n' "$arg" | sed -nE 's/.*-o[= ]+([^ '\''"]+).*/\1/p' | head -1)
        break
      fi
    done
  fi
  if [ -n "$out_arg" ]; then
    host_out="$out_arg"
    for i in "${!mount_conts[@]}"; do
      c="${mount_conts[$i]}"
      h="${mount_hosts[$i]}"
      if [ "$out_arg" = "$c" ]; then
        host_out="$h"
        break
      elif [[ "$out_arg" == "$c"/* ]]; then
        host_out="$h/${out_arg#"$c"/}"
        break
      fi
    done
    mkdir -p "$(dirname "$host_out")"
    cat > "$host_out" <<'STUB'
#!/usr/bin/env bash
printf 'ci-runners_env CI_RUNNERS_LIMA_INSTANCE=%s\n' "${CI_RUNNERS_LIMA_INSTANCE:-}" >> "$CALLS"
printf 'ci-runners %s\n' "$*" >> "$CALLS"
STUB
    chmod +x "$host_out"
  fi
fi
exit 0
EOF
  chmod +x "$MOCKBIN/docker"
}

run_installer() {
  OUT=$(
    env -i \
      HOME="$HOME_DIR" \
      PATH="$MOCKBIN:$SYSBIN" \
      CALLS="$CALLS" \
      CI_RUNNERS_PROC_VERSION="$PROC_VER" \
      ${CI_RUNNERS_DOCKER_DATA_ROOT:+"CI_RUNNERS_DOCKER_DATA_ROOT=$CI_RUNNERS_DOCKER_DATA_ROOT"} \
      ${CI_RUNNERS_DOCKER_DAEMON_JSON:+"CI_RUNNERS_DOCKER_DAEMON_JSON=$CI_RUNNERS_DOCKER_DAEMON_JSON"} \
      ${WSL_DISTRO_NAME:+"WSL_DISTRO_NAME=$WSL_DISTRO_NAME"} \
      bash "$INSTALLER" "$@" 2>&1
  )
  RC=$?
}

mock_stat_fs() {
  local fstype=$1
  cat > "$MOCKBIN/stat" <<EOF
#!/usr/bin/env bash
case " \$* " in
  *" -f "*%T*|*" -fc "*%T*|*" --file-system "*%T*)
    printf '%s\n' "$fstype"
    exit 0
    ;;
esac
exec "$SYSBIN/stat" "\$@"
EOF
  chmod +x "$MOCKBIN/stat"
}

mock_findmnt() {
  local fstype=$1
  cat > "$MOCKBIN/findmnt" <<EOF
#!/usr/bin/env bash
printf '%s\n' "$fstype"
EOF
  chmod +x "$MOCKBIN/findmnt"
}

mock_xfs_info() {
  local ftype=$1
  cat > "$MOCKBIN/xfs_info" <<EOF
#!/usr/bin/env bash
printf 'meta-data=/dev/sdb               isize=512    agcount=4, agsize=65536 blks\n'
printf 'naming   =version 2              bsize=4096   ascii-ci=0, ftype=%s\n' "$ftype"
EOF
  chmod +x "$MOCKBIN/xfs_info"
}

mock_sudo() {
  cat > "$MOCKBIN/sudo" <<'EOF'
#!/usr/bin/env bash
exec "$@"
EOF
  chmod +x "$MOCKBIN/sudo"
}

mock_systemctl() {
  local systemd_ok=${1:-1}
  local sock_active=${2:-1}
  local svc_active=${3:-1}
  cat > "$MOCKBIN/systemctl" <<EOF
#!/usr/bin/env bash
cmd="\${1:-}"
if [ "$systemd_ok" -ne 1 ]; then
  if [ "\$cmd" = "is-system-running" ]; then
    printf 'offline\n'
    exit 1
  fi
  printf "System has not been booted with systemd as init system (PID 1). Can't operate.\n" >&2
  exit 1
fi
case "\$cmd" in
  is-system-running)
    printf 'running\n'
    exit 0
    ;;
  is-active)
    unit="\${2:-}"
    case "\$unit" in
      docker.socket)
        if [ "$sock_active" -eq 1 ]; then printf 'active\n'; exit 0; fi
        printf 'inactive\n'; exit 3
        ;;
      docker.service|docker)
        if [ "$svc_active" -eq 1 ]; then printf 'active\n'; exit 0; fi
        printf 'inactive\n'; exit 3
        ;;
      *)
        printf 'inactive\n'; exit 3
        ;;
    esac
    ;;
  stop|start|restart|daemon-reload)
    printf 'systemctl %s\n' "\$*" >> "\$CALLS"
    exit 0
    ;;
  *)
    printf 'systemctl %s\n' "\$*" >> "\$CALLS"
    exit 0
    ;;
esac
EOF
  chmod +x "$MOCKBIN/systemctl"
}

mock_dpkg() {
  local pkg_name=${1:-sysbox-ce}
  local installed=${2:-0}
  local unpack_rc=${3:-0}
  local configure_rc=${4:-0}
  local mutate_daemon_json=${5:-}
  cat > "$MOCKBIN/dpkg" <<EOF
#!/usr/bin/env bash
printf 'dpkg %s\n' "\$*" >> "\$CALLS"
case "\${1:-}" in
  -s|--status)
    if [ "\${2:-}" = "$pkg_name" ] && [ "$installed" -eq 1 ]; then
      printf 'Package: %s\nStatus: install ok installed\n' "$pkg_name"
      exit 0
    fi
    exit 1
    ;;
  --unpack)
    exit "$unpack_rc"
    ;;
  --configure)
    if [ "$configure_rc" -ne 0 ] && [ -n "$mutate_daemon_json" ]; then
      printf '{"runtimes":{"sysbox-runc":{"path":"/usr/bin/sysbox-runc"}}}\n' > "$mutate_daemon_json"
    fi
    exit "$configure_rc"
    ;;
  --remove|-r|--purge|-P)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
EOF
  chmod +x "$MOCKBIN/dpkg"
}

mock_dpkg_deb() {
  local pkg_name=${1:-sysbox-ce}
  cat > "$MOCKBIN/dpkg-deb" <<EOF
#!/usr/bin/env bash
printf 'dpkg-deb %s\n' "\$*" >> "\$CALLS"
case "\${1:-}" in
  -f|--field)
    if [ "\${3:-}" = "Package" ]; then
      printf '%s\n' "$pkg_name"
      exit 0
    fi
    ;;
esac
printf '%s\n' "$pkg_name"
EOF
  chmod +x "$MOCKBIN/dpkg-deb"
}

run_installer_with_legacy_env() {
  local legacy_proc=$1
  shift
  OUT=$(
    env -i \
      HOME="$HOME_DIR" \
      PATH="$MOCKBIN:$SYSBIN" \
      CALLS="$CALLS" \
      CI_RUNNERS_PROC_VERSION="$PROC_VER" \
      "${LEGACY_PREFIX}_PROC_VERSION=$legacy_proc" \
      "${LEGACY_PREFIX}_BIN=$T/legacy-bin" \
      "${LEGACY_PREFIX}_STATE_DIR=$T/legacy-state" \
      "${LEGACY_PREFIX}_CONFIG_DIR=$T/legacy-config" \
      "${LEGACY_PREFIX}_LIMA_INSTANCE=legacy-vm" \
      bash "$INSTALLER" "$@" 2>&1
  )
  RC=$?
}

# ==============================================================================
# 1. File existence, executability, and syntax check
# ==============================================================================
check "installer file exists" test -f "$INSTALLER"
check "installer is executable" test -x "$INSTALLER"
check "installer passes bash -n" bash -n "$INSTALLER"
check "installer contains zero legacy references" file_lacks "$INSTALLER" "$LEGACY_RE"

# ==============================================================================
# 2. --help documents all required flags
# ==============================================================================
fresh
mock_uname Linux 6.8.0-generic x86_64
run_installer --help
check "--help exits 0" rc_zero
for flag in --dry-run --profile --lima-name --bin-path --skip-vm --skip-compose --help; do
  check "--help documents $flag" out_has "$flag"
done
check "--help mentions ci-runners" out_has 'ci-runners'
check "--help contains zero legacy references" out_lacks_re "$LEGACY_RE"

# ==============================================================================
# 3. Argument validation errors
# ==============================================================================
fresh
mock_uname Linux 6.8.0-generic x86_64

run_installer --unknown-flag
check "invalid flag exits non-zero" rc_nonzero

run_installer --profile bogus-runtime
check "unknown --profile exits non-zero" rc_nonzero

run_installer --profile
check "missing --profile value exits non-zero" rc_nonzero

run_installer --lima-name
check "missing --lima-name value exits non-zero" rc_nonzero

run_installer --bin-path
check "missing --bin-path value exits non-zero" rc_nonzero

run_installer --bin-path "$T/does-not-exist"
check "non-existent --bin-path exits non-zero" rc_nonzero

# ==============================================================================
# 4. --dry-run exits 0 with zero side effects
# ==============================================================================
fresh
mock_uname Darwin 24.0.0 arm64
mock_sysctl "Apple M3 Pro" 1
mock_brew
mock_go
mock_docker
run_installer --dry-run --bin-path "$PREBUILT"
check "--dry-run exits 0" rc_zero
check "--dry-run does not install binary" test ! -e "$HOME_DIR/.local/share/ci-runners/bin/ci-runners"
check "--dry-run does not create symlink" test ! -e "$HOME_DIR/.local/bin/ci-runners"
check "--dry-run does not write config" test ! -e "$HOME_DIR/.config/ci-runners/config.yaml"
check "--dry-run does not call brew" not_called '^brew '
check "--dry-run does not start Lima" not_called '^limactl start'
check "--dry-run does not run ci-runners setup" not_called '^ci-runners setup'
check "--dry-run does not run docker compose" not_called '^docker compose'
check "--dry-run plans ci-runners-kata-vz.yaml" out_has 'ci-runners-kata-vz\.yaml'
check "--dry-run plans /usr/local/bin/ci-runners" out_has '/usr/local/bin/ci-runners'
check "--dry-run contains zero legacy references" out_lacks_re "$LEGACY_RE"

# 4b. Checkout path containing legacy repo name is ignored while real legacy strings still fail.
fresh
mock_uname Darwin 24.0.0 arm64
mock_sysctl "Apple M3 Pro" 1
mock_brew
mock_go
mock_docker
LEGACY_CHECKOUT="$T/$LEGACY_REPO"
ln -s "$HERE" "$LEGACY_CHECKOUT"
OUT=$(
  env -i \
    HOME="$HOME_DIR" \
    PATH="$MOCKBIN:$SYSBIN" \
    CALLS="$CALLS" \
    CI_RUNNERS_PROC_VERSION="$PROC_VER" \
    bash "$LEGACY_CHECKOUT/scripts/install.sh" --dry-run --bin-path "$PREBUILT" 2>&1
)
RC=$?
check "--dry-run via legacy-named checkout exits 0" rc_zero
check "--dry-run ignores legacy checkout path in output" out_lacks_re "$LEGACY_RE" "$LEGACY_CHECKOUT"
OUT="would run ${LEGACY_SLUG} setup"
check "out_lacks_re still rejects real legacy string" not_ok out_lacks_re "$LEGACY_RE"

# ==============================================================================
# 5. macOS Apple Silicon detection, Lima install/start, --lima-name, --skip-vm
# ==============================================================================
# 5a. M3/M4 without limactl -> brew install lima, kata-vz, ci-runners-kata-vz.yaml
fresh
mock_uname Darwin 24.0.0 arm64
mock_sysctl "Apple M3 Pro" 1
mock_brew
run_installer --bin-path "$PREBUILT"
check "Darwin M3 install exits 0" rc_zero
check "Darwin M3 installs lima via brew when missing" called '^brew install lima'
check "Darwin M3 starts Lima with default name and kata-vz template" called '^limactl start .*--name[= ]ci-runners.*ci-runners-kata-vz\.yaml'
check "kata-vz template enforces mounts: []" file_has "$HERE/lima/ci-runners-kata-vz.yaml" '^mounts: \[\]$'
check "Darwin M3 writes kata-vz runtime_profile in config" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*kata-vz$'
check "Darwin M3 sets CI_RUNNERS_LIMA_INSTANCE=ci-runners" called '^ci-runners_env CI_RUNNERS_LIMA_INSTANCE=ci-runners$'
check "Darwin M3 runs ci-runners setup --profile kata-vz" called '^ci-runners setup .*--profile[= ]kata-vz'

# 5b. M4 with limactl present and custom --lima-name -> skips brew
fresh
mock_uname Darwin 24.1.0 arm64
mock_sysctl "Apple M4 Max" 1
mock_brew
mock_limactl
run_installer --bin-path "$PREBUILT" --lima-name custom-vm
check "Darwin M4 custom --lima-name exits 0" rc_zero
check "Darwin M4 skips brew when limactl present" not_called '^brew '
check "Darwin M4 uses custom --lima-name" called '^limactl start .*--name[= ]custom-vm.*ci-runners-kata-vz\.yaml'
check "Darwin M4 sets CI_RUNNERS_LIMA_INSTANCE=custom-vm" called '^ci-runners_env CI_RUNNERS_LIMA_INSTANCE=custom-vm$'

# 5c. M1/M2 -> selects sysbox and lima/ci-runners-sysbox.yaml
fresh
mock_uname Darwin 23.6.0 arm64
mock_sysctl "Apple M2 Max" 1
mock_limactl
run_installer --bin-path "$PREBUILT"
check "Darwin M2 install exits 0" rc_zero
check "Darwin M2 starts Lima with sysbox template" called '^limactl start .*--name[= ]ci-runners.*ci-runners-sysbox\.yaml'
check "sysbox template enforces mounts: []" file_has "$HERE/lima/ci-runners-sysbox.yaml" '^mounts: \[\]$'
check "Darwin M2 writes sysbox runtime_profile in config" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*sysbox$'
check "Darwin M2 runs ci-runners setup --profile sysbox" called '^ci-runners setup .*--profile[= ]sysbox'

# 5d. --skip-vm skips brew and Lima while still installing binary and running setup
fresh
mock_uname Darwin 24.0.0 arm64
mock_sysctl "Apple M3" 1
mock_brew
run_installer --bin-path "$PREBUILT" --skip-vm
check "Darwin --skip-vm exits 0" rc_zero
check "Darwin --skip-vm skips brew" not_called '^brew '
check "Darwin --skip-vm skips limactl" not_called '^limactl '
check "Darwin --skip-vm installs binary" is_exec_file "$HOME_DIR/.local/share/ci-runners/bin/ci-runners"
check "Darwin --skip-vm creates symlink" is_symlink_to "$HOME_DIR/.local/bin/ci-runners" "$HOME_DIR/.local/share/ci-runners/bin/ci-runners"
check "Darwin --skip-vm runs ci-runners setup --profile kata-vz" called '^ci-runners setup .*--profile[= ]kata-vz'

# ==============================================================================
# 6. Native Linux (sysbox) vs WSL2 (kata-dragonball) + --profile override
# ==============================================================================
# 6a. Native Linux defaults to sysbox
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "Native Linux exits 0" rc_zero
check "Native Linux selects sysbox in config" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*sysbox$'
check "Native Linux runs ci-runners setup --profile sysbox" called '^ci-runners setup .*--profile[= ]sysbox'

# 6b. WSL2 falls back to kata-dragonball when backing fs is 9p (hermetic)
fresh
mock_uname Linux 6.6.87.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.6.87.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 9p
mock_findmnt 9p
mock_xfs_info 0
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "WSL2 exits 0" rc_zero
check "WSL2 selects kata-dragonball in config" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*kata-dragonball$'
check "WSL2 runs ci-runners setup --profile kata-dragonball" called '^ci-runners setup .*--profile[= ]kata-dragonball'

# 6c. Explicit --profile override on Native Linux
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker
run_installer --bin-path "$PREBUILT" --profile kata-dragonball --skip-compose
check "Explicit --profile override exits 0" rc_zero
check "Explicit --profile writes overridden runtime_profile" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*kata-dragonball$'
check "Explicit --profile passes override to ci-runners setup" called '^ci-runners setup .*--profile[= ]kata-dragonball'

# 6d. Legacy env vars are ignored on Native Linux
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker
WSL_PROC_VER="$T/wsl-proc-version"
printf 'Linux version 6.6.87.2-microsoft-standard-WSL2 (gcc)\n' > "$WSL_PROC_VER"
run_installer_with_legacy_env "$WSL_PROC_VER" --bin-path "$PREBUILT"
check "legacy env vars run exits 0" rc_zero
check "legacy PROC_VERSION env var is ignored (remains sysbox)" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*sysbox$'
check "legacy BIN env var is ignored (installs ci-runners path)" is_exec_file "$HOME_DIR/.local/share/ci-runners/bin/ci-runners"
check "legacy CONFIG_DIR env var is not created" test ! -e "$T/legacy-config"
check "legacy STATE_DIR env var is not created" test ! -e "$T/legacy-state"
check "docker compose receives CI_RUNNERS_CONFIG_DIR and CI_RUNNERS_STATE_DIR" called "^docker_env CI_RUNNERS_CONFIG_DIR=$HOME_DIR/.config/ci-runners CI_RUNNERS_STATE_DIR=$HOME_DIR/.local/state/ci-runners$"

# ==============================================================================
# 7. Binary installation: --bin-path, local go build, docker golang:1.25 fallback
# ==============================================================================
# 7a. --bin-path installs binary and symlink without calling go or docker build
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_go
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "--bin-path exits 0" rc_zero
check "--bin-path installs executable binary" is_exec_file "$HOME_DIR/.local/share/ci-runners/bin/ci-runners"
check "--bin-path symlinks ~/.local/bin/ci-runners" is_symlink_to "$HOME_DIR/.local/bin/ci-runners" "$HOME_DIR/.local/share/ci-runners/bin/ci-runners"
check "--bin-path does not call go build" not_called '^go build'
check "--bin-path does not call docker run" not_called '^docker run'

# 7b. Local go build fallback when --bin-path is omitted and go is present
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_go
mock_docker
run_installer --skip-compose
check "go build fallback exits 0" rc_zero
check "go build fallback builds ./cmd/ci-runners" called '^go build .*\./cmd/ci-runners$'
check "go build fallback installs executable binary" is_exec_file "$HOME_DIR/.local/share/ci-runners/bin/ci-runners"
check "go build fallback symlinks ~/.local/bin/ci-runners" is_symlink_to "$HOME_DIR/.local/bin/ci-runners" "$HOME_DIR/.local/share/ci-runners/bin/ci-runners"
check "go build fallback does not invoke docker run" not_called '^docker run'

# 7c. Docker golang:1.25 fallback when neither --bin-path nor go is present
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker
run_installer --skip-compose
check "docker build fallback exits 0" rc_zero
check "docker build fallback invokes docker run with golang:1.25 and ./cmd/ci-runners" called '^docker run .*golang:1\.25.*go build -o /out/ci-runners \./cmd/ci-runners$'
check "docker build fallback runs as host user" called "^docker run .*--user[= ]$(id -u):$(id -g)"
check "docker build fallback installs executable binary" is_exec_file "$HOME_DIR/.local/share/ci-runners/bin/ci-runners"
check "docker build fallback symlinks ~/.local/bin/ci-runners" is_symlink_to "$HOME_DIR/.local/bin/ci-runners" "$HOME_DIR/.local/share/ci-runners/bin/ci-runners"

# ==============================================================================
# 8. Starter config preservation, fallback host_tag, and runtime_profile reconciliation
# ==============================================================================
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker
mkdir -p "$HOME_DIR/.config/ci-runners"
printf 'host_tag: keep-existing\nruntime_profile: kata-dragonball\n' > "$HOME_DIR/.config/ci-runners/config.yaml"
run_installer --bin-path "$PREBUILT" --skip-compose
check "existing config run exits 0" rc_zero
check "existing config is not overwritten" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^host_tag: keep-existing$'
check "existing config reconciles runtime_profile for setup" called '^ci-runners setup .*--profile[= ]kata-dragonball'

fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker
mkdir -p "$HOME_DIR/.config/ci-runners"
printf 'host_tag: keep-existing\nruntime_profile: kata-dragonball\n' > "$HOME_DIR/.config/ci-runners/config.yaml"
run_installer --bin-path "$PREBUILT" --profile sysbox --skip-compose
check "mismatched --profile against existing config exits non-zero" rc_nonzero
check "mismatched --profile reports mismatch error" out_has 'mismatch'
check "mismatched --profile preserves existing config" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^host_tag: keep-existing$'
check "mismatched --profile does not run ci-runners setup" not_called '^ci-runners setup'

fresh
mock_uname Linux 6.8.0-generic x86_64
mock_hostname_fail
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "fallback host_tag run exits 0" rc_zero
check "fallback host_tag defaults to ci-runners when hostname fails" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^host_tag: ci-runners$'

# ==============================================================================
# 9. docker compose step vs --skip-compose
# ==============================================================================
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker
run_installer --bin-path "$PREBUILT"
check "default Linux run exits 0" rc_zero
check "default Linux run invokes docker compose up" called '^docker compose .*up'
check "default Linux run passes CI_RUNNERS_CONFIG_DIR and CI_RUNNERS_STATE_DIR" called "^docker_env CI_RUNNERS_CONFIG_DIR=$HOME_DIR/.config/ci-runners CI_RUNNERS_STATE_DIR=$HOME_DIR/.local/state/ci-runners$"
check "default Linux run invokes ci-runners setup" called '^ci-runners setup .*--profile[= ]sysbox'

fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "--skip-compose exits 0" rc_zero
check "--skip-compose skips docker compose" not_called '^docker compose'
check "--skip-compose still invokes ci-runners setup" called '^ci-runners setup .*--profile[= ]sysbox'

# ==============================================================================
# 10. macOS Lima guest binary staging (--guest-bin-path, cross-build, --skip-vm)
# ==============================================================================
mock_go_with_env() {
  cat > "$MOCKBIN/go" <<'EOF'
#!/usr/bin/env bash
printf 'go_env GOOS=%s GOARCH=%s CGO_ENABLED=%s\n' "${GOOS:-}" "${GOARCH:-}" "${CGO_ENABLED:-}" >> "$CALLS"
printf 'go %s\n' "$*" >> "$CALLS"
if [ "${1:-}" = "build" ]; then
  out_arg=""
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "-o" ]; then
      out_arg="$arg"
      prev=""
      continue
    fi
    case "$arg" in
      -o) prev="-o" ;;
      -o=*) out_arg="${arg#-o=}" ;;
    esac
  done
  if [ -n "$out_arg" ]; then
    mkdir -p "$(dirname "$out_arg")"
    cat > "$out_arg" <<'STUB'
#!/usr/bin/env bash
printf 'ci-runners_env CI_RUNNERS_LIMA_INSTANCE=%s\n' "${CI_RUNNERS_LIMA_INSTANCE:-}" >> "$CALLS"
printf 'ci-runners %s\n' "$*" >> "$CALLS"
STUB
    chmod +x "$out_arg"
  fi
fi
exit 0
EOF
  chmod +x "$MOCKBIN/go"
}

# 10a. --help documents --guest-bin-path and argument validation rejects bad values
fresh
mock_uname Darwin 24.0.0 arm64
mock_sysctl "Apple M3 Pro" 1
run_installer --help
check "--help documents --guest-bin-path" out_has '--guest-bin-path'

run_installer --guest-bin-path
check "missing --guest-bin-path value exits non-zero" rc_nonzero

run_installer --guest-bin-path "$T/does-not-exist"
check "non-existent --guest-bin-path exits non-zero" rc_nonzero

# 10b. --guest-bin-path stages provided Linux arm64 binary into Lima VM before ci-runners setup without go build
fresh
mock_uname Darwin 24.0.0 arm64
mock_sysctl "Apple M3 Pro" 1
mock_limactl
mock_go_with_env
GUEST_BIN="$T/prebuilt-ci-runners-linux-arm64"
cp "$PREBUILT" "$GUEST_BIN"
run_installer --bin-path "$PREBUILT" --guest-bin-path "$GUEST_BIN"
check "Darwin --guest-bin-path exits 0" rc_zero
check "Darwin --guest-bin-path does not invoke go build" not_called '^go build '
check "Darwin --guest-bin-path copies binary into Lima VM" called "^limactl copy .*${GUEST_BIN}.*ci-runners:"
check "Darwin --guest-bin-path installs binary to /usr/local/bin/ci-runners inside Lima VM" called '^limactl shell .*ci-runners.*sudo install -m 0755 .* /usr/local/bin/ci-runners'
check "Darwin --guest-bin-path copies guest binary before ci-runners setup" called_before '^limactl copy ' '^ci-runners setup '
check "Darwin --guest-bin-path installs guest binary before ci-runners setup" called_before '^limactl shell .*sudo install -m 0755 .* /usr/local/bin/ci-runners' '^ci-runners setup '

# 10c. Without --guest-bin-path on macOS, cross-builds linux/arm64 and stages into Lima VM before ci-runners setup
fresh
mock_uname Darwin 24.0.0 arm64
mock_sysctl "Apple M3 Pro" 1
mock_limactl
mock_go_with_env
run_installer --bin-path "$PREBUILT"
check "Darwin guest cross-build exits 0" rc_zero
check "Darwin guest cross-build sets GOOS=linux GOARCH=arm64 CGO_ENABLED=0" called '^go_env GOOS=linux GOARCH=arm64 CGO_ENABLED=0$'
check "Darwin guest cross-build invokes go build ./cmd/ci-runners" called '^go build .*\./cmd/ci-runners$'
check "Darwin guest cross-build copies binary into Lima VM" called '^limactl copy .*ci-runners:'
check "Darwin guest cross-build installs binary to /usr/local/bin/ci-runners inside Lima VM" called '^limactl shell .*ci-runners.*sudo install -m 0755 .* /usr/local/bin/ci-runners'
check "Darwin guest cross-build copies guest binary before ci-runners setup" called_before '^limactl copy ' '^ci-runners setup '
check "Darwin guest cross-build installs guest binary before ci-runners setup" called_before '^limactl shell .*sudo install -m 0755 .* /usr/local/bin/ci-runners' '^ci-runners setup '

# 10d. --skip-vm on macOS skips guest binary staging into Lima VM
fresh
mock_uname Darwin 24.0.0 arm64
mock_sysctl "Apple M3 Pro" 1
mock_limactl
mock_go_with_env
GUEST_BIN="$T/prebuilt-ci-runners-linux-arm64"
cp "$PREBUILT" "$GUEST_BIN"
run_installer --bin-path "$PREBUILT" --guest-bin-path "$GUEST_BIN" --skip-vm
check "Darwin --skip-vm with --guest-bin-path exits 0" rc_zero
check "Darwin --skip-vm skips limactl copy" not_called '^limactl copy'
check "Darwin --skip-vm skips limactl shell" not_called '^limactl shell'
check "Darwin --skip-vm skips guest go build" not_called '^go build '

# ==============================================================================
# 11. Linux/WSL2 docker compose plugin check
# ==============================================================================
mock_docker_without_compose() {
  cat > "$MOCKBIN/docker" <<'EOF'
#!/usr/bin/env bash
printf 'docker %s\n' "$*" >> "$CALLS"
if [ "${1:-}" = "compose" ]; then
  printf "docker: 'compose' is not a docker command.\n" >&2
  exit 1
fi
exit 0
EOF
  chmod +x "$MOCKBIN/docker"
}

# 11a. Missing docker-compose-plugin fails with clear remediation and does not invoke docker compose up
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker_without_compose
run_installer --bin-path "$PREBUILT"
check "missing docker compose plugin exits non-zero" rc_nonzero
check "missing docker compose plugin checks docker compose version" called '^docker compose version'
check "missing docker compose plugin mentions docker-compose-plugin" out_has 'docker-compose-plugin'
check "missing docker compose plugin mentions --skip-compose" out_has '--skip-compose'
check "missing docker compose plugin does not invoke docker compose up" not_called '^docker compose .*-f .*up'

# 11b. --skip-compose succeeds even when docker compose plugin is missing
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker_without_compose
run_installer --bin-path "$PREBUILT" --skip-compose
check "missing docker compose plugin with --skip-compose exits 0" rc_zero
check "missing docker compose plugin with --skip-compose skips docker compose" not_called '^docker compose'
check "missing docker compose plugin with --skip-compose still runs ci-runners setup" called '^ci-runners setup .*--profile[= ]sysbox'

# ==============================================================================
# 12. runtime_tmpfs gate before docker compose startup
# ==============================================================================
mock_prebuilt_setup_fail_runtime_tmpfs() {
  cat > "$PREBUILT" <<'STUB'
#!/usr/bin/env bash
printf 'ci-runners_env CI_RUNNERS_LIMA_INSTANCE=%s
' "${CI_RUNNERS_LIMA_INSTANCE:-}" >> "$CALLS"
printf 'ci-runners %s
' "$*" >> "$CALLS"
if [ "${1:-}" = "setup" ]; then
  printf '[FAIL] runtime_tmpfs: /run/ci-runners is missing
'
  exit 1
fi
STUB
  chmod +x "$PREBUILT"
}

mock_prebuilt_setup_pass_with_runtime_tmpfs() {
  cat > "$PREBUILT" <<'STUB'
#!/usr/bin/env bash
printf 'ci-runners_env CI_RUNNERS_LIMA_INSTANCE=%s
' "${CI_RUNNERS_LIMA_INSTANCE:-}" >> "$CALLS"
printf 'ci-runners %s
' "$*" >> "$CALLS"
if [ "${1:-}" = "setup" ]; then
  printf '[PASS] runtime_tmpfs: /run/ci-runners is a tmpfs with uid=65532 gid=65532
'
fi
STUB
  chmod +x "$PREBUILT"
}

# 12a. When ci-runners setup reports runtime_tmpfs failure, install.sh fails before docker compose up
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker
mock_prebuilt_setup_fail_runtime_tmpfs
run_installer --bin-path "$PREBUILT"
check "runtime_tmpfs failure exits non-zero" rc_nonzero
check "runtime_tmpfs failure runs ci-runners setup before aborting" called '^ci-runners setup .*--profile[= ]sysbox'
check "runtime_tmpfs failure prints --install-runtime-dir remediation" out_has 'sudo ci-runners setup --install-runtime-dir'
check "runtime_tmpfs failure does not invoke docker compose up" not_called '^docker compose .*-f .*up'

# 12b. When runtime_tmpfs passes, install.sh invokes ci-runners setup before docker compose up
fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker
mock_prebuilt_setup_pass_with_runtime_tmpfs
run_installer --bin-path "$PREBUILT"
check "runtime_tmpfs pass exits 0" rc_zero
check "runtime_tmpfs pass runs ci-runners setup before docker compose up" called_before '^ci-runners setup ' '^docker compose .*-f .*up'

# 12d. Unrelated setup failure with [PASS] runtime_tmpfs propagates failure without runtime_tmpfs remediation
mock_prebuilt_setup_pass_runtime_fail_kvm() {
  cat > "$PREBUILT" <<'STUB'
#!/usr/bin/env bash
printf 'ci-runners_env CI_RUNNERS_LIMA_INSTANCE=%s\n' "${CI_RUNNERS_LIMA_INSTANCE:-}" >> "$CALLS"
printf 'ci-runners %s\n' "$*" >> "$CALLS"
if [ "${1:-}" = "setup" ]; then
  printf '[PASS] runtime_tmpfs: /run/ci-runners is a tmpfs with uid=65532 gid=65532\n'
  printf '[FAIL] kvm: /dev/kvm not found\n'
  exit 1
fi
STUB
  chmod +x "$PREBUILT"
}

fresh
mock_uname Linux 6.8.0-generic x86_64
mock_docker
mock_prebuilt_setup_pass_runtime_fail_kvm
run_installer --bin-path "$PREBUILT"
check "unrelated setup failure exits 1" [ "$RC" -eq 1 ]
check "unrelated setup failure with [PASS] runtime_tmpfs omits --install-runtime-dir remediation" not_ok out_has 'sudo ci-runners setup --install-runtime-dir'
check "unrelated setup failure does not invoke docker compose up" not_called '^docker compose .*-f .*up'

# 12c. install.sh contains explicit runtime_tmpfs gate remediation referencing --install-runtime-dir
check "install.sh references runtime_tmpfs gate" grep -Eq -- 'runtime_tmpfs' "$INSTALLER"
check "install.sh references sudo ci-runners setup --install-runtime-dir" grep -Fq -- 'sudo ci-runners setup --install-runtime-dir' "$INSTALLER"

# ==============================================================================
# 13. WSL2 profile auto-selection (hermetic kernel + filesystem detection)
# ==============================================================================
# 13a. WSL2 6.18.33 + ext4 (stat reports ext2/ext3, findmnt reports ext4) -> sysbox
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_docker
run_installer --dry-run --bin-path "$PREBUILT"
check "WSL2 6.18.33 + ext4 dry-run exits 0" rc_zero
check "WSL2 6.18.33 + ext4 dry-run selects sysbox" out_has 'profile=sysbox'
check "WSL2 6.18.33 + ext4 dry-run reports >= 6.3 reason" out_has '>= 6\.3'
check "WSL2 6.18.33 + ext4 dry-run reports ext4 reason" out_has 'ext4'

# 13b. WSL2 6.3.0 boundary + btrfs -> sysbox
fresh
mock_uname Linux 6.3.0-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.3.0-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'btrfs'
mock_findmnt 'btrfs'
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "WSL2 6.3.0 + btrfs exits 0" rc_zero
check "WSL2 6.3.0 + btrfs selects sysbox" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*sysbox$'

# 13c. WSL2 6.3.0 boundary + zfs -> sysbox
fresh
mock_uname Linux 6.3.0-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.3.0-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'zfs'
mock_findmnt 'zfs'
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "WSL2 6.3.0 + zfs exits 0" rc_zero
check "WSL2 6.3.0 + zfs selects sysbox" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*sysbox$'

# 13d. WSL2 6.6.87 + xfs (ftype=1) -> sysbox
fresh
mock_uname Linux 6.6.87.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.6.87.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'xfs'
mock_findmnt 'xfs'
mock_xfs_info 1
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "WSL2 6.6.87 + xfs ftype=1 exits 0" rc_zero
check "WSL2 6.6.87 + xfs ftype=1 selects sysbox" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*sysbox$'

# 13e. WSL2 6.2.9 + ext4 -> fallback kata-dragonball
fresh
mock_uname Linux 6.2.9-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.2.9-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "WSL2 6.2.9 + ext4 exits 0" rc_zero
check "WSL2 6.2.9 + ext4 falls back to kata-dragonball" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*kata-dragonball$'

# 13f. WSL2 6.6.87 + xfs (ftype=0) -> fallback kata-dragonball
fresh
mock_uname Linux 6.6.87.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.6.87.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'xfs'
mock_findmnt 'xfs'
mock_xfs_info 0
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "WSL2 6.6.87 + xfs ftype=0 exits 0" rc_zero
check "WSL2 6.6.87 + xfs ftype=0 falls back to kata-dragonball" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*kata-dragonball$'

# 13g. WSL2 6.18.33 + 9p -> fallback kata-dragonball
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs '9p'
mock_findmnt '9p'
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "WSL2 6.18.33 + 9p exits 0" rc_zero
check "WSL2 6.18.33 + 9p falls back to kata-dragonball" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*kata-dragonball$'

# 13h. WSL2 6.18.33 + drvfs -> fallback kata-dragonball
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'drvfs'
mock_findmnt 'drvfs'
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "WSL2 6.18.33 + drvfs exits 0" rc_zero
check "WSL2 6.18.33 + drvfs falls back to kata-dragonball" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*kata-dragonball$'

# 13i. Explicit --profile kata-dragonball override on WSL2 6.18.33 + ext4
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_docker
run_installer --bin-path "$PREBUILT" --profile kata-dragonball --skip-compose
check "WSL2 6.18.33 + ext4 explicit override exits 0" rc_zero
check "WSL2 6.18.33 + ext4 explicit override writes kata-dragonball" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*kata-dragonball$'
check "WSL2 6.18.33 + ext4 explicit override runs setup --profile kata-dragonball" called '^ci-runners setup .*--profile[= ]kata-dragonball'

# 13j. Existing config.yaml preservation on WSL2 6.18.33 + ext4
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT" "$HOME_DIR/.config/ci-runners"
printf 'host_tag: keep-wsl2\nruntime_profile: kata-dragonball\n' > "$HOME_DIR/.config/ci-runners/config.yaml"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_docker
run_installer --bin-path "$PREBUILT" --skip-compose
check "WSL2 6.18.33 + ext4 existing config exits 0" rc_zero
check "WSL2 6.18.33 + ext4 preserves existing runtime_profile" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^runtime_profile:[[:space:]]*kata-dragonball$'
check "WSL2 6.18.33 + ext4 preserves existing host_tag" file_has "$HOME_DIR/.config/ci-runners/config.yaml" '^host_tag: keep-wsl2$'
check "WSL2 6.18.33 + ext4 runs setup with preserved profile" called '^ci-runners setup .*--profile[= ]kata-dragonball'

# 13k. WSL_DISTRO_NAME env detection parity (kernel string lacks microsoft/wsl)
fresh
mock_uname Linux 6.18.33-generic x86_64
printf 'Linux version 6.18.33-generic (gcc)\n' > "$PROC_VER"
WSL_DISTRO_NAME="Ubuntu"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_docker
run_installer --dry-run --bin-path "$PREBUILT"
check "WSL_DISTRO_NAME ext4 dry-run exits 0" rc_zero
check "WSL_DISTRO_NAME detects platform=wsl2" out_has 'platform=wsl2'
check "WSL_DISTRO_NAME ext4 selects sysbox" out_has 'profile=sysbox'

fresh
mock_uname Linux 6.18.33-generic x86_64
printf 'Linux version 6.18.33-generic (gcc)\n' > "$PROC_VER"
WSL_DISTRO_NAME="Ubuntu"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs '9p'
mock_findmnt '9p'
mock_docker
run_installer --dry-run --bin-path "$PREBUILT"
check "WSL_DISTRO_NAME 9p dry-run exits 0" rc_zero
check "WSL_DISTRO_NAME 9p detects platform=wsl2" out_has 'platform=wsl2'
check "WSL_DISTRO_NAME 9p falls back to kata-dragonball" out_has 'profile=kata-dragonball'

# ==============================================================================
# 14. Safe --sysbox-deb <path> installation and rollback
# ==============================================================================
# 14a. --help documents --sysbox-deb and argument validation
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
run_installer --help
check "--help documents --sysbox-deb" out_has '--sysbox-deb'

run_installer --sysbox-deb
check "missing --sysbox-deb value exits non-zero" rc_nonzero

run_installer --sysbox-deb "$T/missing-sysbox.deb"
check "non-existent --sysbox-deb exits non-zero" rc_nonzero

fresh
mock_uname Darwin 24.0.0 arm64
mock_sysctl "Apple M3 Pro" 1
DEB_FILE="$T/sysbox-ce.deb"
printf 'fake-deb\n' > "$DEB_FILE"
run_installer --bin-path "$PREBUILT" --sysbox-deb "$DEB_FILE"
check "--sysbox-deb on darwin exits non-zero" rc_nonzero

fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
DEB_FILE="$T/sysbox-ce.deb"
printf 'fake-deb\n' > "$DEB_FILE"
run_installer --bin-path "$PREBUILT" --profile kata-dragonball --sysbox-deb "$DEB_FILE" --skip-compose
check "--sysbox-deb with kata-dragonball exits non-zero" rc_nonzero

# 14b. --sysbox-deb --dry-run has zero side effects
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_sudo
mock_systemctl 1 1 1
mock_dpkg sysbox-ce 0 0 0
mock_dpkg_deb sysbox-ce
mock_docker
DEB_FILE="$T/sysbox-ce.deb"
printf 'fake-deb\n' > "$DEB_FILE"
run_installer --dry-run --bin-path "$PREBUILT" --sysbox-deb "$DEB_FILE"
check "--sysbox-deb --dry-run exits 0" rc_zero
check "--sysbox-deb --dry-run does not call dpkg" not_called '^dpkg '
check "--sysbox-deb --dry-run does not call systemctl" not_called '^systemctl '
check "--sysbox-deb --dry-run does not call ci-runners setup" not_called '^ci-runners setup'

# 14c. Happy path ordering and never calling docker rm
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
CI_RUNNERS_DOCKER_DAEMON_JSON="$T/daemon.json"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
printf '{"log-driver":"json-file"}\n' > "$CI_RUNNERS_DOCKER_DAEMON_JSON"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_sudo
mock_systemctl 1 1 1
mock_dpkg sysbox-ce 0 0 0
mock_dpkg_deb sysbox-ce
mock_docker
DEB_FILE="$T/sysbox-ce.deb"
printf 'fake-deb\n' > "$DEB_FILE"
run_installer --bin-path "$PREBUILT" --sysbox-deb "$DEB_FILE" --skip-compose
check "--sysbox-deb happy path exits 0" rc_zero
check "--sysbox-deb unpacks before stopping docker.socket" called_before '^dpkg --unpack ' '^systemctl stop docker\.socket'
check "--sysbox-deb stops docker.socket before docker.service" called_before '^systemctl stop docker\.socket' '^systemctl stop docker\.service'
check "--sysbox-deb stops docker.service before dpkg --configure -a" called_before '^systemctl stop docker\.service' '^dpkg --configure -a'
check "--sysbox-deb runs dpkg --configure -a before starting docker.socket" called_before '^dpkg --configure -a' '^systemctl start docker\.socket'
check "--sysbox-deb starts docker.socket before docker.service" called_before '^systemctl start docker\.socket' '^systemctl start docker\.service'
check "--sysbox-deb starts docker.service before ci-runners setup --profile sysbox" called_before '^systemctl start docker\.service' '^ci-runners setup .*--profile[= ]sysbox'
check "--sysbox-deb never calls docker rm" not_called '^docker rm'

# 14d. Failure before stop: dpkg --unpack fails -> Docker never stopped
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
CI_RUNNERS_DOCKER_DAEMON_JSON="$T/daemon.json"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
printf '{"log-driver":"json-file"}\n' > "$CI_RUNNERS_DOCKER_DAEMON_JSON"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_sudo
mock_systemctl 1 1 1
mock_dpkg sysbox-ce 0 1 0
mock_dpkg_deb sysbox-ce
mock_docker
DEB_FILE="$T/sysbox-ce.deb"
printf 'fake-deb\n' > "$DEB_FILE"
run_installer --bin-path "$PREBUILT" --sysbox-deb "$DEB_FILE" --skip-compose
check "--sysbox-deb unpack failure exits non-zero" rc_nonzero
check "--sysbox-deb unpack failure called dpkg --unpack" called '^dpkg --unpack '
check "--sysbox-deb unpack failure never stops docker" not_called '^systemctl stop'
check "--sysbox-deb unpack failure never runs dpkg --configure" not_called '^dpkg --configure'
check "--sysbox-deb unpack failure never runs ci-runners setup" not_called '^ci-runners setup'

# 14e. Rollback on dpkg --configure -a failure (fresh install): remove pkg, restore daemon.json, restart active Docker
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
CI_RUNNERS_DOCKER_DAEMON_JSON="$T/daemon.json"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
printf '{"log-driver":"json-file","marker":"before"}\n' > "$CI_RUNNERS_DOCKER_DAEMON_JSON"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_sudo
mock_systemctl 1 1 1
mock_dpkg sysbox-ce-custom 0 0 1 "$CI_RUNNERS_DOCKER_DAEMON_JSON"
mock_dpkg_deb sysbox-ce-custom
mock_docker
DEB_FILE="$T/sysbox-ce.deb"
printf 'fake-deb\n' > "$DEB_FILE"
run_installer --bin-path "$PREBUILT" --sysbox-deb "$DEB_FILE" --skip-compose
check "--sysbox-deb fresh configure failure exits non-zero" rc_nonzero
check "--sysbox-deb fresh configure failure removes dpkg-deb package name" called '^dpkg (--remove|-r) sysbox-ce-custom$'
check "--sysbox-deb fresh configure failure restores daemon.json" file_has "$CI_RUNNERS_DOCKER_DAEMON_JSON" '"marker":"before"'
check "--sysbox-deb fresh configure failure removes sysbox-runc mutation" file_lacks "$CI_RUNNERS_DOCKER_DAEMON_JSON" 'sysbox-runc'
check "--sysbox-deb fresh configure failure restarts docker.socket" called '^systemctl start docker\.socket'
check "--sysbox-deb fresh configure failure restarts docker.service" called '^systemctl start docker\.service'

# 14f. Rollback on dpkg --configure -a failure (upgrade): skip --remove and restart active Docker
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
CI_RUNNERS_DOCKER_DAEMON_JSON="$T/daemon.json"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
printf '{"log-driver":"json-file","marker":"before"}\n' > "$CI_RUNNERS_DOCKER_DAEMON_JSON"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_sudo
mock_systemctl 1 1 1
mock_dpkg sysbox-ce 1 0 1 "$CI_RUNNERS_DOCKER_DAEMON_JSON"
mock_dpkg_deb sysbox-ce
mock_docker
DEB_FILE="$T/sysbox-ce.deb"
printf 'fake-deb\n' > "$DEB_FILE"
run_installer --bin-path "$PREBUILT" --sysbox-deb "$DEB_FILE" --skip-compose
check "--sysbox-deb upgrade configure failure exits non-zero" rc_nonzero
check "--sysbox-deb upgrade configure failure skips dpkg --remove" not_called '^dpkg (--remove|-r|--purge|-P) '
check "--sysbox-deb upgrade configure failure restarts docker.socket" called '^systemctl start docker\.socket'
check "--sysbox-deb upgrade configure failure restarts docker.service" called '^systemctl start docker\.service'

# 14g. Rollback on dpkg --configure -a failure (previously-stopped Docker stays stopped)
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
CI_RUNNERS_DOCKER_DAEMON_JSON="$T/daemon.json"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
printf '{"log-driver":"json-file","marker":"before"}\n' > "$CI_RUNNERS_DOCKER_DAEMON_JSON"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_sudo
mock_systemctl 1 0 0
mock_dpkg sysbox-ce 0 0 1 "$CI_RUNNERS_DOCKER_DAEMON_JSON"
mock_dpkg_deb sysbox-ce
mock_docker
DEB_FILE="$T/sysbox-ce.deb"
printf 'fake-deb\n' > "$DEB_FILE"
run_installer --bin-path "$PREBUILT" --sysbox-deb "$DEB_FILE" --skip-compose
check "--sysbox-deb stopped-docker configure failure exits non-zero" rc_nonzero
check "--sysbox-deb stopped-docker stays stopped (socket)" not_called '^systemctl start docker\.socket'
check "--sysbox-deb stopped-docker stays stopped (service)" not_called '^systemctl start docker\.service'

# 14h. Non-systemd host fails fast before --unpack with /etc/wsl.conf guidance
fresh
mock_uname Linux 6.18.33.2-microsoft-standard-WSL2 x86_64
printf 'Linux version 6.18.33.2-microsoft-standard-WSL2 (gcc)\n' > "$PROC_VER"
CI_RUNNERS_DOCKER_DATA_ROOT="$T/docker-root"
mkdir -p "$CI_RUNNERS_DOCKER_DATA_ROOT"
mock_stat_fs 'ext2/ext3'
mock_findmnt 'ext4'
mock_sudo
mock_systemctl 0 0 0
mock_dpkg sysbox-ce 0 0 0
mock_dpkg_deb sysbox-ce
mock_docker
DEB_FILE="$T/sysbox-ce.deb"
printf 'fake-deb\n' > "$DEB_FILE"
run_installer --bin-path "$PREBUILT" --sysbox-deb "$DEB_FILE" --skip-compose
check "--sysbox-deb non-systemd exits non-zero" rc_nonzero
check "--sysbox-deb non-systemd fails before dpkg --unpack" not_called '^dpkg --unpack'
check "--sysbox-deb non-systemd prints /etc/wsl.conf guidance" out_has '/etc/wsl\.conf'

# ==============================================================================
# 15. stage_darwin_guest_binary cleans up remote temp file on exit/failure
# ==============================================================================
mock_limactl_fail_copy() {
  cat > "$MOCKBIN/limactl" <<'EOF'
#!/usr/bin/env bash
printf 'limactl %s\n' "$*" >> "$CALLS"
case "${1:-}" in
  --version) printf 'limactl version 1.0.0\n' ;;
  list)      exit 0 ;;
  copy)      exit 1 ;;
esac
exit 0
EOF
  chmod +x "$MOCKBIN/limactl"
}

mock_limactl_fail_install() {
  cat > "$MOCKBIN/limactl" <<'EOF'
#!/usr/bin/env bash
printf 'limactl %s\n' "$*" >> "$CALLS"
case "${1:-}" in
  --version) printf 'limactl version 1.0.0\n' ;;
  list)      exit 0 ;;
  shell)
    case "$*" in
      *"sudo install"*) exit 1 ;;
    esac
    ;;
esac
exit 0
EOF
  chmod +x "$MOCKBIN/limactl"
}

remote_tmp_from_copy() {
  sed -nE 's/^limactl copy [^ ]+ [^:]+:([^ ]+)$/\1/p' "$CALLS" | head -n 1
}

# 13a. When limactl copy fails, exit cleanup removes the remote temp file
fresh
mock_uname Darwin 24.0.0 arm64
mock_sysctl "Apple M3 Pro" 1
mock_limactl_fail_copy
GUEST_BIN="$T/prebuilt-ci-runners-linux-arm64"
cp "$PREBUILT" "$GUEST_BIN"
run_installer --bin-path "$PREBUILT" --guest-bin-path "$GUEST_BIN" --lima-name cleanup-vm
REMOTE_TMP=$(remote_tmp_from_copy)
check "limactl copy failure exits non-zero" rc_nonzero
check "limactl copy failure captured remote temp path" [ -n "$REMOTE_TMP" ]
check "limactl copy failure cleans up remote temp file on exit" grep -Fxq -- "limactl shell cleanup-vm -- rm -f $REMOTE_TMP" "$CALLS"

# 13b. When limactl shell ... sudo install fails, exit cleanup removes the remote temp file
fresh
mock_uname Darwin 24.0.0 arm64
mock_sysctl "Apple M3 Pro" 1
mock_limactl_fail_install
GUEST_BIN="$T/prebuilt-ci-runners-linux-arm64"
cp "$PREBUILT" "$GUEST_BIN"
run_installer --bin-path "$PREBUILT" --guest-bin-path "$GUEST_BIN" --lima-name cleanup-vm
REMOTE_TMP=$(remote_tmp_from_copy)
check "limactl sudo install failure exits non-zero" rc_nonzero
check "limactl sudo install failure captured remote temp path" [ -n "$REMOTE_TMP" ]
check "limactl sudo install failure cleans up remote temp file on exit" grep -Fxq -- "limactl shell cleanup-vm -- rm -f $REMOTE_TMP" "$CALLS"

printf '\npassed: %d, failed: %d\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
