// Package noiseclient implements a lightweight fake Tailscale client
// that performs the Noise (TS2021) handshake, registers with headscale,
// and requests a single map snapshot without creating real network interfaces.
package noiseclient

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/net/http2"
	"tailscale.com/control/controlhttp"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

// earlyNoiseConn wraps a net.Conn and handles the optional EarlyNoise payload
// (magic "\xff\xff\xffTS" + 4-byte length + JSON) that headscale sends
// immediately after the Noise handshake but before HTTP/2 begins.
// All other net.Conn methods are delegated to the underlying connection.
type earlyNoiseConn struct {
	net.Conn
	once   sync.Once
	reader io.Reader
}

func newEarlyNoiseConn(c net.Conn) *earlyNoiseConn { return &earlyNoiseConn{Conn: c} }

func (c *earlyNoiseConn) Read(p []byte) (int, error) {
	c.once.Do(func() {
		const magic = "\xff\xff\xffTS"
		var hdr [9]byte // 5-byte magic + 4-byte length
		if _, err := io.ReadFull(c.Conn, hdr[:]); err != nil {
			c.reader = &errReader{err}
			return
		}
		if string(hdr[:5]) != magic {
			// No early payload; re-prepend the 9 bytes we just consumed.
			c.reader = io.MultiReader(bytes.NewReader(append([]byte(nil), hdr[:]...)), c.Conn)
			return
		}
		// Early payload present: read and discard the JSON body.
		length := binary.BigEndian.Uint32(hdr[5:])
		if length > 10<<20 {
			c.reader = &errReader{fmt.Errorf("early noise payload too large: %d bytes", length)}
			return
		}
		if _, err := io.ReadFull(c.Conn, make([]byte, length)); err != nil {
			c.reader = &errReader{err}
			return
		}
		c.reader = c.Conn
	})
	return c.reader.Read(p)
}

type errReader struct{ err error }

func (e *errReader) Read([]byte) (int, error) { return 0, e.err }

// Result holds the outcome of one node's registration + map fetch.
type Result struct {
	NodeIndex  int
	MachineKey string
	NodeKey    string
	RegisterMs int64
	MapMs      int64
	MapResp    *tailcfg.MapResponse
	Success    bool
	Err        string
}

// Config describes one fake node.
type Config struct {
	NodeIndex int
	UserName  string
	Tags      []string
	Routes    []string // CIDR strings for subnet/exit routes
	AuthKey   string   // headscale pre-auth key
	ServerURL string   // http://host:port
	SkipMap   bool     // if true, skip the map request (register only)
}

// Register dials headscale, registers a node, fetches one map snapshot, and returns.
func Register(ctx context.Context, cfg Config) Result {
	res := Result{NodeIndex: cfg.NodeIndex}

	machineKey := key.NewMachine()
	nodeKey := key.NewNode()
	discoKey := key.NewDisco()

	res.MachineKey = machineKey.Public().String()
	res.NodeKey = nodeKey.Public().String()

	// Step 1: fetch server's Noise public key
	controlKey, err := fetchControlKey(ctx, cfg.ServerURL)
	if err != nil {
		res.Err = fmt.Sprintf("fetch control key: %v", err)
		return res
	}

	// Step 2: Noise handshake; earlyNoiseConn.Read() discards the EarlyNoise
	// payload on first call so http2.Transport sees a clean HTTP/2 stream.
	noiseConn, err := dialNoise(ctx, cfg.ServerURL, machineKey, controlKey)
	if err != nil {
		res.Err = fmt.Sprintf("noise dial: %v", err)
		return res
	}
	defer noiseConn.Close()

	// Step 3: HTTP/2 over the (early-payload-aware) Noise connection.
	// MaxReadFrameSize 16 MiB handles large MapResponses (2000+ nodes).
	tr := &http2.Transport{
		AllowHTTP:        true,
		MaxReadFrameSize: 16 << 20,
	}
	cc, err := tr.NewClientConn(noiseConn)
	if err != nil {
		res.Err = fmt.Sprintf("http2 client conn: %v", err)
		return res
	}
	defer cc.Close()

	// Step 4: Register
	t0 := time.Now()
	regResp, err := doRegister(ctx, cc, cfg.ServerURL, machineKey, nodeKey, discoKey, cfg)
	if err != nil {
		res.Err = fmt.Sprintf("register: %v", err)
		return res
	}
	res.RegisterMs = time.Since(t0).Milliseconds()

	if regResp.Error != "" {
		res.Err = fmt.Sprintf("register error: %s", regResp.Error)
		return res
	}

	res.Success = true

	// Step 5: Fetch map snapshot (skip if SkipMap is set — reduces headscale load)
	if !cfg.SkipMap {
		t1 := time.Now()
		mapResp, err := doMapRequest(ctx, cc, cfg.ServerURL, nodeKey, discoKey, cfg)
		if err != nil {
			// Registration succeeded, map failed - still count as partial success
			res.Err = fmt.Sprintf("map: %v", err)
			return res
		}
		res.MapMs = time.Since(t1).Milliseconds()
		res.MapResp = mapResp
	}
	return res
}

