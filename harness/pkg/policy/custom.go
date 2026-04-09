package policy

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"strings"
)

// PolicyRequirements describes what a custom policy needs from the environment.
type PolicyRequirements struct {
	Users  []string // user names referenced (from groups, ACL sources, tagOwners)
	Groups []string // group names defined
	Tags   []string // tags referenced (tag:xxx)
	// MinNodes is the minimum number of nodes needed: at least 1 per user,
	// plus 1 per unique tag (so every tag has at least one node).
	MinNodes int
}

// AnalyzePolicy parses a HuJSON/JSON policy and extracts the requirements.
func AnalyzePolicy(policyJSON string) (*PolicyRequirements, error) {
	// Strip HuJSON comments (// and /* */) for JSON parsing
	cleaned := stripHuJSONComments(policyJSON)

	var raw struct {
		Groups    map[string][]string            `json:"groups"`
		TagOwners map[string][]string            `json:"tagOwners"`
		ACLs      []struct {
			Src []string `json:"src"`
			Dst []string `json:"dst"`
		} `json:"acls"`
		AutoApprovers struct {
			ExitNode []string            `json:"exitNode"`
			Routes   map[string][]string `json:"routes"`
		} `json:"autoApprovers"`
		SSHs []struct {
			Src  []string `json:"src"`
			Dst  []string `json:"dst"`
		} `json:"ssh"`
	}
	if err := json.Unmarshal([]byte(cleaned), &raw); err != nil {
		return nil, fmt.Errorf("parse policy JSON: %w", err)
	}

	users := make(map[string]bool)
	groups := make(map[string]bool)
	tags := make(map[string]bool)

	// Extract from groups
	for gname, members := range raw.Groups {
		groups[gname] = true
		for _, m := range members {
			if !strings.HasPrefix(m, "group:") && !strings.HasPrefix(m, "tag:") &&
				!strings.HasPrefix(m, "autogroup:") {
				users[m] = true
			}
		}
	}

	// Extract from tagOwners
	for tag, owners := range raw.TagOwners {
		if !strings.HasPrefix(tag, "tag:") {
			tag = "tag:" + tag
		}
		tags[tag] = true
		for _, o := range owners {
			if strings.HasPrefix(o, "group:") {
				groups[o] = true
			} else if !strings.HasPrefix(o, "tag:") && !strings.HasPrefix(o, "autogroup:") {
				users[o] = true
			}
		}
	}

	// Extract from ACLs
	for _, acl := range raw.ACLs {
		for _, s := range acl.Src {
			classifyAlias(s, users, groups, tags)
		}
		for _, d := range acl.Dst {
			// dst format is "alias:port" — strip port
			alias := d
			if idx := strings.LastIndex(d, ":"); idx > 0 {
				candidate := d[:idx]
				// Don't strip if it looks like an IP:port
				if !strings.Contains(candidate, ".") && !strings.Contains(candidate, "/") {
					alias = candidate
				}
			}
			classifyAlias(alias, users, groups, tags)
		}
	}

	// Extract from autoApprovers
	for _, a := range raw.AutoApprovers.ExitNode {
		classifyAlias(a, users, groups, tags)
	}
	for _, approvers := range raw.AutoApprovers.Routes {
		for _, a := range approvers {
			classifyAlias(a, users, groups, tags)
		}
	}

	// Extract from SSH
	for _, ssh := range raw.SSHs {
		for _, s := range ssh.Src {
			classifyAlias(s, users, groups, tags)
		}
		for _, d := range ssh.Dst {
			classifyAlias(d, users, groups, tags)
		}
	}

	// Resolve group members into users
	for gname := range groups {
		if members, ok := raw.Groups[gname]; ok {
			for _, m := range members {
				if !strings.HasPrefix(m, "group:") && !strings.HasPrefix(m, "tag:") &&
					!strings.HasPrefix(m, "autogroup:") {
					users[m] = true
				}
			}
		}
	}

	req := &PolicyRequirements{}
	for u := range users {
		req.Users = append(req.Users, u)
	}
	for g := range groups {
		req.Groups = append(req.Groups, g)
	}
	for t := range tags {
		req.Tags = append(req.Tags, t)
	}

	// MinNodes: at least 1 per user + 1 per tag
	req.MinNodes = len(req.Users) + len(req.Tags)
	if req.MinNodes < 1 {
		req.MinNodes = 1
	}

	return req, nil
}

