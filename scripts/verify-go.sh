#!/usr/bin/env bash
# Run Go tests, vet, static Linux/Windows builds, and alpine:3.24 smoke check
# in a unique temporary directory with guaranteed exit/signal cleanup.
set -euo pipefail

WORK_DIR=$(mktemp -d "${TMPDIR:-/tmp}/ci-runners-verify.XXXXXX")
cleanup() {
  rm -rf "${WORK_DIR:-}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

OUT_DIR="$WORK_DIR/out"
mkdir -p "$OUT_DIR"

go test -race ./...
go vet ./...

GOOS=linux CGO_ENABLED=0 go build -o "$OUT_DIR/ci-runners" ./cmd/ci-runners
GOOS=windows CGO_ENABLED=0 go build -o "$OUT_DIR/ci-runners.exe" ./cmd/ci-runners

docker run --rm -v "$OUT_DIR:/dist:ro" alpine:3.24 /dist/ci-runners --version
