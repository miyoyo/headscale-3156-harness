// Package bench orchestrates a full benchmark run for one headscale version.
package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hsbench/harness/pkg/statuslog"
	"github.com/hsbench/harness/pkg/lifecycle"
	"github.com/hsbench/harness/pkg/noiseclient"
	"github.com/hsbench/harness/pkg/policy"
	"github.com/hsbench/harness/pkg/realclient"
	"github.com/hsbench/harness/pkg/results"
	"github.com/hsbench/harness/pkg/runner"
)

// Version describes one headscale build to benchmark.
type Version struct {
	Name       string // e.g. "headscale-base" or "commit-01-0ed50e2a"
	BinaryPath string // path to linux/amd64 binary
}

// Config controls a benchmark run.
type Config struct {
	PolicyOutput  *policy.PolicyOutput
	FakeNodeCount int
	RealClientCount int
	Concurrency   int // max goroutines for fake clients
	ResultsDir    string
	BasePort      int // headscale HTTP port; metrics = BasePort+1
}

// Run executes a full benchmark for one version and stores results.
// It is NOT safe to call concurrently.
func Run(ctx context.Context, ver Version, cfg Config) error {
	statuslog.Sendf("▶ **%s** benchmark starting (%d fake + %d real nodes)",
		ver.Name, cfg.FakeNodeCount, cfg.RealClientCount)

	// Per-run config dir
	runDir, err := os.MkdirTemp("", "hsbench-run-*")
	if err != nil {
		return fmt.Errorf("mktemp rundir: %w", err)
	}
	defer os.RemoveAll(runDir)

	// Write policy files into runDir
	if err := os.WriteFile(filepath.Join(runDir, "policy.hujson"),
		[]byte(cfg.PolicyOutput.PolicyJSON), 0o644); err != nil {
		return err
	}

	// Open results DB
	db, err := results.OpenForVersion(cfg.ResultsDir, ver.Name)
	if err != nil {
		return fmt.Errorf("open results db: %w", err)
	}
	defer db.Close()

	ruleCount := policy.RuleCount(cfg.FakeNodeCount)
	if err := db.StartRun(cfg.FakeNodeCount, ruleCount, cfg.RealClientCount); err != nil {
		return err
	}

	// Start headscale container
	httpPort := cfg.BasePort
	metricsPort := cfg.BasePort + 1
	inst, err := runner.Start(ctx, ver.Name, ver.BinaryPath, runDir, httpPort, metricsPort)
	if err != nil {
		return fmt.Errorf("start headscale: %w", err)
	}
	defer inst.Stop()

	fmt.Printf("  [diag] headscale started, container=%s alive=%v\n", inst.Container, inst.IsAlive())
	statuslog.Sendf("  ✓ headscale started on port %d", httpPort)

	// Compute only the users needed for the actual FakeNodeCount
	neededUsers := computeNeededUsers(cfg.PolicyOutput.Assignments, cfg.FakeNodeCount)
	statuslog.Sendf("  Creating %d users + auth keys (for %d nodes)...", len(neededUsers), cfg.FakeNodeCount)

	// Provision into a scoped copy so we don't mutate the shared PolicyOutput.UserNames
	scopedPol := *cfg.PolicyOutput
	scopedPol.UserNames = neededUsers
	scopedPol.UserAuthKeys = make(map[string]string)
	if err := provisionUsers(ctx, inst, &scopedPol); err != nil {
		return fmt.Errorf("provision users: %w", err)
	}
	// Copy keys back into cfg.PolicyOutput so buildFakeConfigs and lifecycle can use them
	for user, key := range scopedPol.UserAuthKeys {
		cfg.PolicyOutput.UserAuthKeys[user] = key
	}
	fmt.Printf("  [diag] after provision: alive=%v\n", inst.IsAlive())
	statuslog.Sendf("  ✓ %d users + keys ready", len(neededUsers))

	// Create tagged pre-auth keys for each unique tag combination used by fake nodes
	tagAuthKeys, err := provisionTaggedKeys(ctx, inst, cfg, neededUsers[0])
	if err != nil {
		return fmt.Errorf("provision tagged keys: %w", err)
	}
	statuslog.Sendf("  ✓ %d unique tag-set keys provisioned", len(tagAuthKeys))

	serverURL := inst.GetServerURL()

	// Pre-flight: verify headscale is reachable and Noise key is served
	if err := verifyHeadscaleReachable(serverURL); err != nil {
		return fmt.Errorf("headscale not reachable before fake registration: %w", err)
	}
	fmt.Printf("  [diag] headscale preflight OK: %s/key reachable\n", serverURL)

	// Phase A: Register all fake clients (skip map to avoid overwhelming headscale
	// with N concurrent streaming sessions).
	statuslog.Sendf("  Registering %d fake nodes (concurrency %d)...", cfg.FakeNodeCount, cfg.Concurrency)
	t0 := time.Now()
	fakeConfigs := buildFakeConfigs(cfg, serverURL, tagAuthKeys)
	// Mark all configs as SkipMap for the registration phase
	for i := range fakeConfigs {
		fakeConfigs[i].SkipMap = true
	}
	pool := &noiseclient.Pool{
		Concurrency: cfg.Concurrency,
		ServerURL:   serverURL,
	}
	regCtx, regCancel := context.WithTimeout(ctx, 4*time.Hour)
	fakeResults := pool.RunAll(regCtx, fakeConfigs)
	regCancel()
	fakeElapsed := time.Since(t0)

	// Print first few node errors for diagnosis
	errCount := 0
	for _, res := range fakeResults {
		if !res.Success && res.Err != "" && errCount < 5 {
			fmt.Printf("  [diag] node %d error: %s\n", res.NodeIndex, res.Err)
			errCount++
		}
	}

	// Save registration results
	var successCount int64
	for _, res := range fakeResults {
		if res.Success {
			atomic.AddInt64(&successCount, 1)
		}
		regRes := results.RegistrationResult{
			NodeIndex:  res.NodeIndex,
			MachineKey: res.MachineKey,
			NodeKey:    res.NodeKey,
			UserName:   fakeConfigs[res.NodeIndex].UserName,
			Tags:       fakeConfigs[res.NodeIndex].Tags,
			RegisterMs: res.RegisterMs,
			Success:    res.Success,
			ErrorMsg:   res.Err,
		}
		_ = db.SaveRegistration(regRes)
	}

	statuslog.Sendf("  ✓ Fake nodes: %d/%d registered in %.1fs",
		successCount, cfg.FakeNodeCount, fakeElapsed.Seconds())
	fmt.Printf("  [diag] fake registrations done (elapsed=%.1fs, success=%d/%d), checking container...\n",
		fakeElapsed.Seconds(), successCount, cfg.FakeNodeCount)

	// Wait for peer propagation to stabilize before capturing map snapshots.
	// Without this delay, the last few registered nodes may not have propagated
	// to all peer maps yet, causing spurious peer count diffs between versions.
	fmt.Printf("  Waiting 5s for peer propagation to stabilize...\n")
	time.Sleep(5 * time.Second)

	// Phase B: Fetch map snapshots from a sample of nodes (5 nodes, concurrency 1)
	// to capture MapResponse without overloading headscale with streaming sessions.
	if inst.IsAlive() {
		mapSampleSize := 5
		if mapSampleSize > cfg.FakeNodeCount {
			mapSampleSize = cfg.FakeNodeCount
		}
		fmt.Printf("  Fetching map snapshots from %d sample nodes...\n", mapSampleSize)
		var mapConfigs []noiseclient.Config
		for i := 0; i < mapSampleSize; i++ {
			c := fakeConfigs[i]
			c.SkipMap = false
			mapConfigs = append(mapConfigs, c)
		}
		mapPool := &noiseclient.Pool{
			Concurrency: 1,
			ServerURL:   serverURL,
		}
		mapCtx, mapCancel := context.WithTimeout(ctx, 5*time.Minute)
		mapResults := mapPool.RunAll(mapCtx, mapConfigs)
		mapCancel()
		for _, res := range mapResults {
			if res.MapResp != nil {
				mapJSON, _ := json.Marshal(res.MapResp)
				snap := results.MapSnapshot{
					NodeIndex:       res.NodeIndex,
					ClientType:      "fake",
					PeerCount:       len(res.MapResp.Peers),
					FilterRuleCount: len(res.MapResp.PacketFilter),
					MapResponseJSON: string(mapJSON),
				}
				_ = db.SaveMapSnapshot(snap)
			}
			if res.MapMs > 0 {
				// Update registration record with map timing
				_ = db.SaveRegistration(results.RegistrationResult{
					NodeIndex:  res.NodeIndex,
					MapMs:      res.MapMs,
					Success:    true,
				})
			}
		}
		mapSuccess := 0
		for _, r := range mapResults {
			if r.MapResp != nil {
				mapSuccess++
			}
		}
		fmt.Printf("  [diag] map snapshots: %d/%d captured\n", mapSuccess, mapSampleSize)
	}

	// Sanity check: container still alive
	psOut, _ := runner.Podman("ps", "-a", "--format", "{{.Names}}\t{{.Status}}")
	fmt.Printf("  [diag] podman ps -a: %q\n", psOut)
	fmt.Printf("  [diag] IsAlive=%v Status=%s\n", inst.IsAlive(), inst.ContainerStatus())
	if !inst.IsAlive() {
		status := inst.ContainerStatus()
		logs := inst.ContainerLogs(100)
		statuslog.Sendf("  ✗ headscale container died after fake registrations!\nStatus: %s\nLast logs:\n```\n%s\n```", status, logs)
		return fmt.Errorf("headscale died after fake registrations.\nStatus: %s\nLogs:\n%s\npodman ps:\n%s", status, logs, psOut)
	}

	// Start real tailscale clients (if any)
	if cfg.RealClientCount > 0 {
		fmt.Printf("  Starting %d real tailscale clients...\n", cfg.RealClientCount)
		statuslog.Sendf("  Starting %d real tailscale clients...", cfg.RealClientCount)

		// Get auth key for real clients (use first available)
		var realAuthKey string
		for _, key := range cfg.PolicyOutput.UserAuthKeys {
			realAuthKey = key
			break
		}

		mgr := realclient.NewManager(inst.Network, inst.Container, realAuthKey, cfg.RealClientCount)
		if err := mgr.StartAll(ctx, inst.GetContainerServerURL()); err != nil {
			fmt.Printf("  ⚠ Some real clients failed: %v\n", err)
			statuslog.Sendf("  ⚠ Some real clients failed: %v", err)
		} else {
			fmt.Printf("  ✓ %d real clients connected\n", cfg.RealClientCount)
			statuslog.Sendf("  ✓ %d real clients connected", cfg.RealClientCount)
			// Collect netmaps
			mgr.CollectNetmaps(ctx)
			for _, c := range mgr.Clients() {
				if c == nil || c.NetmapJSON == "" {
					continue
				}
				snap := results.MapSnapshot{
					NodeIndex:       -c.Index - 1, // negative to distinguish from fake
					NodeID:          c.TailscaleIP,
					ClientType:      "real",
					NetmapJSON:      c.NetmapJSON,
				}
				_ = db.SaveMapSnapshot(snap)
			}
		}
		defer mgr.StopAll()
	}

	// Check container still alive before lifecycle tests
	if !inst.IsAlive() {
		status := inst.ContainerStatus()
		logs := inst.ContainerLogs(100)
		statuslog.Sendf("  ✗ headscale container died before lifecycle tests!\nStatus: %s\nLast logs:\n```\n%s\n```", status, logs)
		return fmt.Errorf("headscale died before lifecycle tests.\nStatus: %s\nLogs:\n%s", status, logs)
	}

	// Run lifecycle tests (logout, rejoin, expiry, ephemeral, kick, propagation)
	statuslog.Sendf("  Running lifecycle tests...")
	var lifecycleAuthKey string
	for _, k := range cfg.PolicyOutput.UserAuthKeys {
		lifecycleAuthKey = k
		break
	}
	lifecycleResults := lifecycle.Suite(ctx, inst, lifecycleAuthKey)
	lifePasses, lifeFails := 0, 0
	for _, lr := range lifecycleResults {
		if lr.Pass {
			lifePasses++
		} else {
			lifeFails++
		}
		_ = db.SaveMetric("lifecycle_test_"+lr.Name, fmt.Sprintf(`{"pass":%v}`, lr.Pass), boolToFloat(lr.Pass))
	}
	statuslog.Sendf("  lifecycle: %d passed, %d failed", lifePasses, lifeFails)

	// Capture and save internal state snapshot
	internalState := lifecycle.CaptureInternalState(ctx, inst)
	_ = db.SaveMetric("internal_node_count", "", float64(internalState.NodeCount))
	// Save full state for comparison
	_ = db.SaveMapSnapshot(results.MapSnapshot{
		NodeIndex:  -9999,
		ClientType: "internal-state",
		NetmapJSON: internalState.NodesJSON,
	})

	// Collect Prometheus metrics
	metrics, err := inst.CollectMetrics()
	if err == nil {
		for name, val := range metrics {
			_ = db.SaveMetric(name, "", val)
		}
	}

	if err := db.FinishRun(); err != nil {
		return err
	}

	stats, _ := db.GetStats()
	statuslog.Sendf("  📊 reg p50=%dms p95=%dms p99=%dms | map p50=%dms | total=%.1fs | lifecycle %d/%d passed",
		stats.RegP50, stats.RegP95, stats.RegP99, stats.MapP50, stats.TotalSec,
		lifePasses, lifePasses+lifeFails)

	return nil
}

func boolToFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// provisionUsers creates all users and pre-auth keys in headscale.
// Serial to avoid overwhelming headscale-base with O(N²) policy recomputation.
func provisionUsers(ctx context.Context, inst *runner.Instance, pol *policy.PolicyOutput) error {
	consecutiveErrors := 0
	total := len(pol.UserNames)

	for i, userName := range pol.UserNames {
		if !inst.IsAlive() {
			return fmt.Errorf("headscale container died during provisioning at user %d/%d", i, total)
		}

		if err := inst.CreateUser(ctx, userName); err != nil {
			if !isAlreadyExists(err) {
				consecutiveErrors++
				if consecutiveErrors >= 3 {
					return fmt.Errorf("3 consecutive errors at user %d/%d: %w", i, total, err)
				}
				fmt.Printf("  [warn] create user %s: %v\n", userName, err)
				continue
			}
		}
		key, err := inst.CreatePreAuthKey(ctx, userName)
		if err != nil {
			consecutiveErrors++
			if consecutiveErrors >= 3 {
				return fmt.Errorf("3 consecutive key errors at user %d/%d: %w", i, total, err)
			}
			fmt.Printf("  [warn] create key for %s: %v\n", userName, err)
			continue
		}
		pol.UserAuthKeys[userName] = key
		consecutiveErrors = 0

		// Progress update every 100 users
		if (i+1)%100 == 0 {
			fmt.Printf("  [prov] %d/%d users provisioned\n", i+1, total)
		}
	}
	fmt.Printf("  [prov] done: %d/%d users with keys\n", len(pol.UserAuthKeys), total)
	return nil
}

