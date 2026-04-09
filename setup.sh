#!/bin/bash
# setup.sh — clone headscale and build all binaries
set -euo pipefail

cd "$(dirname "$0")"
ROOT="$(pwd)"

# 1. Clone headscale if not already present
if [ ! -d headscale-base/.git ]; then
    echo "=== Cloning headscale ==="
    git clone https://github.com/miyoyo/headscale headscale-base
else
    echo "=== headscale-base already present, skipping clone ==="
fi

# 2. Build hsbench harness binary
echo "=== Building hsbench ==="
cd "$ROOT/harness"
GOOS=linux GOARCH=amd64 go build -o ../builds/hsbench ./cmd/hsbench/
cd "$ROOT"
echo "    -> builds/hsbench"

# 3. Build headscale binaries (base + commit-17)
echo "=== Building headscale binaries ==="
./builds/hsbench setup

echo ""
echo "All done. Next steps:"
echo "  ./builds/hsbench genpolicy -nodes 2000 -rules 15000"
echo "  ./scripts/run-full.sh"