// GenerateFromPolicy creates a PolicyOutput using a custom policy file.
// It generates the required users/nodes/tags to satisfy the policy,
// plus additional nodes up to totalNodes.
func GenerateFromPolicy(policyPath string, totalNodes int, seed int64) (*PolicyOutput, error) {
	data, err := os.ReadFile(policyPath)
	if err != nil {
		return nil, fmt.Errorf("read policy: %w", err)
	}
	policyJSON := string(data)

	reqs, err := AnalyzePolicy(policyJSON)
	if err != nil {
		return nil, err
	}

	if totalNodes < reqs.MinNodes {
		userSample := reqs.Users
		userSuffix := ""
		if len(userSample) > 10 {
			userSample = userSample[:10]
			userSuffix = fmt.Sprintf(" ... (%d total)", len(reqs.Users))
		}
		return nil, fmt.Errorf(
			"policy requires at least %d nodes (%d users + %d tags), but -nodes=%d\n"+
				"  users: %v%s\n  tags: %v",
			reqs.MinNodes, len(reqs.Users), len(reqs.Tags), totalNodes,
			userSample, userSuffix, reqs.Tags)
	}

	rng := rand.New(rand.NewSource(seed))

	// Build assignments: first assign 1 node per user, then 1 node per tag,
	// then fill remaining with random users
	assignments := make([]NodeAssignment, 0, totalNodes)

	// One node per user (untagged)
	for i, u := range reqs.Users {
		assignments = append(assignments, NodeAssignment{
			Index: i,
			User:  u,
		})
	}

	// One node per tag (assigned to first user)
	tagOwner := reqs.Users[0]
	if len(reqs.Users) == 0 {
		tagOwner = "bench-user@bench.local"
		reqs.Users = append(reqs.Users, tagOwner)
	}
	for _, t := range reqs.Tags {
		assignments = append(assignments, NodeAssignment{
			Index: len(assignments),
			User:  tagOwner,
			Tags:  []string{t},
		})
	}

	// Fill remaining nodes with random users and optional tags
	for len(assignments) < totalNodes {
		u := reqs.Users[rng.Intn(len(reqs.Users))]
		a := NodeAssignment{
			Index: len(assignments),
			User:  u,
		}
		// 30% chance of getting a random tag
		if len(reqs.Tags) > 0 && rng.Intn(10) < 3 {
			a.Tags = []string{reqs.Tags[rng.Intn(len(reqs.Tags))]}
		}
		assignments = append(assignments, a)
	}

	return &PolicyOutput{
		UserNames:    reqs.Users,
		Assignments:  assignments,
		PolicyJSON:   policyJSON,
		UserAuthKeys: make(map[string]string),
	}, nil
}

func classifyAlias(s string, users, groups, tags map[string]bool) {
	s = strings.TrimSpace(s)
	switch {
	case s == "*" || s == "":
		// wildcard or empty
	case strings.HasPrefix(s, "group:"):
		groups[s] = true
	case strings.HasPrefix(s, "tag:"):
		tags[s] = true
	case strings.HasPrefix(s, "autogroup:"):
		// autogroups are built-in
	case strings.Contains(s, "/") || strings.Contains(s, "."):
		// IP or CIDR — skip
	default:
		// assume it's a username
		users[s] = true
	}
}

func stripHuJSONComments(s string) string {
	var out strings.Builder
	lines := strings.Split(s, "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") {
			continue
		}
		// Strip trailing // comments (naive but sufficient for ACL files)
		if idx := strings.Index(line, "//"); idx > 0 {
			// Make sure it's not inside a string
			inString := false
			for i := 0; i < idx; i++ {
				if line[i] == '"' {
					inString = !inString
				}
			}
			if !inString {
				line = line[:idx]
			}
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	// Strip trailing commas before } or ] (HuJSON allows them)
	result := out.String()
	result = strings.ReplaceAll(result, ",\n}", "\n}")
	result = strings.ReplaceAll(result, ",\n]", "\n]")
	result = strings.ReplaceAll(result, ", }", " }")
	result = strings.ReplaceAll(result, ", ]", " ]")
	return result
}
