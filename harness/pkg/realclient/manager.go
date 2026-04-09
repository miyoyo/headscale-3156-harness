// Package realclient manages real tailscale client containers using podman.
package realclient

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hsbench/harness/pkg/runner"
)

// ClientInfo holds the state of one real tailscale client.
type ClientInfo struct {
	Index       int
	ContainerID string
	AuthKey     string
	Network     string
	HeadscaleContainer string
	NetmapJSON  string
	StatusJSON  string
	TailscaleIP string
}

// Manager manages a pool of real tailscale clients in podman containers.
type Manager struct {
	Network            string
	HeadscaleContainer string
	AuthKey            string
	Count              int
	clients            []*ClientInfo
	mu                 sync.Mutex
}

// NewManager creates a Manager.
func NewManager(network, headscaleContainer, authKey string, count int) *Manager {
	return &Manager{
		Network:            network,
		HeadscaleContainer: headscaleContainer,
		AuthKey:            authKey,
		Count:              count,
	}
}

const tailscaleImage = "docker.io/tailscale/tailscale:v1.84.0"

// PullImage ensures the tailscale image is available.
func PullImage(ctx context.Context) error {
	out, err := runner.PodmanCtx(ctx, "pull", tailscaleImage)
	if err != nil {
		return fmt.Errorf("pull %s: %s: %w", tailscaleImage, out, err)
	}
	return nil
}

// StartAll launches count real tailscale clients and waits for them to register.
func (m *Manager) StartAll(ctx context.Context, headscaleURL string) error {
	m.clients = make([]*ClientInfo, m.Count)
	runID := m.Network

	var wg sync.WaitGroup
	errs := make([]error, m.Count)

	for i := 0; i < m.Count; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name := fmt.Sprintf("ts-real-%03d-%s", idx, runID)
			m.clients[idx] = &ClientInfo{
				Index:              idx,
				ContainerID:        name,
				AuthKey:            m.AuthKey,
				Network:            m.Network,
				HeadscaleContainer: m.HeadscaleContainer,
			}
			errs[idx] = m.startOne(ctx, m.clients[idx], headscaleURL)
		}(i)
	}
	wg.Wait()

	var errList []string
	for _, err := range errs {
		if err != nil {
			errList = append(errList, err.Error())
		}
	}
	if len(errList) > 0 {
		return fmt.Errorf("%d clients failed to start: %s", len(errList), strings.Join(errList[:min(3, len(errList))], "; "))
	}
	return nil
}

func (m *Manager) startOne(ctx context.Context, c *ClientInfo, headscaleURL string) error {
	// Remove any existing container with this name
	runner.Podman("rm", "-f", c.ContainerID)

	extraArgs := fmt.Sprintf("--login-server=%s --netfilter-mode=off --accept-routes --hostname=real-client-%03d", headscaleURL, c.Index)

	args := []string{
		"run", "-d",
		"--name", c.ContainerID,
		"--network", c.Network,
		"-e", "TS_AUTHKEY=" + c.AuthKey,
		"-e", "TS_EXTRA_ARGS=" + extraArgs,
		"-e", "TS_STATE_DIR=/var/lib/tailscale",
		"-e", "TS_USERSPACE=true",
		tailscaleImage,
	}
	out, err := runner.PodmanCtx(ctx, args...)
	if err != nil {
		return fmt.Errorf("start %s: %s: %w", c.ContainerID, out, err)
	}

	// Wait for the client to be connected (5 minutes for slow headscale-base)
	return m.waitConnected(ctx, c, 5*time.Minute)
}

func (m *Manager) waitConnected(ctx context.Context, c *ClientInfo, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		out, err := runner.PodmanCtx(ctx, "exec", c.ContainerID, "tailscale", "status", "--json")
		if err == nil {
			var status struct {
				BackendState string `json:"BackendState"`
				TailscaleIPs []string `json:"TailscaleIPs"`
			}
			if json.Unmarshal([]byte(out), &status) == nil {
				if status.BackendState == "Running" {
					m.mu.Lock()
					c.StatusJSON = out
					if len(status.TailscaleIPs) > 0 {
						c.TailscaleIP = status.TailscaleIPs[0]
					}
					m.mu.Unlock()
					return nil
				}
			}
		}
		time.Sleep(2 * time.Second)
	}
	// Dump container logs for diagnostics
	logs, _ := runner.PodmanCtx(ctx, "logs", "--tail", "30", c.ContainerID)
	status, _ := runner.PodmanCtx(ctx, "inspect", "--format", "{{.State.Status}}", c.ContainerID)
	return fmt.Errorf("timed out waiting for %s to connect (status=%s)\nlogs:\n%s", c.ContainerID, status, logs)
}

// CollectNetmaps fetches the netmap from each real client.
func (m *Manager) CollectNetmaps(ctx context.Context) {
	for _, c := range m.clients {
		if c == nil {
			continue
		}
		out, err := runner.PodmanCtx(ctx, "exec", c.ContainerID, "tailscale", "debug", "netmap")
		if err == nil {
			m.mu.Lock()
			c.NetmapJSON = out
			m.mu.Unlock()
		}
	}
}

// Clients returns the list of client infos.
func (m *Manager) Clients() []*ClientInfo {
	return m.clients
}

// StopAll removes all client containers.
func (m *Manager) StopAll() {
	for _, c := range m.clients {
		if c != nil {
			runner.Podman("rm", "-f", c.ContainerID)
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
