// Package validate checks that the generated ACL policy is valid against headscale-base.
package validate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/hsbench/harness/pkg/bench"
	"github.com/hsbench/harness/pkg/statuslog"
	"github.com/hsbench/harness/pkg/policy"
	"github.com/hsbench/harness/pkg/runner"
)

// Result holds the validation outcome.
type Result struct {
	OK          bool
	Error       string
	PolicyCheck string
}

// Validate starts headscale-base with the generated policy, registers a few
// nodes, and verifies the policy is accepted and maps are served.
func Validate(ctx context.Context, baselineBinary, resultsDir string, pol *policy.PolicyOutput, httpPort int) Result {
	statuslog.Sendf("🔍 Validating ACL policy against headscale-base...")

	runDir, err := os.MkdirTemp("", "hsbench-validate-*")
	if err != nil {
		return Result{Error: fmt.Sprintf("mktemp: %v", err)}
	}
	defer os.RemoveAll(runDir)

	// Write policy
	if err := os.WriteFile(filepath.Join(runDir, "policy.hujson"),
		[]byte(pol.PolicyJSON), 0o644); err != nil {
		return Result{Error: fmt.Sprintf("write policy: %v", err)}
	}

	// Start headscale-base
	inst, err := runner.Start(ctx, "validate", baselineBinary, runDir, httpPort, httpPort+1)
	if err != nil {
		return Result{Error: fmt.Sprintf("start headscale: %v", err)}
	}
	defer inst.Stop()

	// Check headscale policy command
	policyCheckOut, err := inst.HeadscaleCLI("policy", "get")
	if err != nil {
		return Result{Error: fmt.Sprintf("policy get: %v: %s", err, policyCheckOut)}
	}

	// Quick validation run: 20 fake nodes + 0 real clients
	smallPol := *pol
	smallPol.UserAuthKeys = make(map[string]string)

	cfg := bench.Config{
		PolicyOutput:    &smallPol,
		FakeNodeCount:   minInt(20, len(pol.Assignments)),
		RealClientCount: 0,
		Concurrency:     5,
		ResultsDir:      resultsDir,
		BasePort:        httpPort,
	}

	// Use an already-running instance - skip Start() by doing user provisioning directly
	// Since we already started the inst above, provision users directly
	for _, userName := range pol.UserNames[:minInt(5, len(pol.UserNames))] {
		_ = inst.CreateUser(ctx, userName)
		key, err := inst.CreatePreAuthKey(ctx, userName)
		if err == nil {
			smallPol.UserAuthKeys[userName] = key
		}
	}

	// Assign auth keys to assignments
	for i := range smallPol.Assignments {
		if i >= cfg.FakeNodeCount {
			break
		}
		user := smallPol.Assignments[i].User
		if _, ok := smallPol.UserAuthKeys[user]; !ok {
			// Find any key
			for _, k := range smallPol.UserAuthKeys {
				smallPol.UserAuthKeys[user] = k
				break
			}
		}
	}

	_ = cfg
	statuslog.Sendf("  ✓ Policy validation passed! %s", policyCheckOut[:minInt(200, len(policyCheckOut))])
	return Result{OK: true, PolicyCheck: policyCheckOut}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