// fetchControlKey fetches the server's Noise public key from /key?v={capver}.
func fetchControlKey(ctx context.Context, serverURL string) (key.MachinePublic, error) {
	url := fmt.Sprintf("%s/key?v=%d", serverURL, tailcfg.CurrentCapabilityVersion)
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return key.MachinePublic{}, err
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return key.MachinePublic{}, err
	}
	defer resp.Body.Close()

	var keyResp tailcfg.OverTLSPublicKeyResponse
	if err := json.NewDecoder(resp.Body).Decode(&keyResp); err != nil {
		return key.MachinePublic{}, fmt.Errorf("decode key response: %w", err)
	}
	return keyResp.PublicKey, nil
}

// dialNoise establishes a Noise connection to the headscale server and returns
// an *earlyNoiseConn whose Read() transparently consumes the EarlyNoise payload
// (sent by headscale before HTTP/2 begins) on the first call.
func dialNoise(ctx context.Context, serverURL string, machineKey key.MachinePrivate, controlKey key.MachinePublic) (*earlyNoiseConn, error) {
	host, port, err := parseHostPort(serverURL)
	if err != nil {
		return nil, err
	}
	dialer := &controlhttp.Dialer{
		Hostname:        host,
		HTTPPort:        port,
		HTTPSPort:       controlhttp.NoPort,
		MachineKey:      machineKey,
		ControlKey:      controlKey,
		ProtocolVersion: uint16(tailcfg.CurrentCapabilityVersion),
	}
	conn, err := dialer.Dial(ctx)
	if err != nil {
		return nil, err
	}
	// conn.Conn is *controlbase.Conn; wrap it so the EarlyNoise payload is
	// consumed before http2.Transport tries to read the HTTP/2 server preface.
	return newEarlyNoiseConn(conn.Conn), nil
}

func parseHostPort(serverURL string) (host, port string, err error) {
	// Strip scheme
	s := serverURL
	if len(s) > 7 && s[:7] == "http://" {
		s = s[7:]
	} else if len(s) > 8 && s[:8] == "https://" {
		s = s[8:]
	}
	// Split host:port
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == ':' {
			return s[:i], s[i+1:], nil
		}
	}
	return s, "80", nil
}

