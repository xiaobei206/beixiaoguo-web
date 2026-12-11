#!/bin/sh
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
ASSET_DIR="$ROOT/internal/webui/assets"
mkdir -p "$ASSET_DIR"

(
  cd "$ROOT"
  GOOS=js GOARCH=wasm go build -trimpath -o "$ASSET_DIR/cenc-range.wasm" ./cmd/cenc-wasm
)

GOROOT=$(go env GOROOT)
WASM_EXEC=""
for candidate in "$GOROOT/lib/wasm/wasm_exec.js" "$GOROOT/misc/wasm/wasm_exec.js"; do
  if [ -f "$candidate" ]; then
    WASM_EXEC="$candidate"
    break
  fi
done
if [ -z "$WASM_EXEC" ]; then
  echo "cannot find wasm_exec.js under GOROOT=$GOROOT" >&2
  exit 1
fi
cp "$WASM_EXEC" "$ASSET_DIR/wasm_exec.js"
echo "Route B assets built: cenc-range.wasm + wasm_exec.js"
