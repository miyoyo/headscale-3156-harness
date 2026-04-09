// Package runner manages headscale lifecycle in a podman container.
package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/template"
	"time"
)

var runCounter atomic.Uint64

// Instance is a running headscale container.
type Instance struct {
	RunID       string
	Version     string
	Network     string
	Container   string
	ExposedPort int
	MetricsPort int
	DataDir     string
	ConfigDir   string

	userIDCache sync.Map // username -> string ID
}

// Podman executes a podman command.
// When running on Windows, delegates to WSL. On Linux, calls podman directly.
func Podman(args ...string) (string, error) {
	cmd := podmanCmd(context.Background(), args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// PodmanCtx executes podman with a context for timeout support.
func PodmanCtx(ctx context.Context, args ...string) (string, error) {
	cmd := podmanCmd(ctx, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func podmanCmd(ctx context.Context, args ...string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		allArgs := append([]string{"-d", "AlmaLinux-10", "--", "podman"}, args...)
		return exec.CommandContext(ctx, "wsl", allArgs...)
	}
	return exec.CommandContext(ctx, "podman", args...)
}

// toContainerPath converts a host path to a path usable in podman volume mounts.
// On Windows: converts C:\foo\bar -> /mnt/c/foo/bar (for WSL-based podman).
// On Linux: returns the path as-is.
func toContainerPath(hostPath string) string {
	if runtime.GOOS != "windows" {
		return hostPath
	}
	p := strings.ReplaceAll(hostPath, "\\", "/")
	if len(p) >= 2 && p[1] == ':' {
		drive := strings.ToLower(string(p[0]))
		p = "/mnt/" + drive + p[2:]
	}
	return p
}

// minimalDERPMap is a static DERP map with one dummy region.
// Headscale requires at least one DERP entry to start.
// Fake clients don't use DERP; real tailscale clients use direct WireGuard
// since they're all on the same host network.
const minimalDERPMap = `regions:
  999:
    regionId: 999
    regionCode: "bench"
    regionName: "Bench Local"
    avoid: false
    nodes:
      - name: "bench1"
        regionId: 999
        hostName: "127.0.0.1"
        derpPort: 3478
        stunPort: 3478
        stunOnly: false
        insecureForTests: true
`

// configTemplate is the headscale config file template.
const configTemplate = `
server_url: "http://127.0.0.1:{{.Port}}"
listen_addr: "0.0.0.0:{{.Port}}"
metrics_listen_addr: "0.0.0.0:{{.MetricsPort}}"
grpc_listen_addr: "127.0.0.1:{{.GRPCPort}}"
grpc_allow_insecure: true

prefixes:
  v4: "100.64.0.0/10"
  v6: "fd7a:115c:a1e0::/48"

database:
  type: sqlite
  sqlite:
    path: "/data/headscale.db"
    write_ahead_log: true

policy:
  mode: file
  path: "/etc/headscale/policy.hujson"

dns:
  magic_dns: false
  base_domain: "bench.local"
  override_local_dns: false
  nameservers:
    global:
      - "1.1.1.1"

derp:
  server:
    enabled: false
  urls: []
  auto_update_enabled: false
  update_frequency: 24h
  paths:
    - "/etc/headscale/derp.yaml"

noise:
  private_key_path: "/data/noise_private.key"

log:
  level: warn

tuning:
  node_store_batch_timeout: 1ms
  node_map_session_buffered_chan_size: 512
`

// Start launches a headscale container for the given version + binary.
// binaryPath is the path on the Windows host to the linux/amd64 binary.
// configDir is where headscale.yaml + policy.hujson will be placed.
func Start(ctx context.Context, version, binaryPath, configDir string, exposedPort, metricsPort int) (*Instance, error) {
	id := runCounter.Add(1)
	runID := fmt.Sprintf("hsbench-%d", id)
	containerName := "hs-" + runID

	// Always start with a clean data directory to avoid stale headscale DB from a previous run.
	dataDir := filepath.Join(os.TempDir(), "hsbench-data-"+runID)
	if err := os.RemoveAll(dataDir); err != nil {
		return nil, fmt.Errorf("clean datadir: %w", err)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create datadir: %w", err)
	}

	// Write headscale config
	tmpl, err := template.New("cfg").Parse(configTemplate)
	if err != nil {
		return nil, err
	}
	cfgFile, err := os.Create(filepath.Join(configDir, "config.yaml"))
	if err != nil {
		return nil, err
	}
	if err := tmpl.Execute(cfgFile, map[string]interface{}{
		"Container":   containerName,
		"Port":        exposedPort,
		"MetricsPort": metricsPort,
		"GRPCPort":    metricsPort + 1,
	}); err != nil {
		cfgFile.Close()
		return nil, err
	}
	cfgFile.Close()

	// Write a minimal static DERP map so headscale doesn't require internet access.
	// The bench only tests registration/map performance; DERP relaying is not needed.
	if err := os.WriteFile(filepath.Join(configDir, "derp.yaml"), []byte(minimalDERPMap), 0o644); err != nil {
		return nil, fmt.Errorf("write derp.yaml: %w", err)
	}

	// Build the headscale container from our binary
	imageName := "localhost/headscale-" + version + ":latest"
	if err := buildHeadscaleImage(imageName, binaryPath); err != nil {
		return nil, fmt.Errorf("build image: %w", err)
	}

	// Re-check directories exist right before container run (build step can be slow)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("ensure datadir: %w", err)
	}
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return nil, fmt.Errorf("ensure configdir: %w", err)
	}

	wslConfig := toContainerPath(configDir)
	wslData := toContainerPath(dataDir)

	// Run headscale container with host networking (WSL2 doesn't support bridge networks).
	// ENTRYPOINT in the image is already /headscale, so we only pass the subcommand args.
	// --replace handles stale containers from previous failed runs.
	args := []string{
		"run", "-d",
		"--replace",
		"--name", containerName,
		"--network", "host",
		"-v", wslConfig + ":/etc/headscale:ro",
		"-v", wslData + ":/data",
		imageName,
		"serve",
	}
	out, err := PodmanCtx(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("run container: %s: %w", out, err)
	}

	inst := &Instance{
		RunID:       runID,
		Version:     version,
		Network:     "host",
		Container:   containerName,
		ExposedPort: exposedPort,
		MetricsPort: metricsPort,
		DataDir:     dataDir,
		ConfigDir:   configDir,
	}

	// Wait for headscale to be ready
	if err := inst.waitReady(ctx, 5*time.Minute); err != nil {
		inst.Stop()
		return nil, fmt.Errorf("headscale not ready: %w", err)
	}

	return inst, nil
}

// buildHeadscaleImage builds (or reuses) a podman image with the given binary.
func buildHeadscaleImage(imageName, binaryPath string) error {
	// Check if image already exists
	out, err := Podman("image", "inspect", imageName)
	if err == nil && strings.Contains(out, "Id") {
		return nil // already built
	}

	// Create a temp directory for the Dockerfile context
	tmpDir, err := os.MkdirTemp("", "hsbench-img-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	// Copy the binary
	binaryData, err := os.ReadFile(binaryPath)
	if err != nil {
		return fmt.Errorf("read binary: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "headscale"), binaryData, 0o755); err != nil {
		return err
	}

	// Write Dockerfile
	dockerfile := `FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y ca-certificates && rm -rf /var/lib/apt/lists/*
COPY headscale /headscale
RUN chmod +x /headscale
ENTRYPOINT ["/headscale"]
`
	if err := os.WriteFile(filepath.Join(tmpDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return err
	}

	wslTmp := toContainerPath(tmpDir)
	out, err = Podman("build", "--network", "host", "-t", imageName, wslTmp)
	if err != nil {
		return fmt.Errorf("podman build: %s: %w", out, err)
	}
	return nil
}

// waitReady polls the headscale health endpoint.
func (inst *Instance) waitReady(ctx context.Context, timeout time.Duration) error {
	url := fmt.Sprintf("http://127.0.0.1:%d/health", inst.ExposedPort)
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		resp, err := client.Get(url)
		if err == nil && resp.StatusCode == 200 {
			resp.Body.Close()
			return nil
		}
		if resp != nil {
			resp.Body.Close()
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("timed out after %v", timeout)
}

// Exec runs a command inside the headscale container.
func (inst *Instance) Exec(args ...string) (string, error) {
	podmanArgs := append([]string{"exec", inst.Container}, args...)
	return Podman(podmanArgs...)
}

// ExecCtx runs a command inside the headscale container with context.
func (inst *Instance) ExecCtx(ctx context.Context, args ...string) (string, error) {
	podmanArgs := append([]string{"exec", inst.Container}, args...)
	return PodmanCtx(ctx, podmanArgs...)
}

// HeadscaleCLI runs a headscale CLI command inside the container.
func (inst *Instance) HeadscaleCLI(args ...string) (string, error) {
	cliArgs := append([]string{"/headscale"}, args...)
	return inst.Exec(cliArgs...)
}

// CreateUser creates a headscale user and caches its numeric ID.
func (inst *Instance) CreateUser(ctx context.Context, username string) error {
	out, err := inst.ExecCtx(ctx, "/headscale", "users", "create", username, "--output", "json")
	if err != nil {
		// User may already exist — try to get the ID via list
		return nil
	}
	stripped := extractJSON(out)
	var u struct {
		ID interface{} `json:"id"`
	}
	if json.Unmarshal([]byte(stripped), &u) == nil && u.ID != nil {
		inst.userIDCache.Store(username, fmt.Sprintf("%v", u.ID))
	}
	return nil
}

// GetUserID returns the cached numeric user ID, or fetches it via users list.
// GetUserID returns the numeric headscale user ID for a username.
func (inst *Instance) GetUserID(ctx context.Context, username string) (string, error) {
	if id, ok := inst.userIDCache.Load(username); ok {
		return id.(string), nil
	}
	// Cache miss: fetch the full list once
	out, err := inst.ExecCtx(ctx, "/headscale", "users", "list", "--output", "json")
	if err != nil {
		return "", fmt.Errorf("users list: %s: %w", out, err)
	}
	stripped := extractJSON(out)
	var users []struct {
		ID       interface{} `json:"id"`
		Username string      `json:"username"`
		Name     string      `json:"name"`
	}
	if err := json.Unmarshal([]byte(stripped), &users); err != nil {
		return "", fmt.Errorf("parse users json: %w", err)
	}
	// Populate cache for all users returned
	for _, u := range users {
		id := fmt.Sprintf("%v", u.ID)
		name := u.Username
		if name == "" {
			name = u.Name
		}
		inst.userIDCache.Store(name, id)
	}
	if id, ok := inst.userIDCache.Load(username); ok {
		return id.(string), nil
	}
	return "", fmt.Errorf("user %q not found in headscale", username)
}

// CreateTaggedPreAuthKey creates a reusable pre-auth key for a user with specific tags.
// Nodes registered with this key are automatically assigned those tags.
func (inst *Instance) CreateTaggedPreAuthKey(ctx context.Context, username string, tags []string) (string, error) {
	userID, err := inst.GetUserID(ctx, username)
	if err != nil {
		return "", fmt.Errorf("get user id for %s: %w", username, err)
	}
	args := []string{"/headscale", "preauthkeys", "create",
		"--user", userID,
		"--reusable",
		"--expiration", "24h",
		"--output", "json",
		"--tags", strings.Join(tags, ","),
	}
	out, err := inst.ExecCtx(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("create tagged key for %s tags=%v: %s: %w", username, tags, out, err)
	}
	stripped := extractJSON(out)
	var result struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal([]byte(stripped), &result); err != nil {
		return "", fmt.Errorf("parse tagged key output %q: %w", stripped, err)
	}
	return result.Key, nil
}

// CreatePreAuthKey creates a reusable pre-auth key for a user and returns the key string.
// headscale v0.23+ requires numeric user ID for --user flag.
func (inst *Instance) CreatePreAuthKey(ctx context.Context, username string) (string, error) {
	userID, err := inst.GetUserID(ctx, username)
	if err != nil {
		return "", fmt.Errorf("get user id for %s: %w", username, err)
	}
	out, err := inst.ExecCtx(ctx, "/headscale", "preauthkeys", "create",
		"--user", userID,
		"--reusable",
		"--expiration", "24h",
		"--output", "json",
	)
	if err != nil {
		return "", fmt.Errorf("create key for %s (id=%s): %s: %w", username, userID, out, err)
	}
	// Strip ANSI and parse JSON
	stripped := extractJSON(out)
	var result struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal([]byte(stripped), &result); err != nil {
		// Try non-JSON fallback
		for _, line := range strings.Split(stripped, "\n") {
			line = strings.TrimSpace(line)
			if len(line) == 48 || len(line) == 64 {
				return line, nil
			}
		}
		return "", fmt.Errorf("parse key output %q: %w", stripped, err)
	}
	return result.Key, nil
}

// stripANSI removes ANSI escape codes from a string.
func stripANSI(s string) string {
	var out strings.Builder
	i := 0
	for i < len(s) {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			// Skip until 'm'
			j := i + 2
			for j < len(s) && s[j] != 'm' {
				j++
			}
			if j < len(s) {
				i = j + 1
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

// extractJSON finds the first JSON object or array in output that may contain
// log lines (e.g. "2026-04-08T... WRN ...") mixed with JSON.
func extractJSON(s string) string {
	s = stripANSI(s)
	// Find the first '[' or '{' that starts a JSON value
	for i, c := range s {
		if c == '[' || c == '{' {
			return strings.TrimSpace(s[i:])
		}
	}
	return s
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// GetServerURL returns the headscale URL for clients to connect to.
func (inst *Instance) GetServerURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", inst.ExposedPort)
}

// GetContainerServerURL returns the URL for containers (all on host network).
func (inst *Instance) GetContainerServerURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", inst.ExposedPort)
}

// CollectMetrics fetches Prometheus metrics from the headscale instance.
func (inst *Instance) CollectMetrics() (map[string]float64, error) {
	url := fmt.Sprintf("http://127.0.0.1:%d/metrics", inst.MetricsPort)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	metrics := make(map[string]float64)
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) >= 2 {
			if val, err := strconv.ParseFloat(parts[len(parts)-1], 64); err == nil {
				metrics[parts[0]] = val
			}
		}
	}
	return metrics, nil
}

// IsAlive checks whether the headscale container is still running.
func (inst *Instance) IsAlive() bool {
	out, err := Podman("inspect", "--format", "{{.State.Running}}", inst.Container)
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) == "true"
}

// ContainerStatus returns the container's current state and exit code.
func (inst *Instance) ContainerStatus() string {
	out, err := Podman("inspect", "--format", "status={{.State.Status}} exit={{.State.ExitCode}}", inst.Container)
	if err != nil {
		return fmt.Sprintf("inspect error: %v", err)
	}
	return strings.TrimSpace(out)
}

// ContainerLogs returns the last n lines of the container log.
// It tries even if the container has exited (but not been removed).
func (inst *Instance) ContainerLogs(tail int) string {
	out, err := Podman("logs", "--tail", fmt.Sprintf("%d", tail), inst.Container)
	if err != nil {
		return fmt.Sprintf("[logs unavailable: %v]", err)
	}
	return out
}

// Stop stops and removes the headscale container.
func (inst *Instance) Stop() {
	if inst.Container != "" {
		Podman("rm", "-f", inst.Container)
	}
	// Network is "host" — never remove it
	if inst.DataDir != "" {
		os.RemoveAll(inst.DataDir)
	}
}