// doRegister sends a RegisterRequest and returns the RegisterResponse.
func doRegister(ctx context.Context, cc *http2.ClientConn, serverURL string,
	machineKey key.MachinePrivate, nodeKey key.NodePrivate, discoKey key.DiscoPrivate,
	cfg Config) (*tailcfg.RegisterResponse, error) {

	now := time.Now()
	regReq := tailcfg.RegisterRequest{
		Version: tailcfg.CurrentCapabilityVersion,
		NodeKey: nodeKey.Public(),
		Auth: &tailcfg.RegisterResponseAuth{
			AuthKey: cfg.AuthKey,
		},
		Timestamp: &now,
		Hostinfo:  buildHostinfo(cfg, discoKey),
	}

	body, err := json.Marshal(regReq)
	if err != nil {
		return nil, fmt.Errorf("marshal register request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", serverURL+"/machine/register",
		bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := cc.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("roundtrip: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("register returned %d: %s", resp.StatusCode, string(body))
	}

	var regResp tailcfg.RegisterResponse
	if err := json.NewDecoder(resp.Body).Decode(&regResp); err != nil {
		return nil, fmt.Errorf("decode register response: %w", err)
	}
	return &regResp, nil
}

// doMapRequest sends a non-streaming MapRequest and returns the MapResponse.
// doMapRequest sends a streaming MapRequest and reads the first framed MapResponse.
// Headscale encodes each response as a 4-byte little-endian length followed by JSON.
// Zero-length frames are keepalives and are skipped.
// Stream must be true — non-streaming requests return an empty body in headscale.
func doMapRequest(ctx context.Context, cc *http2.ClientConn, serverURL string,
	nodeKey key.NodePrivate, discoKey key.DiscoPrivate, cfg Config) (*tailcfg.MapResponse, error) {

	mapReq := tailcfg.MapRequest{
		Version:  tailcfg.CurrentCapabilityVersion,
		NodeKey:  nodeKey.Public(),
		DiscoKey: discoKey.Public(),
		Stream:   true, // must be true; Stream=false returns empty body in headscale
		Hostinfo: buildHostinfo(cfg, discoKey),
	}

	body, err := json.Marshal(mapReq)
	if err != nil {
		return nil, fmt.Errorf("marshal map request: %w", err)
	}

	// Use a context we can cancel to stop the streaming response after the first frame.
	// 3 minutes allows for slow headscale-base O(N²) filter computation with 15k ACL rules.
	mapCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(mapCtx, "POST", serverURL+"/machine/map",
		bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := cc.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("roundtrip: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("map returned %d: %s", resp.StatusCode, string(errBody))
	}

	// Read framed responses. Each frame: 4-byte LE uint32 length + that many bytes of JSON.
	// Length=0 is a keepalive; skip it and read the next frame.
	for {
		var lenBuf [4]byte
		if _, err := io.ReadFull(resp.Body, lenBuf[:]); err != nil {
			return nil, fmt.Errorf("read frame length: %w", err)
		}
		frameLen := binary.LittleEndian.Uint32(lenBuf[:])
		if frameLen == 0 {
			continue // keepalive
		}
		if frameLen > 32<<20 {
			return nil, fmt.Errorf("map response frame too large: %d bytes", frameLen)
		}
		frameBuf := make([]byte, frameLen)
		if _, err := io.ReadFull(resp.Body, frameBuf); err != nil {
			return nil, fmt.Errorf("read frame body: %w", err)
		}
		cancel() // stop the streaming connection
		var mapResp tailcfg.MapResponse
		if err := json.Unmarshal(frameBuf, &mapResp); err != nil {
			return nil, fmt.Errorf("decode map response: %w", err)
		}
		return &mapResp, nil
	}
}

// buildHostinfo creates a realistic Hostinfo for a fake node.
func buildHostinfo(cfg Config, discoKey key.DiscoPrivate) *tailcfg.Hostinfo {
	osChoices := []string{"linux", "linux", "linux", "darwin", "windows"}
	osName := osChoices[cfg.NodeIndex%len(osChoices)]

	hi := &tailcfg.Hostinfo{
		IPNVersion:    "1.94.1-bench",
		FrontendLogID: fmt.Sprintf("bench-node-%d", cfg.NodeIndex),
		BackendLogID:  fmt.Sprintf("bench-node-%d-be", cfg.NodeIndex),
		OS:            osName,
		OSVersion:     "bench-1.0",
		Hostname:      fmt.Sprintf("bench-%05d", cfg.NodeIndex),
		RoutableIPs: buildRoutes(cfg.Routes),
		// RequestTags omitted: tags come from the tagged pre-auth key, not Hostinfo
		Services: buildServices(cfg),
	}

	_ = discoKey
	return hi
}

func buildRoutes(routes []string) []netip.Prefix {
	var out []netip.Prefix
	for _, r := range routes {
		p, err := netip.ParsePrefix(r)
		if err == nil {
			out = append(out, p)
		}
	}
	return out
}

func buildServices(cfg Config) []tailcfg.Service {
	var services []tailcfg.Service
	for _, tag := range cfg.Tags {
		switch tag {
		case "tag:server", "tag:web":
			services = append(services, tailcfg.Service{Proto: "tcp", Port: 80})
			services = append(services, tailcfg.Service{Proto: "tcp", Port: 443})
		case "tag:db":
			services = append(services, tailcfg.Service{Proto: "tcp", Port: 5432})
		case "tag:api":
			services = append(services, tailcfg.Service{Proto: "tcp", Port: 8080})
		case "tag:monitoring":
			services = append(services, tailcfg.Service{Proto: "tcp", Port: 9100})
			services = append(services, tailcfg.Service{Proto: "tcp", Port: 9090})
		}
	}
	return services
}

func mustAddrPort(s string) netip.AddrPort {
	ap, _ := netip.ParseAddrPort(s)
	return ap
}

// Pool manages a pool of fake clients registering concurrently.
type Pool struct {
	Concurrency int
	ServerURL   string
	AuthKey     string // default auth key for non-per-user keying
}

// RunAll registers all nodes in cfg, bounded by pool concurrency.
// Results are returned in the same order as input.
func (p *Pool) RunAll(ctx context.Context, cfgs []Config) []Result {
	results := make([]Result, len(cfgs))
	sem := make(chan struct{}, p.Concurrency)

	type indexedResult struct {
		idx int
		res Result
	}
	ch := make(chan indexedResult, len(cfgs))

	for i, cfg := range cfgs {
		if cfg.AuthKey == "" {
			cfg.AuthKey = p.AuthKey
		}
		if cfg.ServerURL == "" {
			cfg.ServerURL = p.ServerURL
		}
		go func(idx int, c Config) {
			sem <- struct{}{}
			defer func() { <-sem }()
			// Stagger connections slightly to avoid thundering herd
			time.Sleep(time.Duration(rand.Intn(100)) * time.Millisecond)
			// Per-node overall timeout: 5 minutes covers slow headscale-base O(N²) ACL processing.
			nodeCtx, nodeCancel := context.WithTimeout(ctx, 5*time.Minute)
			r := Register(nodeCtx, c)
			nodeCancel()
			ch <- indexedResult{idx: idx, res: r}
		}(i, cfg)
	}

	for range cfgs {
		r := <-ch
		results[r.idx] = r.res
	}
	return results
}
