#!/bin/bash
# Run full benchmark: headscale-base vs commit-17
# 2000 nodes, 15000 ACL rules, 50 real clients
set -uo pipefail

cd "$(dirname "$0")/.."

rm -f results/*.db

LOG=/tmp/hsbench-full-run.log
echo "=== Full benchmark started $(date) ===" > "$LOG"

./builds/hsbench bench \
    -versions=all \
    -nodes=2000 \
    -real-clients=50 \
    -concurrency=2000 \
    -base-port=19500 \
    >> "$LOG" 2>&1

echo "" >> "$LOG"
echo "=== Running compare ===" >> "$LOG"
./builds/hsbench compare >> "$LOG" 2>&1

echo "=== Running report ===" >> "$LOG"
./builds/hsbench report >> "$LOG" 2>&1

echo "=== ALL DONE $(date) ===" >> "$LOG"
cat "$LOG"
