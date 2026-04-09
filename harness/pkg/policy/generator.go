// Package policy generates a complex HuJSON ACL policy for headscale
// with 15000+ rules, autogroups, exit nodes, subnet routers, etc.
package policy

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
)

// NodeAssignment describes one node's user + tags + routes.
type NodeAssignment struct {
	Index    int      `json:"index"`
	User     string   `json:"user"`
	Tags     []string `json:"tags"`
	Routes   []string `json:"routes"` // announced routes
	IsExit   bool     `json:"is_exit"`
	IsSubnet bool     `json:"is_subnet"`
}

// PolicyOutput is everything the generator produces.
type PolicyOutput struct {
	UserNames     []string          // all headscale user names
	Assignments   []NodeAssignment  // per-node assignments
	PolicyJSON    string            // hujson content for policy.hujson
	UserAuthKeys  map[string]string // user -> authkey (populated by bench after creating keys)
}

// Generate produces a complex policy for the given total node count.
// seed makes the output deterministic.
// MaxRules controls the target ACL rule count. Settable before calling Generate.
var MaxRules = 15000

func Generate(totalNodes int, seed int64) *PolicyOutput {
	rng := rand.New(rand.NewSource(seed))

	// Build user assignments (1-5 nodes per user)
	assignments := make([]NodeAssignment, 0, totalNodes)
	var userNames []string

	nodeIdx := 0
	userIdx := 0
	for nodeIdx < totalNodes {
		nodesForUser := 1 + rng.Intn(5) // 1-5
		if nodeIdx+nodesForUser > totalNodes {
			nodesForUser = totalNodes - nodeIdx
		}
		userName := fmt.Sprintf("user-%04d@bench.local", userIdx)
		userNames = append(userNames, userName)
		for i := 0; i < nodesForUser; i++ {
			assignments = append(assignments, NodeAssignment{
				Index: nodeIdx,
				User:  userName,
			})
			nodeIdx++
		}
		userIdx++
	}

	// Assign tags deterministically
	totalIdx := len(assignments)
	// ~5 exit nodes (first 5 if enough nodes)
	exitCount := 5
	if exitCount > totalIdx {
		exitCount = totalIdx
	}
	for i := 0; i < exitCount; i++ {
		assignments[i].Tags = append(assignments[i].Tags, "tag:exit-node")
		assignments[i].Routes = []string{"0.0.0.0/0", "::/0"}
		assignments[i].IsExit = true
	}
	// ~10 subnet routers
	subnetCount := 10
	for i := exitCount; i < exitCount+subnetCount && i < totalIdx; i++ {
		assignments[i].Tags = append(assignments[i].Tags, "tag:subnet-router")
		sub := fmt.Sprintf("10.%d.0.0/16", i-exitCount)
		assignments[i].Routes = []string{sub}
		assignments[i].IsSubnet = true
	}
	// ~200 servers
	serverStart := exitCount + subnetCount
	serverCount := 200
	if serverCount > totalIdx-serverStart {
		serverCount = totalIdx - serverStart
		if serverCount < 0 {
			serverCount = 0
		}
	}
	for i := serverStart; i < serverStart+serverCount; i++ {
		assignments[i].Tags = append(assignments[i].Tags, "tag:server")
		if rng.Intn(3) == 0 {
			assignments[i].Tags = append(assignments[i].Tags, "tag:db")
		} else if rng.Intn(3) == 1 {
			assignments[i].Tags = append(assignments[i].Tags, "tag:api")
		} else {
			assignments[i].Tags = append(assignments[i].Tags, "tag:web")
		}
	}
	// ~50 monitoring nodes
	monStart := serverStart + serverCount
	monCount := 50
	if monCount > totalIdx-monStart {
		monCount = totalIdx - monStart
		if monCount < 0 {
			monCount = 0
		}
	}
	for i := monStart; i < monStart+monCount; i++ {
		assignments[i].Tags = append(assignments[i].Tags, "tag:monitoring")
	}
	// ~50 ssh targets
	sshStart := monStart + monCount
	sshCount := 50
	if sshCount > totalIdx-sshStart {
		sshCount = totalIdx - sshStart
		if sshCount < 0 {
			sshCount = 0
		}
	}
	for i := sshStart; i < sshStart+sshCount; i++ {
		assignments[i].Tags = append(assignments[i].Tags, "tag:ssh-target")
	}
	// ~50 vpn-gateway nodes
	vpnStart := sshStart + sshCount
	vpnCount := 50
	if vpnCount > totalIdx-vpnStart {
		vpnCount = totalIdx - vpnStart
		if vpnCount < 0 {
			vpnCount = 0
		}
	}
	for i := vpnStart; i < vpnStart+vpnCount; i++ {
		assignments[i].Tags = append(assignments[i].Tags, "tag:vpn-gateway")
	}
	// Remaining nodes: tag:client
	for i := vpnStart + vpnCount; i < totalIdx; i++ {
		assignments[i].Tags = append(assignments[i].Tags, "tag:client")
	}

	// Build the HuJSON policy
	policy := buildPolicy(userNames, assignments, rng)

	return &PolicyOutput{
		UserNames:    userNames,
		Assignments:  assignments,
		PolicyJSON:   policy,
		UserAuthKeys: make(map[string]string),
	}
}

