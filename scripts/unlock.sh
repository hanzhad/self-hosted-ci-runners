#!/usr/bin/env bash
# Prompt for a GitHub PAT silently and pipe it to ci-runners unlock via stdin.
set -eu

container="ci-runners"
owner=""
lima=""
direct=0
wait_flag=0
token=""

cleanup() {
  unset token
}
trap cleanup EXIT

usage() {
  cat <<'EOF'
Usage: unlock.sh [OPTIONS]

Prompt for a GitHub PAT silently and send it to ci-runners unlock over stdin.
ci-runners keeps the PAT in RAM (tmpfs), never on disk.

Options:
  --owner <owner>       Pass --owner <owner> to ci-runners unlock.
  --container <name>    Set the target container name (default: ci-runners).
  --lima <name>         Run docker exec inside the named Lima VM.
  --direct              Run ci-runners unlock directly without docker exec.
  --wait                Pass --wait to ci-runners unlock.
  -h, --help            Show this help message and exit.
EOF
}

die() {
  printf 'Error: %s\n' "$1" >&2
  exit 1
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    -h|--help)
      usage
      exit 0
      ;;
    --owner)
      [ "$#" -ge 2 ] && [ -n "$2" ] || die "--owner requires a value."
      owner=$2
      shift 2
      ;;
    --container)
      [ "$#" -ge 2 ] && [ -n "$2" ] || die "--container requires a value."
      container=$2
      shift 2
      ;;
    --lima)
      [ "$#" -ge 2 ] && [ -n "$2" ] || die "--lima requires a value."
      lima=$2
      shift 2
      ;;
    --direct)
      direct=1
      shift
      ;;
    --wait)
      wait_flag=1
      shift
      ;;
    -*)
      die "Unknown option: $1"
      ;;
    *)
      die "Unexpected argument: $1"
      ;;
  esac
done

if [ "$direct" -eq 1 ] && [ -n "$lima" ]; then
  die "Do not combine --direct with --lima."
fi

printf 'Notice: ci-runners stores your GitHub PAT only in RAM (tmpfs), never written to disk, and wiped on host reboot.\n' >&2
printf 'Enter GitHub PAT: ' >&2
IFS= read -r -s token || true
if [ -t 0 ]; then
  printf '\n' >&2
fi

# Strip surrounding whitespace without spawning a subprocess.
token="${token#"${token%%[![:space:]]*}"}"
token="${token%"${token##*[![:space:]]}"}"

if [ -z "$token" ]; then
  die "GitHub PAT is empty."
fi

unlock_args=(ci-runners unlock --stdin)
if [ -n "$owner" ]; then
  unlock_args+=(--owner "$owner")
fi
if [ "$wait_flag" -eq 1 ]; then
  unlock_args+=(--wait)
fi

if [ "$direct" -eq 1 ]; then
  cmd=("${unlock_args[@]}")
elif [ -n "$lima" ]; then
  cmd=(limactl shell "$lima" docker exec -i "$container" "${unlock_args[@]}")
else
  cmd=(docker exec -i "$container" "${unlock_args[@]}")
fi

rc=0
printf '%s' "$token" | "${cmd[@]}" || rc=$?
unset token
exit "$rc"
