#!/bin/bash
# Short benchmark: 500 nodes, 5000 rules, base vs commit-17, no real clients
set -uo pipefail

cd "$(dirname "$0")/.."

rm -f results/*.db

echo "=== Generating policy (500 nodes, 5000 rules) ==="
./builds/hsbench genpolicy -nodes=500 -rules=5000 -seed=42

echo ""
echo "=== Benchmarking headscale-base + commit-17 ==="
./builds/hsbench bench \
    -versions=all \
    -nodes=500 \
    -real-clients=0 \
    -concurrency=500 \
    -base-port=19500

echo ""
echo "=== Compare ==="
./builds/hsbench compare

echo ""
echo "=== Report ==="
./builds/hsbench report

echo ""
cat results/report.md
