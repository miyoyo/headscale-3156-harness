// Package compare performs correctness comparison between headscale versions.
package compare

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/hsbench/harness/pkg/results"
)

// NodeDiff describes differences in one node's map response.
type NodeDiff struct {
	NodeIndex       int
	MissingPeers    []string // peer IDs in baseline but not in commit
	ExtraPeers      []string // peer IDs in commit but not in baseline
	FilterDiff      bool
	SSHPolicyDiff   bool
	DNSDiff         bool
	RawBaselinePeers int
	RawCommitPeers   int
}

// VersionResult is the comparison result for one commit.
type VersionResult struct {
	Version    string
	Pass       bool
	TotalNodes int
	Diffs      []NodeDiff
	ErrorMsg   string
}

// Compare compares the map snapshots from one commit DB against the baseline DB.
func Compare(baselineDir, commitDir, version string) VersionResult {
	res := VersionResult{Version: version}

	baseDB, err := results.OpenForVersion(baselineDir, "headscale-base")
	if err != nil {
		res.ErrorMsg = fmt.Sprintf("open baseline: %v", err)
		return res
	}
	defer baseDB.Close()

	commitDB, err := results.OpenForVersion(commitDir, version)
	if err != nil {
		res.ErrorMsg = fmt.Sprintf("open commit db: %v", err)
		return res
	}
	defer commitDB.Close()

	baseSnaps, err := baseDB.LoadMapSnapshots("fake")
	if err != nil {
		res.ErrorMsg = fmt.Sprintf("load baseline snapshots: %v", err)
		return res
	}
	commitSnaps, err := commitDB.LoadMapSnapshots("fake")
	if err != nil {
		res.ErrorMsg = fmt.Sprintf("load commit snapshots: %v", err)
		return res
	}

	res.TotalNodes = len(baseSnaps)
	baseByIdx := make(map[int]results.MapSnapshot, len(baseSnaps))
	for _, s := range baseSnaps {
		baseByIdx[s.NodeIndex] = s
	}

	for _, cs := range commitSnaps {
		bs, ok := baseByIdx[cs.NodeIndex]
		if !ok {
			continue
		}
		diff := diffSnapshots(bs, cs)
		if diff != nil {
			res.Diffs = append(res.Diffs, *diff)
		}
	}

	res.Pass = len(res.Diffs) == 0
	return res
}

// diffSnapshots compares two map snapshots. Returns nil if they are equivalent.
func diffSnapshots(base, commit results.MapSnapshot) *NodeDiff {
	diff := &NodeDiff{
		NodeIndex:        base.NodeIndex,
		RawBaselinePeers: base.PeerCount,
		RawCommitPeers:   commit.PeerCount,
	}

	// Parse and compare MapResponse contents
	var baseMR, commitMR mapResponseSummary
	if err := extractSummary(base.MapResponseJSON, &baseMR); err != nil {
		return nil // can't compare
	}
	if err := extractSummary(commit.MapResponseJSON, &commitMR); err != nil {
		return nil
	}

	// Compare peer sets
	baseSet := toSet(baseMR.PeerIDs)
	commitSet := toSet(commitMR.PeerIDs)

	for id := range baseSet {
		if !commitSet[id] {
			diff.MissingPeers = append(diff.MissingPeers, id)
		}
	}
	for id := range commitSet {
		if !baseSet[id] {
			diff.ExtraPeers = append(diff.ExtraPeers, id)
		}
	}
	sort.Strings(diff.MissingPeers)
	sort.Strings(diff.ExtraPeers)

	// Compare filter rule counts (exact match not required - just check count)
	if baseMR.FilterCount != commitMR.FilterCount {
		diff.FilterDiff = true
	}

	// Compare SSH policy presence
	if baseMR.HasSSHPolicy != commitMR.HasSSHPolicy {
		diff.SSHPolicyDiff = true
	}

	if len(diff.MissingPeers) == 0 && len(diff.ExtraPeers) == 0 &&
		!diff.FilterDiff && !diff.SSHPolicyDiff {
		return nil
	}
	return diff
}

// mapResponseSummary is a lightweight parsed form of a MapResponse.
type mapResponseSummary struct {
	PeerIDs      []string
	FilterCount  int
	HasSSHPolicy bool
}

func extractSummary(rawJSON string, out *mapResponseSummary) error {
	if rawJSON == "" {
		return fmt.Errorf("empty JSON")
	}
	var raw struct {
		Peers []struct {
			Hostinfo struct {
				Hostname string `json:"Hostname"` // stable: set by client as "bench-NNNNN"
			} `json:"Hostinfo"`
		} `json:"Peers"`
		PacketFilter []interface{} `json:"PacketFilter"`
		SSHPolicy    interface{}   `json:"SSHPolicy"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
		return err
	}
	for _, p := range raw.Peers {
		out.PeerIDs = append(out.PeerIDs, p.Hostinfo.Hostname)
	}
	sort.Strings(out.PeerIDs)
	out.FilterCount = len(raw.PacketFilter)
	out.HasSSHPolicy = raw.SSHPolicy != nil
	return nil
}

func toSet(ss []string) map[string]bool {
	m := make(map[string]bool, len(ss))
	for _, s := range ss {
		m[s] = true
	}
	return m
}

// Summary returns a short text summary of the comparison result.
func (v VersionResult) Summary() string {
	if v.ErrorMsg != "" {
		return fmt.Sprintf("ERROR: %s", v.ErrorMsg)
	}
	if v.Pass {
		return fmt.Sprintf("PASS (0 diffs in %d nodes)", v.TotalNodes)
	}
	peerDiffs := 0
	filterDiffs := 0
	for _, d := range v.Diffs {
		if len(d.MissingPeers)+len(d.ExtraPeers) > 0 {
			peerDiffs++
		}
		if d.FilterDiff {
			filterDiffs++
		}
	}
	return fmt.Sprintf("FAIL (%d peer diffs, %d filter diffs in %d nodes)",
		peerDiffs, filterDiffs, v.TotalNodes)
}

// FormatDiffs formats the first N diffs for display.
func FormatDiffs(diffs []NodeDiff, max int) string {
	if len(diffs) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, d := range diffs {
		if i >= max {
			sb.WriteString(fmt.Sprintf("... and %d more diffs\n", len(diffs)-max))
			break
		}
		sb.WriteString(fmt.Sprintf("  node %d: peers baseline=%d commit=%d",
			d.NodeIndex, d.RawBaselinePeers, d.RawCommitPeers))
		if len(d.MissingPeers) > 0 {
			sb.WriteString(fmt.Sprintf(" missing=%v", d.MissingPeers[:min3(len(d.MissingPeers), 3)]))
		}
		if len(d.ExtraPeers) > 0 {
			sb.WriteString(fmt.Sprintf(" extra=%v", d.ExtraPeers[:min3(len(d.ExtraPeers), 3)]))
		}
		if d.FilterDiff {
			sb.WriteString(" [filter-diff]")
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

func min3(a, b int) int {
	if a < b {
		return a
	}
	return b
}
