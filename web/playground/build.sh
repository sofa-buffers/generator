#!/usr/bin/env bash
# Builds the playground into dist/: static files, ready for any web server.
# Needs Go and `npm ci`.
set -euo pipefail
cd "$(dirname "$0")"

rm -rf dist
mkdir -p dist

# The generator with only its TypeScript backend. Compressed here, so that the
# download is small on a server that does not compress .wasm files itself.
GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o dist/sofabgen.wasm ../../cmd/playground
gzip -9 -n dist/sofabgen.wasm
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" dist/

npx --no-install esbuild src/app.js src/worker.js --bundle --minify --format=esm \
    --target=es2022 --loader:.yaml=text --loader:.json=text --outdir=dist --log-level=warning
cp src/index.html src/style.css ../../assets/sofabuffers_icon.png dist/

ls -l dist
