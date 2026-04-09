#!/bin/bash
# Benchmark with a custom ACL policy file.
# Usage: ./scripts/run-custom.sh path/to/policy.hujson [nodes] [real-clients]
set -uo pipefail

if [ $# -lt 1 ]; then
    echo "Usage: $0 <policy.hujson> [nodes=500] [real-clients=0]" >&2
    exit 1
fi

POLICY="$1"
NODES="${2:-500}"
REAL="${3:-0}"

if [ ! -f "$POLICY" ]; then
    echo "Error: policy file not found: $POLICY" >&2
    exit 1
fi

cd "$(dirname "$0")/.."

rm -f results/*.db

echo "=== Custom ACL benchmark ==="
echo "  Policy:       $POLICY"
echo "  Nodes:        $NODES"
echo "  Real clients: $REAL"
echo ""

echo "=== Generating manifest from policy ==="
./builds/hsbench genpolicy -policy="$POLICY" -nodes="$NODES" -seed=42
RC=$?
if [ $RC -ne 0 ]; then
    echo "Policy generation failed (exit $RC). Check minimum node requirements above." >&2
    exit $RC
fi

echo ""
echo "=== Benchmarking headscale-base + commit-17 ==="
./builds/hsbench bench \
    -versions=all \
    -nodes="$NODES" \
    -real-clients="$REAL" \
    -concurrency="$NODES" \
    -base-port=19500

echo ""
echo "=== Compare ==="
./builds/hsbench compare

echo ""
echo "=== Report ==="
./builds/hsbench report

echo ""
cat results/report.md
