#!/usr/bin/env bash
# Test specification for scripts/verify-go.sh (Go verification and temp artifact lifecycle).
set -u

HERE=$(cd "$(dirname "$0")/.." && pwd)
SCRIPT="$HERE/scripts/verify-go.sh"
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
called() { grep -Eq -- "$1" "$CALLS"; }
not_called() { ! grep -Eq -- "$1" "$CALLS"; }
file_lacks() { [ -f "$1" ] && ! grep -Eq -- "$2" "$1"; }

LEGACY_SLUG="ci-""gate"
LEGACY_PREFIX="CI_""GATE"
LEGACY_REPO="docker-${LEGACY_SLUG}"
LEGACY_RE="${LEGACY_SLUG}|${LEGACY_PREFIX}|${LEGACY_REPO}"

# Build a clean directory of core POSIX utilities so host go/docker never leak
# into test PATHs.
SYSBIN="$ROOT/sysbin"
mkdir -p "$SYSBIN"
for tool in awk basename bash cat chmod cp cut date dirname env find grep head \
  id install ln ls mkdir mktemp mv printf pwd readlink realpath rm sed sh sleep \
  sort stat tail tr wc which; do
  if p=$(command -v "$tool" 2>/dev/null); then
    ln -sf "$p" "$SYSBIN/$tool"
  fi
done

fresh() {
  T=$(mktemp -d "$ROOT/case.XXXXXX")
  HOME_DIR="$T/home"
  TEST_TMPDIR="$T/tmp"
  MOCKBIN="$T/mockbin"
  CALLS="$T/calls.log"
  OUT_LOG="$T/outdirs.log"
  READY_FILE="$T/ready"
  mkdir -p "$HOME_DIR" "$TEST_TMPDIR" "$MOCKBIN"
  : > "$CALLS"
  : > "$OUT_LOG"
  OUT=""
  RC=0
}

mock_go() {
  local fail_build=${1:-0}
  cat > "$MOCKBIN/go" <<EOF
#!/usr/bin/env bash
printf 'go_env GOOS=%s GOARCH=%s CGO_ENABLED=%s\n' "\${GOOS:-}" "\${GOARCH:-}" "\${CGO_ENABLED:-}" >> "\$CALLS"
printf 'go %s\n' "\$*" >> "\$CALLS"
if [ "\${1:-}" = "build" ]; then
  if [ "$fail_build" -eq 1 ]; then
    printf 'simulated go build failure\n' >&2
    exit 1
  fi
  out_arg=""
  prev=""
  for arg in "\$@"; do
    if [ "\$prev" = "-o" ]; then
      out_arg="\$arg"
      break
    fi
    case "\$arg" in
      -o)   prev="-o" ;;
      -o=*) out_arg="\${arg#-o=}"; break ;;
    esac
  done
  if [ -n "\$out_arg" ]; then
    out_dir=\$(dirname "\$out_arg")
    printf '%s\n' "\$out_dir" >> "\$OUT_LOG"
    mkdir -p "\$out_dir"
    printf '#!/usr/bin/env bash\nexit 0\n' > "\$out_arg"
    chmod +x "\$out_arg"
  fi
fi
exit 0
EOF
  chmod +x "$MOCKBIN/go"
}

mock_docker() {
  local mode=${1:-ok}
  cat > "$MOCKBIN/docker" <<EOF
#!/usr/bin/env bash
printf 'docker %s\n' "\$*" >> "\$CALLS"
case "$mode" in
  fail)
    printf 'simulated docker run failure\n' >&2
    exit 1
    ;;
  block)
    : > "\$READY_FILE"
    sleep 30
    ;;
esac
exit 0
EOF
  chmod +x "$MOCKBIN/docker"
}

run_script() {
  OUT=$(
    env -i \
      HOME="$HOME_DIR" \
      TMPDIR="$TEST_TMPDIR" \
      PATH="$MOCKBIN:$SYSBIN" \
      CALLS="$CALLS" \
      OUT_LOG="$OUT_LOG" \
      READY_FILE="$READY_FILE" \
      bash "$SCRIPT" "$@" 2>&1
  )
  RC=$?
}

unique_out_dir() {
  [ -s "$OUT_LOG" ] || return 1
  sort -u "$OUT_LOG" | head -n 1
}

tmpdir_is_clean() {
  local left
  left=$(find "$TEST_TMPDIR" -mindepth 1 -maxdepth 1 2>/dev/null || true)
  [ -z "$left" ]
}

