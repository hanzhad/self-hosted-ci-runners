#!/usr/bin/env bash
# Test specification for scripts/unlock.sh (RAM-only ci-runners unlock helper).
set -u

HERE=$(cd "$(dirname "$0")/.." && pwd)
UNLOCKER="$HERE/scripts/unlock.sh"
ROOT=$(mktemp -d)
trap 'rm -rf "$ROOT"' EXIT

TOKEN="fake-unlock-sentinel-token-42"
HYPHEN_TOKEN="-n-sentinel-token-99"

PASS=0
FAIL=0
OUT=""
RC=0

assert_check() {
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

rc_eq() { [ "$RC" -eq "$1" ]; }
rc_zero() { [ "$RC" -eq 0 ]; }
rc_nonzero() { [ "$RC" -ne 0 ]; }
out_has() { printf '%s\n' "$OUT" | grep -Eq -- "$1"; }
out_has_i() { printf '%s\n' "$OUT" | grep -Eiq -- "$1"; }
out_lacks() { ! printf '%s\n' "$OUT" | grep -Fq -- "$1"; }
out_lacks_re() { ! printf '%s\n' "$OUT" | grep -Eq -- "$1"; }
file_lacks() { [ -f "$1" ] && ! grep -Eq -- "$2" "$1"; }
called() { grep -Eq -- "$1" "$CALLS"; }
not_called() { ! grep -Eq -- "$1" "$CALLS"; }
calls_lack() { ! grep -Fq -- "$1" "$CALLS"; }
no_backend_called() { [ ! -s "$CALLS" ]; }
stdin_eq() {
  [ -f "$STDIN_CAPTURE" ] && [ "$(tr -d '\r' < "$STDIN_CAPTURE")" = "$1" ]
}

# Build an isolated directory of core POSIX tools so host binaries do not leak.
SYSBIN="$ROOT/sysbin"
mkdir -p "$SYSBIN"
for tool in awk basename bash cat chmod cp cut dirname env grep head \
  mkdir mktemp mv printf pwd rm sed sh stty tail tr wc which; do
  if p=$(command -v "$tool" 2>/dev/null); then
    ln -sf "$p" "$SYSBIN/$tool"
  fi
done

write_mock() {
  local name=$1 rc_var=$2
  cat > "$MOCKBIN/$name" <<EOF
#!/usr/bin/env bash
printf '%s %s\n' "$name" "\$*" >> "\$CALLS"
cat > "\$STDIN_CAPTURE"
exit "\${$rc_var:-0}"
EOF
  chmod +x "$MOCKBIN/$name"
}

fresh() {
  T=$(mktemp -d "$ROOT/case.XXXXXX")
  HOME_DIR="$T/home"
  MOCKBIN="$T/mockbin"
  CALLS="$T/calls.log"
  STDIN_CAPTURE="$T/stdin.capture"
  mkdir -p "$HOME_DIR" "$MOCKBIN"
  : > "$CALLS"
  rm -f "$STDIN_CAPTURE"
  write_mock docker MOCK_DOCKER_RC
  write_mock limactl MOCK_LIMACTL_RC
  write_mock ci-runners MOCK_CIRUNNERS_RC
  MOCK_DOCKER_RC=0
  MOCK_LIMACTL_RC=0
  MOCK_CIRUNNERS_RC=0
  OUT=""
  RC=0
}

LEGACY_SLUG="ci-""gate"
LEGACY_PREFIX="CI_""GATE"
LEGACY_REPO="docker-${LEGACY_SLUG}"
LEGACY_RE="${LEGACY_SLUG}|${LEGACY_PREFIX}|${LEGACY_REPO}"

run_unlock() {
  local input=$1
  shift
  OUT=$(
    printf '%s' "$input" | env -i \
      HOME="$HOME_DIR" \
      PATH="$MOCKBIN:$SYSBIN" \
      CALLS="$CALLS" \
      STDIN_CAPTURE="$STDIN_CAPTURE" \
      MOCK_DOCKER_RC="$MOCK_DOCKER_RC" \
      MOCK_LIMACTL_RC="$MOCK_LIMACTL_RC" \
      MOCK_CIRUNNERS_RC="$MOCK_CIRUNNERS_RC" \
      bash "$UNLOCKER" "$@" 2>&1
  )
  RC=$?
}

run_unlock_with_legacy_env() {
  local input=$1
  shift
  OUT=$(
    printf '%s' "$input" | env -i \
      HOME="$HOME_DIR" \
      PATH="$MOCKBIN:$SYSBIN" \
      CALLS="$CALLS" \
      STDIN_CAPTURE="$STDIN_CAPTURE" \
      MOCK_DOCKER_RC="$MOCK_DOCKER_RC" \
      MOCK_LIMACTL_RC="$MOCK_LIMACTL_RC" \
      MOCK_CIRUNNERS_RC="$MOCK_CIRUNNERS_RC" \
      "${LEGACY_PREFIX}_CONTAINER=legacy-container" \
      "${LEGACY_PREFIX}_LIMA_INSTANCE=legacy-vm" \
      "${LEGACY_PREFIX}_CONFIG_DIR=$T/legacy-config" \
      "${LEGACY_PREFIX}_STATE_DIR=$T/legacy-state" \
      bash "$UNLOCKER" "$@" 2>&1
  )
  RC=$?
}

# ==============================================================================
# 1. File existence, executability, syntax, and static secret-safety checks
# ==============================================================================
assert_check "unlocker file exists" test -f "$UNLOCKER"
assert_check "unlocker is executable" test -x "$UNLOCKER"
assert_check "unlocker passes bash -n" bash -n "$UNLOCKER"
assert_check "unlocker reads token silently via read -r -s or stty -echo" \
  grep -Eq -- '(read[[:space:]]+[^#]*(-r[[:space:]]+-s|-s[[:space:]]+-r|-rs|-sr)|stty[[:space:]]+-echo)' "$UNLOCKER"
assert_check "unlocker unsets token variable after piping" \
  grep -Eq -- '(^|[[:space:];])unset[[:space:]]+' "$UNLOCKER"
assert_check "unlocker contains zero legacy references" \
  file_lacks "$UNLOCKER" "$LEGACY_RE"

# ==============================================================================
# 2. Help output (-h and --help)
# ==============================================================================
fresh
run_unlock "" --help
assert_check "--help exits 0" rc_zero
assert_check "--help invokes no backend command" no_backend_called
for flag in --owner --container --lima --direct --wait --help; do
  assert_check "--help documents $flag" out_has "$flag"
done
assert_check "--help mentions ci-runners unlock" out_has 'ci-runners unlock'
assert_check "--help mentions default container ci-runners" out_has 'default: ci-runners'
assert_check "--help contains zero legacy references" out_lacks_re "$LEGACY_RE"

fresh
run_unlock "" -h
assert_check "-h exits 0" rc_zero
assert_check "-h invokes no backend command" no_backend_called

# ==============================================================================
# 3. Argument validation errors
# ==============================================================================
fresh
run_unlock "$TOKEN" --unknown-flag
assert_check "invalid flag exits non-zero" rc_nonzero
assert_check "invalid flag invokes no backend" no_backend_called

fresh
run_unlock "$TOKEN" --owner
assert_check "missing --owner value exits non-zero" rc_nonzero
assert_check "missing --owner value invokes no backend" no_backend_called

fresh
run_unlock "$TOKEN" --container
assert_check "missing --container value exits non-zero" rc_nonzero
assert_check "missing --container value invokes no backend" no_backend_called

fresh
run_unlock "$TOKEN" --lima
assert_check "missing --lima value exits non-zero" rc_nonzero
assert_check "missing --lima value invokes no backend" no_backend_called

fresh
run_unlock "$TOKEN" extra-positional
assert_check "unexpected positional arg exits non-zero" rc_nonzero
assert_check "unexpected positional arg invokes no backend" no_backend_called

fresh
run_unlock "$TOKEN" --direct --lima dev-vm
assert_check "conflicting --direct and --lima exits non-zero" rc_nonzero
assert_check "conflicting --direct and --lima invokes no backend" no_backend_called

# ==============================================================================
# 4. Default mode (docker exec) and RAM-only notice
# ==============================================================================
fresh
run_unlock "${TOKEN}"$'\n'
assert_check "default mode exits 0" rc_zero
assert_check "default mode calls docker exec -i ci-runners ci-runners unlock --stdin" \
  called '^docker exec -i ci-runners ci-runners unlock --stdin$'
assert_check "default mode does not call limactl" not_called '^limactl '
assert_check "default mode does not call direct ci-runners" not_called '^ci-runners '
assert_check "default mode pipes exact token on stdin" stdin_eq "$TOKEN"
assert_check "default mode never echoes token" out_lacks "$TOKEN"
assert_check "default mode never passes token in argv" calls_lack "$TOKEN"
assert_check "output mentions ci-runners" out_has 'ci-runners'
assert_check "output contains zero legacy references" out_lacks_re "$LEGACY_RE"
assert_check "output states PAT stays in RAM" out_has_i 'RAM'
assert_check "output mentions tmpfs" out_has_i 'tmpfs'
assert_check "output states PAT is never written to disk" \
  out_has_i '(never|not)[[:space:]]+(written|saved|stored|persisted).{0,20}disk'
assert_check "output states PAT is wiped on restart or reboot" \
  out_has_i '(wiped|cleared|lost|erased).{0,45}(restart|reboot)'

# Forward --container, --owner, --wait and preserve leading-hyphen token.
fresh
run_unlock "${HYPHEN_TOKEN}"$'\n' --container custom-runners --owner acme --wait
assert_check "default mode with options exits 0" rc_zero
assert_check "default mode forwards --container" \
  called '^docker exec -i custom-runners ci-runners unlock '
assert_check "default mode passes --stdin" called ' --stdin([[:space:]]|$)'
assert_check "default mode forwards --owner" called ' --owner[= ]acme([[:space:]]|$)'
assert_check "default mode forwards --wait" called ' --wait([[:space:]]|$)'
assert_check "default mode preserves leading-hyphen token" stdin_eq "$HYPHEN_TOKEN"
assert_check "leading-hyphen token is never echoed" out_lacks "$HYPHEN_TOKEN"
assert_check "leading-hyphen token is never in argv" calls_lack "$HYPHEN_TOKEN"

# Legacy env vars are ignored in default mode.
fresh
run_unlock_with_legacy_env "${TOKEN}"$'\n'
assert_check "legacy env vars run exits 0" rc_zero
assert_check "legacy env vars are ignored (uses ci-runners container)" \
  called '^docker exec -i ci-runners ci-runners unlock --stdin$'

# ==============================================================================
# 5. Lima mode (--lima <name>)
# ==============================================================================
fresh
run_unlock "${TOKEN}"$'\n' --lima ci-runners
assert_check "--lima mode exits 0" rc_zero
assert_check "--lima mode calls limactl shell with default container" \
  called '^limactl shell ci-runners (-- )?docker exec -i ci-runners ci-runners unlock --stdin$'
assert_check "--lima mode does not call host docker" not_called '^docker '
assert_check "--lima mode does not call direct ci-runners" not_called '^ci-runners '
assert_check "--lima mode pipes exact token on stdin" stdin_eq "$TOKEN"
assert_check "--lima mode never echoes token" out_lacks "$TOKEN"
assert_check "--lima mode never passes token in argv" calls_lack "$TOKEN"

fresh
run_unlock "${TOKEN}"$'\n' --lima ci-runners --container runners-2 --owner octocat --wait
assert_check "--lima mode with options exits 0" rc_zero
assert_check "--lima mode forwards --container" \
  called '^limactl shell ci-runners (-- )?docker exec -i runners-2 ci-runners unlock '
assert_check "--lima mode passes --stdin" called ' --stdin([[:space:]]|$)'
assert_check "--lima mode forwards --owner" called ' --owner[= ]octocat([[:space:]]|$)'
assert_check "--lima mode forwards --wait" called ' --wait([[:space:]]|$)'
assert_check "--lima mode with options pipes exact token" stdin_eq "$TOKEN"

# ==============================================================================
# 6. Direct mode (--direct)
# ==============================================================================
fresh
run_unlock "${TOKEN}"$'\n' --direct
assert_check "--direct mode exits 0" rc_zero
assert_check "--direct mode calls ci-runners unlock --stdin" \
  called '^ci-runners unlock --stdin$'
assert_check "--direct mode does not call docker" not_called '^docker '
assert_check "--direct mode does not call limactl" not_called '^limactl '
assert_check "--direct mode pipes exact token on stdin" stdin_eq "$TOKEN"
assert_check "--direct mode never echoes token" out_lacks "$TOKEN"
assert_check "--direct mode never passes token in argv" calls_lack "$TOKEN"

fresh
run_unlock "${TOKEN}"$'\n' --direct --owner octocat --wait
assert_check "--direct mode with options exits 0" rc_zero
assert_check "--direct mode calls ci-runners unlock" called '^ci-runners unlock '
assert_check "--direct mode passes --stdin" called ' --stdin([[:space:]]|$)'
assert_check "--direct mode forwards --owner" called ' --owner[= ]octocat([[:space:]]|$)'
assert_check "--direct mode forwards --wait" called ' --wait([[:space:]]|$)'
assert_check "--direct mode with options does not call docker" not_called '^docker '
assert_check "--direct mode with options does not call limactl" not_called '^limactl '
assert_check "--direct mode with options pipes exact token" stdin_eq "$TOKEN"

# ==============================================================================
# 7. Empty and whitespace-only token rejection
# ==============================================================================
fresh
run_unlock $'\n'
assert_check "empty token exits non-zero" rc_nonzero
assert_check "empty token invokes no backend" no_backend_called

fresh
run_unlock $'   \t  \n'
assert_check "whitespace-only token exits non-zero" rc_nonzero
assert_check "whitespace-only token invokes no backend" no_backend_called

# ==============================================================================
# 8. Backend exit code propagation
# ==============================================================================
fresh
MOCK_DOCKER_RC=42
run_unlock "${TOKEN}"$'\n'
assert_check "docker failure exit code propagates" rc_eq 42

fresh
MOCK_LIMACTL_RC=23
run_unlock "${TOKEN}"$'\n' --lima ci-runners
assert_check "limactl failure exit code propagates" rc_eq 23

fresh
MOCK_CIRUNNERS_RC=17
run_unlock "${TOKEN}"$'\n' --direct
assert_check "direct ci-runners failure exit code propagates" rc_eq 17

# ==============================================================================
# 9. Bind-mounted /run/ci-runners compatibility (preserves pat.d/ and secrets.d/)
# ==============================================================================
fresh
run_unlock "${TOKEN}"$'
'
assert_check "unlock notice does not claim container restart wipes RAM-only PAT"   out_lacks "wiped on container restart"
assert_check "unlock default mode still targets container stdin without touching secrets.d directly"   called '^docker exec -i ci-runners ci-runners unlock --stdin$'

printf '\npassed: %d, failed: %d\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
