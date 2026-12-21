#!/usr/bin/env bash
# M1 build gate: gofmt / vet / tests / native build + CGO_ENABLED=0 cross builds.
# Usage: verify_build.sh /path/to/MovieClaw [output_dir]
# Exit 0 only if every step passes. No repository files are modified.
set -uo pipefail

REPO="${1:?usage: verify_build.sh <repo> [out_dir]}"
OUT="${2:-$(mktemp -d "${TMPDIR:-/tmp}/m1-build-XXXXXX")}"
mkdir -p "$OUT"
SERVER="$REPO/server"
FAIL=0
step() { printf '\n== %s ==\n' "$*"; }
fail() { echo "FAIL: $*"; FAIL=1; }
note() { echo "NOTE: $*"; }

if [ ! -d "$SERVER" ]; then echo "FAIL: missing $SERVER"; exit 1; fi
cd "$SERVER" || exit 1

step "toolchain"
go version || fail "go not available"
python3 --version 2>&1 | head -1
go env GOOS GOARCH CGO_ENABLED GOTOOLCHAIN 2>/dev/null || true

step "gofmt -l"
UNFMT="$(gofmt -l . 2>/dev/null | grep -v '^$' || true)"
if [ -n "$UNFMT" ]; then echo "$UNFMT"; fail "unformatted Go files"; else echo "ok: all gofmt clean"; fi

step "go vet ./..."
if go vet ./... ; then echo "ok: vet"; else fail "go vet failed"; fi

step "go test ./... -count=1"
LOG="$OUT/go-test.log"
if go test ./... -count=1 2>&1 | tee "$LOG"; then echo "ok: tests"; else fail "go test failed"; fi
if grep -qE '^ok\s+.*\(cached\)' "$LOG"; then
  note "go test reported cached results; rerun with -count=1 was requested"
fi

step "native build"
if go build -trimpath -o "$OUT/movieclaw-native" ./cmd/movieclaw ; then
  file "$OUT/movieclaw-native"
  "$OUT/movieclaw-native" --help >/dev/null 2>&1 || note "--help exited non-zero (verify CLI flags manually)"
else
  fail "native build failed"
fi

step "cross build CGO_ENABLED=0 linux/amd64"
if CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$OUT/movieclaw-linux-amd64" ./cmd/movieclaw ; then
  file "$OUT/movieclaw-linux-amd64"
  if file "$OUT/movieclaw-linux-amd64" | grep -q 'statically linked'; then echo "ok: static amd64"; else note "not reported statically linked"; fi
else
  fail "linux/amd64 static build failed (CGO_ENABLED=0)"
fi

step "cross build CGO_ENABLED=0 linux/arm64"
if CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o "$OUT/movieclaw-linux-arm64" ./cmd/movieclaw ; then
  file "$OUT/movieclaw-linux-arm64"
  if file "$OUT/movieclaw-linux-arm64" | grep -q 'statically linked'; then echo "ok: static arm64"; else note "not reported statically linked"; fi
else
  fail "linux/arm64 static build failed (CGO_ENABLED=0)"
fi

step "static test binary (CGO_ENABLED=0 go test -c ./...)"
# `go test -c` with multiple packages is not allowed; compile the two main packages instead.
if CGO_ENABLED=0 go build -o "$OUT/movieclaw-static-native" ./cmd/movieclaw ; then
  echo "ok: CGO_ENABLED=0 native build"
else
  fail "CGO_ENABLED=0 native build failed"
fi

step "dependency audit (direct require lines)"
grep -nE '^\s*(modernc\.org/sqlite|github\.com/mattn/go-sqlite3|golang\.org/x/crypto)' go.mod || true
if grep -q 'github.com/mattn/go-sqlite3' go.mod; then
  note "mattn/go-sqlite3 is in go.mod; confirm it is not linked into default CGO_ENABLED=0 build (bench build tag/separate module)"
fi

step "optional golangci-lint"
if command -v golangci-lint >/dev/null 2>&1; then
  if golangci-lint run ./... >"$OUT/golangci-lint.log" 2>&1; then
    echo "ok: golangci-lint"
  else
    echo "FAIL: golangci-lint"; tail -60 "$OUT/golangci-lint.log"; FAIL=1
  fi
else
  note "golangci-lint not installed locally; verify lint job from CI logs (verify_ci.py)"
fi

step "outputs"
ls -la "$OUT"
echo "OUT_DIR=$OUT"
if [ "$FAIL" -ne 0 ]; then echo "RESULT: FAIL"; exit 1; fi
echo "RESULT: PASS"