func isAlreadyExists(err error) bool {
	return err != nil && (contains(err.Error(), "already exists") || contains(err.Error(), "already registered"))
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && indexString(s, substr) >= 0
}

func indexString(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// computeNeededUsers returns the unique users required for the first count assignments.
func computeNeededUsers(assignments []policy.NodeAssignment, count int) []string {
	seen := make(map[string]bool)
	var users []string
	for i, a := range assignments {
		if i >= count {
			break
		}
		if !seen[a.User] {
			seen[a.User] = true
			users = append(users, a.User)
		}
	}
	return users
}

// provisionTaggedKeys creates one reusable tagged pre-auth key for each unique
// tag combination used by the fake nodes. Returns a map from sorted-tags key
// to auth key string.
func provisionTaggedKeys(ctx context.Context, inst *runner.Instance, cfg Config, ownerUser string) (map[string]string, error) {
	// Collect unique non-empty tag sets from assignments
	seen := make(map[string][]string)
	for i, asgn := range cfg.PolicyOutput.Assignments {
		if i >= cfg.FakeNodeCount {
			break
		}
		if len(asgn.Tags) == 0 {
			continue
		}
		sorted := sortedTags(asgn.Tags)
		k := strings.Join(sorted, ",")
		if _, ok := seen[k]; !ok {
			seen[k] = sorted
		}
	}

	tagAuthKeys := make(map[string]string, len(seen))
	for k, tags := range seen {
		key, err := inst.CreateTaggedPreAuthKey(ctx, ownerUser, tags)
		if err != nil {
			return nil, fmt.Errorf("tagged key for %v: %w", tags, err)
		}
		tagAuthKeys[k] = key
	}
	return tagAuthKeys, nil
}

func sortedTags(tags []string) []string {
	out := make([]string, len(tags))
	copy(out, tags)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// buildFakeConfigs builds the Config slice for all fake nodes.
// If FakeNodeCount exceeds the number of assignments in the manifest, it is clamped
// to len(Assignments) to avoid zero-value configs that silently corrupt results.
func buildFakeConfigs(cfg Config, serverURL string, tagAuthKeys map[string]string) []noiseclient.Config {
	count := cfg.FakeNodeCount
	if count > len(cfg.PolicyOutput.Assignments) {
		fmt.Printf("  [warn] FakeNodeCount=%d exceeds manifest entries=%d, clamping\n",
			count, len(cfg.PolicyOutput.Assignments))
		count = len(cfg.PolicyOutput.Assignments)
	}
	cfgs := make([]noiseclient.Config, count)
	for i := 0; i < count; i++ {
		asgn := cfg.PolicyOutput.Assignments[i]
		var authKey string
		if len(asgn.Tags) > 0 {
			k := strings.Join(sortedTags(asgn.Tags), ",")
			authKey = tagAuthKeys[k]
		}
		if authKey == "" {
			authKey = cfg.PolicyOutput.UserAuthKeys[asgn.User]
		}
		cfgs[i] = noiseclient.Config{
			NodeIndex: i,
			UserName:  asgn.User,
			Tags:      asgn.Tags,
			Routes:    asgn.Routes,
			AuthKey:   authKey,
			ServerURL: serverURL,
		}
	}
	return cfgs
}

// LoadPolicyOutput loads the PolicyOutput from the config directory.
// It reads policy.hujson and node_manifest.json written by 'hsbench genpolicy'.
func LoadPolicyOutput(configDir string) (*policy.PolicyOutput, error) {
	policyFile := filepath.Join(configDir, "policy.hujson")
	manifestFile := filepath.Join(configDir, "node_manifest.json")

	policyData, err := os.ReadFile(policyFile)
	if err != nil {
		return nil, fmt.Errorf("read policy.hujson: %w", err)
	}

	manifestData, err := os.ReadFile(manifestFile)
	if err != nil {
		return nil, fmt.Errorf("read node_manifest.json: %w", err)
	}

	var assignments []policy.NodeAssignment
	if err := json.Unmarshal(manifestData, &assignments); err != nil {
		return nil, fmt.Errorf("parse node_manifest.json: %w", err)
	}

	// Extract user names from assignments (preserve order)
	seen := make(map[string]bool)
	var userNames []string
	for _, a := range assignments {
		if !seen[a.User] {
			seen[a.User] = true
			userNames = append(userNames, a.User)
		}
	}

	return &policy.PolicyOutput{
		PolicyJSON:   string(policyData),
		Assignments:  assignments,
		UserNames:    userNames,
		UserAuthKeys: make(map[string]string),
	}, nil
}

// verifyHeadscaleReachable does a quick GET to /key to confirm headscale is
// serving the Noise endpoint before we launch fake clients.
func verifyHeadscaleReachable(serverURL string) error {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(serverURL + "/key?v=1")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("/key returned %d", resp.StatusCode)
	}
	return nil
}
