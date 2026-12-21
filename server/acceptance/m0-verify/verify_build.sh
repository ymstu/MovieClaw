#!/usr/bin/env bash
# M0 build gate: gofmt / vet / test / native build + CGO_ENABLED=0 cross builds.
# Usage: verify_build.sh /path/to/MovieClaw [output_dir]
set -uo pipefail

REPO="${1:?usage: verify_build.sh <repo> [out_dir]}"
OUT="${2:-$(mktemp -d /tmp/m0-build-XXXXXX)}"
mkdir -p "$OUT"
SERVER="$REPO/server"
FAIL=0
step() { printf '\n== %s ==\n' "$*"; }
fail() { echo "FAIL: $*"; FAIL=1; }

if [ ! -d "$SERVER" ]; then echo "FAIL: missing $SERVER"; exit 1; fi
cd "$SERVER" || exit 1

step "toolchain"
go version || fail "go not available"
python3 --version 2>&1 | head -1

step "gofmt -l"
UNFMT="$(gofmt -l . 2>/dev/null | grep -v '^$' || true)"
if [ -n "$UNFMT" ]; then echo "$UNFMT"; fail "unformatted Go files"; else echo "ok: all gofmt clean"; fi

step "go vet ./..."
if go vet ./... ; then echo "ok: vet"; else fail "go vet failed"; fi

step "go test ./..."
LOG="$OUT/go-test.log"
if go test ./... 2>&1 | tee "$LOG"; then echo "ok: tests"; else fail "go test failed"; fi

step "native build"
if go build -o "$OUT/movieclaw-native" ./cmd/movieclaw ; then
  file "$OUT/movieclaw-native"
else
  fail "native build failed"
fi

step "cross build CGO_ENABLED=0 linux/amd64"
if CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$OUT/movieclaw-linux-amd64" ./cmd/movieclaw ; then
  file "$OUT/movieclaw-linux-amd64"
  if file "$OUT/movieclaw-linux-amd64" | grep -q 'statically linked'; then echo "ok: static amd64"; else echo "WARN: not reported statically linked"; fi
else
  fail "linux/amd64 static build failed (CGO_ENABLED=0)"
fi

step "cross build CGO_ENABLED=0 linux/arm64"
if CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o "$OUT/movieclaw-linux-arm64" ./cmd/movieclaw ; then
  file "$OUT/movieclaw-linux-arm64"
  if file "$OUT/movieclaw-linux-arm64" | grep -q 'statically linked'; then echo "ok: static arm64"; else echo "WARN: not reported statically linked"; fi
else
  fail "linux/arm64 static build failed (CGO_ENABLED=0)"
fi

step "dependency audit (direct require lines)"
grep -nE '^\s*(modernc\.org/sqlite|github\.com/mattn/go-sqlite3|github\.com/wazero|github\.com/go-webaeforest|golang\.org/x/crypto)' go.mod || true
if grep -q 'github.com/mattn/go-sqlite3' go.mod; then
  echo "NOTE: mattn/go-sqlite3 appears in go.mod; ensure it is not linked into default CGO_ENABLED=0 build (bench-only tag or separate module)."
fi

step "outputs"
ls -la "$OUT"
echo "OUT_DIR=$OUT"
if [ "$FAIL" -ne 0 ]; then echo "RESULT: FAIL"; exit 1; fi
echo "RESULT: PASS"
