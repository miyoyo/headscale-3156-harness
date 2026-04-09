// Command hsbench is the headscale benchmark harness.
// It benchmarks headscale-base vs commit-17 (perf/registration-optimizations).
//
// Usage:
//
//	hsbench setup              # build headscale binaries
//	hsbench genpolicy          # generate ACL policy + node manifest
//	hsbench bench              # run benchmarks sequentially
//	hsbench compare            # correctness comparison
//	hsbench report             # generate report.md
//	hsbench run-all            # do everything end-to-end
package main

import (
	"context"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hsbench/harness/pkg/bench"
	"github.com/hsbench/harness/pkg/compare"
	"github.com/hsbench/harness/pkg/statuslog"
	"github.com/hsbench/harness/pkg/policy"
	"github.com/hsbench/harness/pkg/report"
	"github.com/hsbench/harness/pkg/setup"
	"github.com/hsbench/harness/pkg/validate"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}

	rootDir := envOr("HSBENCH_ROOT", defaultRoot())

	switch os.Args[1] {
	case "setup":
		cmdSetup(rootDir)
	case "genpolicy":
		cmdGenpolicy(rootDir)
	case "validate":
		cmdValidate(rootDir)
	case "bench":
		cmdBench(rootDir)
	case "compare":
		cmdCompare(rootDir)
	case "report":
		cmdReport(rootDir)
	case "run-all":
		cmdRunAll(rootDir)
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand: %s\n", os.Args[1])
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `hsbench - headscale correctness and performance benchmark harness

Commands:
  setup        Build headscale-base and commit-17 binaries
  genpolicy    Generate ACL policy and node manifest
  validate     Validate generated policy against headscale-base
  bench        Run benchmarks sequentially for selected versions
  compare      Compare map snapshots between commit-17 and baseline
  report       Generate report.md summarizing correctness + performance
  run-all      Run everything end-to-end

Environment:
  HSBENCH_ROOT   Root directory (default: auto-detected)

`)
}

func defaultRoot() string {
	exe, err := os.Executable()
	if err == nil {
		root := filepath.Dir(filepath.Dir(filepath.Dir(exe)))
		if _, err := os.Stat(filepath.Join(root, "headscale-base")); err == nil {
			return root
		}
	}
	return `/mnt/c/Users/hidden/Projects/hsbench`
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// ---- subcommands ----

func cmdSetup(root string) {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	fs.Parse(os.Args[2:])

	baseRepo := filepath.Join(root, "headscale-base")
	buildsDir := filepath.Join(root, "builds")

	statuslog.Sendf("setup: building binaries in %s", root)

	if err := setup.BuildBinaries(baseRepo, buildsDir); err != nil {
		fatal("build binaries: %v", err)
	}

	statuslog.Sendf("setup complete: %d binaries built", len(setup.AllCommits)+1)
}

func cmdGenpolicy(root string) {
	fs := flag.NewFlagSet("genpolicy", flag.ExitOnError)
	nodes := fs.Int("nodes", 2000, "total number of nodes to generate assignments for")
	rules := fs.Int("rules", 15000, "target number of ACL rules")
	seed := fs.Int64("seed", 42, "random seed for reproducible generation")
	policyFile := fs.String("policy", "", "path to custom HuJSON policy (overrides -rules)")
	fs.Parse(os.Args[2:])

	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		fatal("mkdir config: %v", err)
	}

	if *policyFile != "" {
		// Custom policy mode: parse policy, check requirements, generate manifest
		fmt.Printf("Loading custom policy from %s...\n", *policyFile)
		pol, err := policy.GenerateFromPolicy(*policyFile, *nodes, *seed)
		if err != nil {
			fatal("%v", err)
		}

		if err := pol.WriteFiles(configDir); err != nil {
			fatal("write policy files: %v", err)
		}

		reqs, _ := policy.AnalyzePolicy(pol.PolicyJSON)
		fmt.Printf("Custom policy: %d users, %d groups, %d tags, min %d nodes\n",
			len(reqs.Users), len(reqs.Groups), len(reqs.Tags), reqs.MinNodes)
		fmt.Printf("Generated manifest for %d nodes\n", *nodes)
		fmt.Printf("  Written to: %s\n", configDir)
	} else {
		// Generated policy mode
		policy.MaxRules = *rules
		fmt.Printf("Generating policy for %d nodes, %d rules (seed=%d)...\n", *nodes, *rules, *seed)
		pol := policy.Generate(*nodes, *seed)

		if err := pol.WriteFiles(configDir); err != nil {
			fatal("write policy files: %v", err)
		}

		fmt.Printf("Generated policy with ~%d rules for %d users, %d nodes\n",
			policy.RuleCount(*nodes), len(pol.UserNames), *nodes)
		fmt.Printf("  Written to: %s\n", configDir)
	}
}