// WriteFiles writes policy.hujson and node_manifest.json to dir.
func (p *PolicyOutput) WriteFiles(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "policy.hujson"), []byte(p.PolicyJSON), 0o644); err != nil {
		return fmt.Errorf("write policy.hujson: %w", err)
	}
	manifestJSON, err := json.MarshalIndent(p.Assignments, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "node_manifest.json"), manifestJSON, 0o644); err != nil {
		return fmt.Errorf("write node_manifest.json: %w", err)
	}
	return nil
}

// LoadManifest loads node assignments from a manifest file.
func LoadManifest(path string) ([]NodeAssignment, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []NodeAssignment
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// buildPolicy returns the HuJSON content.
func buildPolicy(userNames []string, assignments []NodeAssignment, rng *rand.Rand) string {
	var sb strings.Builder

	sb.WriteString("{\n")

	// Tag owners: rotating 5 users per tag
	tags := []string{
		"tag:server", "tag:client", "tag:exit-node", "tag:subnet-router",
		"tag:db", "tag:web", "tag:api", "tag:monitoring", "tag:ssh-target", "tag:vpn-gateway",
	}
	sb.WriteString(`  "tagOwners": {` + "\n")
	for i, tag := range tags {
		sb.WriteString(fmt.Sprintf(`    %q: [`, tag))
		for j := 0; j < 5 && j < len(userNames); j++ {
			idx := (i*3 + j) % len(userNames)
			if j > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(fmt.Sprintf(`%q`, userNames[idx]))
		}
		comma := ","
		if i == len(tags)-1 {
			comma = ""
		}
		sb.WriteString("]" + comma + "\n")
	}
	sb.WriteString("  },\n")

	// Build a map of user -> tags owned (for role groups below)
	userTags := make(map[string][]string)
	for _, asgn := range assignments {
		if len(asgn.Tags) > 0 {
			userTags[asgn.User] = append(userTags[asgn.User], asgn.Tags...)
		}
	}

	// Groups: 100 team groups (user-based) + 100 role groups (also user-based, by tag ownership)
	// team groups: each covers a contiguous slice of users
	numUsers := len(userNames)
	sb.WriteString(`  "groups": {` + "\n")
	numGroups := 100
	for i := 0; i < numGroups; i++ {
		start := (i * numUsers) / numGroups
		end := ((i + 1) * numUsers) / numGroups
		if end > numUsers {
			end = numUsers
		}
		sb.WriteString(fmt.Sprintf(`    "group:team-%03d": [`, i))
		for j := start; j < end; j++ {
			if j > start {
				sb.WriteString(", ")
			}
			sb.WriteString(fmt.Sprintf(`%q`, userNames[j]))
		}
		sb.WriteString("],\n")
	}
	// role groups: users filtered by tag ownership (valid group members)
	roleGroupTags := []string{
		"tag:server", "tag:client", "tag:db", "tag:web", "tag:api",
		"tag:monitoring", "tag:vpn-gateway", "tag:ssh-target",
	}
	// Collect users that own each tag (via tagOwners: first 5 users per tag)
	tagOwnerUsers := make(map[string][]string)
	for i, tag := range tags {
		for j := 0; j < 5 && j < len(userNames); j++ {
			idx := (i*3 + j) % len(userNames)
			tagOwnerUsers[tag] = append(tagOwnerUsers[tag], userNames[idx])
		}
	}
	for i := 0; i < 100; i++ {
		tagIdx := i % len(roleGroupTags)
		tag := roleGroupTags[tagIdx]
		members := tagOwnerUsers[tag]
		// Pick a rotating subset of the tag's owners
		comma := ","
		if i == 99 {
			comma = ""
		}
		sb.WriteString(fmt.Sprintf(`    "group:role-%03d": [`, i))
		// include 1-3 users who own this tag
		count := 1 + (i % 3)
		written := 0
		for k := 0; k < len(members) && written < count; k++ {
			memberIdx := (i + k) % len(members)
			if written > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(fmt.Sprintf(`%q`, members[memberIdx]))
			written++
		}
		sb.WriteString("]" + comma + "\n")
	}
	sb.WriteString("  },\n")

	// ACL rules
	sb.WriteString(`  "acls": [` + "\n")

	ruleCount := 0

	// Category 1: group-to-group rules - scaled to fit MaxRules budget.
	// Fixed categories below use ~3000 rules, so category 1 gets the remainder.
	cat1Budget := MaxRules - 3000
	if cat1Budget < 100 {
		cat1Budget = 100
	}
	ports := []string{"80", "443", "8080", "5432", "6379", "27017", "3306"}
	cat1Count := 0
	for src := 0; cat1Count < cat1Budget; src++ {
		srcGroup := fmt.Sprintf("group:team-%03d", src%100)
		for dst := 0; dst < 100 && cat1Count < cat1Budget; dst++ {
			dstGroup := fmt.Sprintf("group:role-%03d", dst)
			port := ports[(src+dst)%len(ports)]
			sb.WriteString(fmt.Sprintf(
				`    {"action": "accept", "src": [%q], "dst": [%q]},`+"\n",
				srcGroup, dstGroup+":"+port,
			))
			ruleCount++
			cat1Count++
		}
	}

	// Category 2: tag-to-tag rules (10x10 = 100 rules, with varied ports)
	tagPorts := []string{"22", "2222", "9100", "9090", "8443", "3000", "4000", "5000", "6000", "7000"}
	for i, src := range tags {
		for j, dst := range tags {
			if src == dst {
				continue
			}
			port := tagPorts[(i+j)%len(tagPorts)]
			sb.WriteString(fmt.Sprintf(
				`    {"action": "accept", "src": [%q], "dst": [%q]},`+"\n",
				src, dst+":"+port,
			))
			ruleCount++
		}
	}

	// Category 3: autogroup rules
	// Note: autogroup:self destination requires src to be user/group/autogroup:member only
	// Note: autogroup:self cannot be used in sources
	autogroupRules := []struct{ src, dst string }{
		{"autogroup:member", "tag:server:443"},
		{"autogroup:member", "autogroup:self:*"},
		{"tag:monitoring", "autogroup:member:9100"},
		{"autogroup:tagged", "tag:api:8080"},
		{"autogroup:member", "autogroup:internet:*"},
		{"tag:exit-node", "autogroup:internet:*"},
		{"autogroup:member", "tag:monitoring:9090"},
		{"autogroup:member", "autogroup:self:22"},
		{"tag:vpn-gateway", "autogroup:internet:*"},
		{"autogroup:member", "tag:web:80"},
	}
	for _, r := range autogroupRules {
		sb.WriteString(fmt.Sprintf(
			`    {"action": "accept", "src": [%q], "dst": [%q]},`+"\n",
			r.src, r.dst,
		))
		ruleCount++
	}

	// Category 4: port-range rules (200 rules)
	portRanges := []string{"20-25", "8000-8099", "3000-3099", "9000-9099", "10000-10099"}
	for i := 0; i < 200; i++ {
		srcIdx := i % 100
		dstIdx := (i + 37) % 100
		pr := portRanges[i%len(portRanges)]
		sb.WriteString(fmt.Sprintf(
			`    {"action": "accept", "src": [%q], "dst": [%q]},`+"\n",
			fmt.Sprintf("group:team-%03d", srcIdx),
			fmt.Sprintf("group:role-%03d:%s", dstIdx, pr),
		))
		ruleCount++
	}

	// Category 5: protocol-specific rules (200 rules) - proto "udp"
	udpPorts := []string{"53", "123", "443", "514", "1194"}
	for i := 0; i < 200; i++ {
		srcIdx := i % 100
		dstIdx := (i + 17) % 100
		port := udpPorts[i%len(udpPorts)]
		sb.WriteString(fmt.Sprintf(
			`    {"action": "accept", "proto": "udp", "src": [%q], "dst": [%q]},`+"\n",
			fmt.Sprintf("group:team-%03d", srcIdx),
			fmt.Sprintf("group:role-%03d:%s", dstIdx, port),
		))
		ruleCount++
	}

	// Category 6: admin wildcard rules (100 rules - every 10th team group gets *)
	for i := 0; i < 100; i++ {
		src := fmt.Sprintf("group:team-%03d", i*10%100)
		dst := fmt.Sprintf("group:role-%03d:*", i%100)
		if i == 0 {
			dst = "*:*"
		}
		sb.WriteString(fmt.Sprintf(
			`    {"action": "accept", "src": [%q], "dst": [%q]},`+"\n",
			src, dst,
		))
		ruleCount++
	}

	// Category 7: cross-group port sets to fill up to MaxRules
	remaining := MaxRules - ruleCount
	if remaining < 0 {
		remaining = 0
	}
	crossPorts := []string{"1433", "5984", "6984", "7474", "8529", "9042", "9200", "26379", "27017", "28017"}
	for i := 0; i < remaining; i++ {
		src := fmt.Sprintf("group:team-%03d", i%100)
		dst := fmt.Sprintf("group:role-%03d", (i+51)%100)
		port := crossPorts[i%len(crossPorts)]
		comma := ","
		if i == remaining-1 {
			// we'll add SSH rules after, so keep comma
		}
		_ = comma
		sb.WriteString(fmt.Sprintf(
			`    {"action": "accept", "src": [%q], "dst": [%q]},`+"\n",
			src, dst+":"+port,
		))
		ruleCount++
	}

	// Remove trailing comma from last ACL rule by rewriting - actually simpler to just
	// add a "catch-all deny" style rule at the end (headscale ignores unknown actions? no).
	// Headscale v2 policy accepts an empty trailing rule... let's add a valid final rule.
	sb.WriteString(`    {"action": "accept", "src": ["autogroup:member"], "dst": ["tag:ssh-target:22"]}` + "\n")
	ruleCount++

	sb.WriteString("  ],\n")

	_ = rng // used above

	// SSH rules (30 rules)
	sb.WriteString(`  "ssh": [` + "\n")
	for i := 0; i < 20; i++ {
		comma := ","
		if i == 19 {
			comma = ""
		}
		src := fmt.Sprintf("group:team-%03d", i%100)
		sb.WriteString(fmt.Sprintf(
			`    {"action": "accept", "src": [%q], "dst": ["tag:ssh-target"], "users": ["autogroup:nonroot"]}%s`+"\n",
			src, comma,
		))
	}
	// extra SSH rules already counted in the main ACL section
	sb.WriteString("  ],\n")

	// Auto-approvers
	sb.WriteString(`  "autoApprovers": {` + "\n")
	sb.WriteString(`    "exitNode": ["tag:exit-node"],` + "\n")
	sb.WriteString(`    "routes": {` + "\n")
	sb.WriteString(`      "10.0.0.0/8": ["tag:subnet-router"],` + "\n")
	sb.WriteString(`      "192.168.0.0/16": ["tag:subnet-router"],` + "\n")
	sb.WriteString(`      "172.16.0.0/12": ["tag:subnet-router"]` + "\n")
	sb.WriteString(`    }` + "\n")
	sb.WriteString(`  }` + "\n")

	sb.WriteString("}\n")

	return sb.String()
}

// RuleCount returns how many ACL rules the generated policy contains (approximate).
func RuleCount(totalNodes int) int {
	return MaxRules + 1
}
