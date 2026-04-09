# hsbench

Benchmark harness comparing headscale-base (main) vs commit-17 (perf/registration-optimizations).

Registers fake nodes via the Noise protocol, connects real tailscale clients, captures MapResponse snapshots, and compares correctness + performance.

## Quick start

```bash
# Build binaries (needs Go 1.26+ on the host)
cd harness && GOOS=linux GOARCH=amd64 go build -o ../builds/hsbench ./cmd/hsbench/

# Generate policy + run short benchmark (500 nodes, 5000 rules)
./scripts/run-short.sh

# Full benchmark (2000 nodes, 15000 rules, 50 real clients)
./scripts/run-full.sh

# Benchmark with your own ACL policy
./scripts/run-custom.sh path/to/your-policy.hujson 1000 50
```

## Scripts

| Script | Description |
|--------|-------------|
| `run-short.sh` | 500 nodes, 5000 generated rules, no real clients |
| `run-full.sh` | 2000 nodes, 15000 rules, 50 real tailscale clients |
| `run-custom.sh <policy> [nodes] [real-clients]` | Benchmark with a custom HuJSON ACL policy |

### run-custom.sh

Runs the full benchmark pipeline using your own ACL policy file:

```bash
./scripts/run-custom.sh my-policy.hujson         # 500 nodes, 0 real clients
./scripts/run-custom.sh my-policy.hujson 1000     # 1000 nodes
./scripts/run-custom.sh my-policy.hujson 1000 50  # 1000 nodes + 50 real clients
```

The harness parses the policy, determines the minimum users/groups/tags/nodes required, generates a matching node manifest, and errors if `-nodes` is below the minimum. For example, a policy with 20 users and 8 tags needs at least 28 nodes.

## Commands

```
hsbench genpolicy  [-nodes N] [-rules R] [-seed S] [-policy path/to/custom.hujson]
hsbench bench      [-versions all|headscale-base,commit-17] [-nodes N] [-real-clients M] [-concurrency C]
hsbench compare
hsbench report
hsbench run-all    [-nodes N] [-rules R] [-real-clients M]
```

## Results

- `results/headscale-base.db` — SQLite with registrations, map snapshots, metrics
- `results/commit-17.db` — same for the optimized version
- `results/report.md` — performance + correctness summary