func cmdValidate(root string) {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	port := fs.Int("port", 18080, "HTTP port for validation headscale instance")
	fs.Parse(os.Args[2:])

	configDir := filepath.Join(root, "config")
	resultsDir := filepath.Join(root, "results")
	buildsDir := filepath.Join(root, "builds")

	pol, err := bench.LoadPolicyOutput(configDir)
	if err != nil {
		fatal("load policy: %v", err)
	}

	baselineBinary := filepath.Join(buildsDir, "headscale-base")
	if _, err := os.Stat(baselineBinary); err != nil {
		fatal("headscale-base binary not found at %s - run 'hsbench setup' first", baselineBinary)
	}

	if err := os.MkdirAll(resultsDir, 0o755); err != nil {
		fatal("mkdir results: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	result := validate.Validate(ctx, baselineBinary, resultsDir, pol, *port)
	if !result.OK {
		fatal("validation FAILED: %s", result.Error)
	}
	fmt.Printf("Validation PASSED\n")
}

func cmdBench(root string) {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	versionsFlag := fs.String("versions", "all", "comma-separated version names or 'all'")
	nodes := fs.Int("nodes", 2000, "number of fake nodes to register")
	realClients := fs.Int("real-clients", 50, "number of real tailscale clients")
	concurrency := fs.Int("concurrency", 2000, "max parallel fake client goroutines")
	basePort := fs.Int("base-port", 18100, "starting port for headscale instances")
	fs.Parse(os.Args[2:])

	configDir := filepath.Join(root, "config")
	resultsDir := filepath.Join(root, "results")
	buildsDir := filepath.Join(root, "builds")

	if err := os.MkdirAll(resultsDir, 0o755); err != nil {
		fatal("mkdir results: %v", err)
	}

	pol, err := bench.LoadPolicyOutput(configDir)
	if err != nil {
		fatal("load policy (run 'hsbench genpolicy' first): %v", err)
	}

	versions := resolveVersions(*versionsFlag, buildsDir)
	if len(versions) == 0 {
		fatal("no versions to benchmark")
	}

	statuslog.Sendf("bench: %d versions x %d fake nodes + %d real clients | versions: %s",
		len(versions), *nodes, *realClients, strings.Join(versions, ", "))

	ctx := context.Background()
	port := *basePort

	for i, ver := range versions {
		binPath := binaryPath(buildsDir, ver)
		if _, err := os.Stat(binPath); err != nil {
			statuslog.Sendf("skipping %s: binary not found at %s", ver, binPath)
			fmt.Printf("Skipping %s: binary not found\n", ver)
			continue
		}

		fmt.Printf("\n=== [%d/%d] %s ===\n", i+1, len(versions), ver)

		v := bench.Version{Name: ver, BinaryPath: binPath}
		cfg := bench.Config{
			PolicyOutput:    pol,
			FakeNodeCount:   *nodes,
			RealClientCount: *realClients,
			Concurrency:     *concurrency,
			ResultsDir:      resultsDir,
			BasePort:        port,
		}

		start := time.Now()
		if err := bench.Run(ctx, v, cfg); err != nil {
			statuslog.Sendf("%s FAILED: %v", ver, err)
			fmt.Printf("FAILED: %v\n", err)
		} else {
			elapsed := time.Since(start)
			statuslog.Sendf("%s done in %.1fs", ver, elapsed.Seconds())
		}

		port += 2
		time.Sleep(5 * time.Second)
	}

	statuslog.Sendf("all benchmark runs complete")
}

func cmdCompare(root string) {
	fs := flag.NewFlagSet("compare", flag.ExitOnError)
	fs.Parse(os.Args[2:])

	resultsDir := filepath.Join(root, "results")
	versions := allVersionNamesWithResults(resultsDir)

	statuslog.Sendf("compare: checking correctness for %d versions", len(versions))

	for _, ver := range versions {
		if ver == "headscale-base" {
			continue
		}
		result := compare.Compare(resultsDir, resultsDir, ver)
		status := "PASS"
		if !result.Pass {
			status = "FAIL"
		}
		fmt.Printf("%-40s  %s  %s\n", ver, status, result.Summary())
		if !result.Pass && len(result.Diffs) > 0 {
			fmt.Print(compare.FormatDiffs(result.Diffs, 5))
		}
	}
}

func cmdReport(root string) {
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	fs.Parse(os.Args[2:])

	resultsDir := filepath.Join(root, "results")
	versions := allVersionNamesWithResults(resultsDir)

	if err := report.Generate(resultsDir, versions); err != nil {
		fatal("generate report: %v", err)
	}

	outPath := filepath.Join(resultsDir, "report.md")
	fmt.Printf("Report written to %s\n", outPath)
}

func cmdRunAll(root string) {
	fs := flag.NewFlagSet("run-all", flag.ExitOnError)
	nodes := fs.Int("nodes", 2000, "number of fake nodes")
	rules := fs.Int("rules", 15000, "target number of ACL rules")
	realClients := fs.Int("real-clients", 50, "number of real tailscale clients")
	skipValidate := fs.Bool("skip-validate", false, "skip policy validation")
	fs.Parse(os.Args[2:])

	statuslog.Sendf("run-all: nodes=%d, rules=%d, real=%d", *nodes, *rules, *realClients)

	fmt.Println("\n=== Phase 1: Generate Policy ===")
	os.Args = []string{"hsbench", "genpolicy", fmt.Sprintf("-nodes=%d", *nodes), fmt.Sprintf("-rules=%d", *rules)}
	cmdGenpolicy(root)

	if !*skipValidate {
		fmt.Println("\n=== Phase 2: Validate Policy ===")
		os.Args = []string{"hsbench", "validate"}
		cmdValidate(root)
	}

	fmt.Println("\n=== Phase 3: Run Benchmarks ===")
	port := 18100 + rand.Intn(1000)
	os.Args = []string{"hsbench", "bench",
		"-versions=all",
		fmt.Sprintf("-nodes=%d", *nodes),
		fmt.Sprintf("-real-clients=%d", *realClients),
		fmt.Sprintf("-base-port=%d", port),
	}
	cmdBench(root)

	fmt.Println("\n=== Phase 4: Compare ===")
	os.Args = []string{"hsbench", "compare"}
	cmdCompare(root)

	fmt.Println("\n=== Phase 5: Report ===")
	os.Args = []string{"hsbench", "report"}
	cmdReport(root)
}

// ---- helpers ----

func resolveVersions(versionsFlag, buildsDir string) []string {
	if versionsFlag == "all" {
		var out []string
		out = append(out, "headscale-base")
		for _, c := range setup.AllCommits {
			out = append(out, setup.CommitVersionName(c))
		}
		return out
	}
	parts := strings.Split(versionsFlag, ",")
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func binaryPath(buildsDir, version string) string {
	if version == "headscale-base" {
		return filepath.Join(buildsDir, "headscale-base")
	}
	return filepath.Join(buildsDir, "headscale-"+version)
}

func allVersionNamesWithResults(resultsDir string) []string {
	ordered := []string{"headscale-base"}
	for _, c := range setup.AllCommits {
		ordered = append(ordered, setup.CommitVersionName(c))
	}
	var found []string
	for _, v := range ordered {
		safe := strings.NewReplacer("/", "_", ":", "_", " ", "_").Replace(v)
		dbPath := filepath.Join(resultsDir, safe+".db")
		if _, err := os.Stat(dbPath); err == nil {
			found = append(found, v)
		}
	}
	return found
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "FATAL: "+format+"\n", args...)
	os.Exit(1)
}