out_dir_under_tmpdir() {
  local d=$1
  [ -n "$d" ] && [[ "$d" == "$TEST_TMPDIR"/* ]]
}

out_dir_removed() {
  local d=$1
  [ -n "$d" ] && [ ! -e "$d" ]
}

# ==============================================================================
# 1. File existence, executability, syntax, and legacy hygiene
# ==============================================================================
check "verify-go.sh exists" test -f "$SCRIPT"
check "verify-go.sh is executable" test -x "$SCRIPT"
check "verify-go.sh passes bash -n" bash -n "$SCRIPT"
check "verify-go.sh contains zero legacy references" file_lacks "$SCRIPT" "$LEGACY_RE"

# ==============================================================================
# 2. Success path: runs test, vet, static linux/windows builds, alpine smoke, cleans up
# ==============================================================================
fresh
mock_go 0
mock_docker ok
run_script
OUT_DIR=$(unique_out_dir || true)

check "success path exits 0" rc_zero
check "runs go test -race ./..." called '^go test -race \./\.\.\.$'
check "runs go vet ./..." called '^go vet \./\.\.\.$'
check "builds static linux ci-runners binary" called '^go build -o .*/ci-runners \./cmd/ci-runners$'
check "builds with CGO_ENABLED=0 GOOS=linux" called '^go_env GOOS=linux .*CGO_ENABLED=0$'
check "builds static windows ci-runners.exe binary" called '^go build -o .*/ci-runners\.exe \./cmd/ci-runners$'
check "builds with CGO_ENABLED=0 GOOS=windows" called '^go_env GOOS=windows .*CGO_ENABLED=0$'
check "creates temp output dir under TMPDIR" out_dir_under_tmpdir "$OUT_DIR"
check "runs alpine:3.24 --version smoke check" called "^docker run --rm -v ${OUT_DIR}:/dist:ro alpine:3\\.24 /dist/ci-runners --version$"
check "removes temp output dir on exit" out_dir_removed "$OUT_DIR"
check "leaves TMPDIR clean on exit" tmpdir_is_clean

# ==============================================================================
# 3. Failure path: go build fails -> exits non-zero and cleans up temp dir
# ==============================================================================
fresh
mock_go 1
mock_docker ok
run_script
check "go build failure exits non-zero" rc_nonzero
check "go build failure does not invoke docker run" not_called '^docker run'
check "go build failure leaves TMPDIR clean" tmpdir_is_clean

# ==============================================================================
# 4. Failure path: docker run fails -> exits non-zero and cleans up temp dir
# ==============================================================================
fresh
mock_go 0
mock_docker fail
run_script
OUT_DIR=$(unique_out_dir || true)
check "docker run failure exits non-zero" rc_nonzero
check "docker run failure created temp output dir under TMPDIR" out_dir_under_tmpdir "$OUT_DIR"
check "docker run failure removes temp output dir" out_dir_removed "$OUT_DIR"
check "docker run failure leaves TMPDIR clean" tmpdir_is_clean

# ==============================================================================
# 5. Signal cleanup: SIGTERM and SIGINT remove temp dir
# ==============================================================================
run_signal_case() {
  local sig=$1
  fresh
  mock_go 0
  mock_docker block
  local ready_flag="$T/ready_seen"
  rm -f "$ready_flag"

  python3 - "$sig" "$SCRIPT" "$HOME_DIR" "$TEST_TMPDIR" "$MOCKBIN:$SYSBIN" \
    "$CALLS" "$OUT_LOG" "$READY_FILE" "$T/out.log" "$ready_flag" <<'PY'
import os
import signal
import subprocess
import sys
import time

sig_name, script, home, tmpdir, path, calls, out_log, ready_file, log_path, ready_flag = sys.argv[1:]
sig = getattr(signal, f"SIG{sig_name}")
env = {
    "HOME": home,
    "TMPDIR": tmpdir,
    "PATH": path,
    "CALLS": calls,
    "OUT_LOG": out_log,
    "READY_FILE": ready_file,
}

def restore_signals():
    signal.signal(signal.SIGINT, signal.SIG_DFL)
    signal.signal(signal.SIGTERM, signal.SIG_DFL)
    os.setsid()

with open(log_path, "wb") as log:
    proc = subprocess.Popen(
        ["bash", script],
        env=env,
        stdout=log,
        stderr=subprocess.STDOUT,
        preexec_fn=restore_signals,
    )
    deadline = time.monotonic() + 5.0
    ready_seen = False
    while time.monotonic() < deadline:
        if os.path.exists(ready_file):
            ready_seen = True
            break
        if proc.poll() is not None:
            break
        time.sleep(0.05)

    if ready_seen:
        with open(ready_flag, "w", encoding="utf-8") as f:
            f.write("1\n")

    try:
        os.killpg(proc.pid, sig)
    except ProcessLookupError:
        pass

    try:
        rc = proc.wait(timeout=10)
    except subprocess.TimeoutExpired:
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        rc = proc.wait()

sys.exit(128 - rc if rc < 0 else rc)
PY
  RC=$?

  local ready_seen=0
  if [ -f "$ready_flag" ]; then
    ready_seen=1
  fi
  OUT=$(cat "$T/out.log" 2>/dev/null || true)
  OUT_DIR=$(unique_out_dir || true)

  check "$sig reached blocking docker step" [ "$ready_seen" -eq 1 ]
  check "$sig exits non-zero" rc_nonzero
  check "$sig removes temp output dir" out_dir_removed "$OUT_DIR"
  check "$sig leaves TMPDIR clean" tmpdir_is_clean
}

run_signal_case TERM
run_signal_case INT

# ==============================================================================
# 6. Unique temp directories per invocation (no fixed /tmp/* collision)
# ==============================================================================
fresh
mock_go 0
mock_docker ok
run_script
OUT_DIR_1=$(unique_out_dir || true)
: > "$OUT_LOG"
run_script
OUT_DIR_2=$(unique_out_dir || true)

check "first invocation used TMPDIR" out_dir_under_tmpdir "$OUT_DIR_1"
check "second invocation used TMPDIR" out_dir_under_tmpdir "$OUT_DIR_2"
check "invocations use distinct temp directories" [ -n "$OUT_DIR_1" ] && [ -n "$OUT_DIR_2" ] && [ "$OUT_DIR_1" != "$OUT_DIR_2" ]
check "both invocations leave TMPDIR clean" tmpdir_is_clean

printf '\npassed: %d, failed: %d\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
