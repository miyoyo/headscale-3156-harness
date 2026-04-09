// Package report generates the final benchmark comparison report.
package report

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hsbench/harness/pkg/compare"
	"github.com/hsbench/harness/pkg/results"
)

// VersionStats holds combined stats for one version.
type VersionStats struct {
	Version    string
	Stats      results.RegistrationStats
	Comparison compare.VersionResult
}

// Generate reads all result databases and writes report.md to resultsDir.
func Generate(resultsDir string, versions []string) error {
	var allStats []VersionStats

	for _, ver := range versions {
		db, err := results.OpenForVersion(resultsDir, ver)
		if err != nil {
			allStats = append(allStats, VersionStats{Version: ver,
				Comparison: compare.VersionResult{Version: ver, ErrorMsg: err.Error()}})
			continue
		}
		stats, _ := db.GetStats()
		db.Close()

		var cmp compare.VersionResult
		if ver == "headscale-base" {
			cmp = compare.VersionResult{Version: ver, Pass: true, TotalNodes: stats.Count}
		} else {
			cmp = compare.Compare(resultsDir, resultsDir, ver)
		}

		allStats = append(allStats, VersionStats{Version: ver, Stats: stats, Comparison: cmp})
	}

	report := buildReport(allStats)
	outPath := filepath.Join(resultsDir, "report.md")
	return os.WriteFile(outPath, []byte(report), 0o644)
}

func buildReport(all []VersionStats) string {
	var sb strings.Builder
	now := time.Now().Format("2006-01-02 15:04:05")

	sb.WriteString("# Headscale Registration Optimization Benchmark Report\n\n")
	sb.WriteString(fmt.Sprintf("Generated: %s\n\n", now))

	// Correctness table
	sb.WriteString("## Correctness Summary\n\n")
	sb.WriteString("```\n")
	sb.WriteString(fmt.Sprintf("%-35s  %-8s  %s\n", "Version", "Result", "Details"))
	sb.WriteString(strings.Repeat("-", 80) + "\n")
	for _, vs := range all {
		result := "PASS"
		if !vs.Comparison.Pass {
			result = "FAIL"
		}
		if vs.Comparison.ErrorMsg != "" {
			result = "ERROR"
		}
		details := vs.Comparison.Summary()
		sb.WriteString(fmt.Sprintf("%-35s  %-8s  %s\n", vs.Version, result, details))
	}
	sb.WriteString("```\n\n")

	// Performance table
	sb.WriteString("## Performance Summary\n\n")
	sb.WriteString("```\n")
	header := fmt.Sprintf("%-35s  %8s %8s %8s  %8s %8s  %8s  %7s",
		"Version", "Reg P50", "Reg P95", "Reg P99", "Map P50", "Map P95", "TotalSec", "Fail")
	sb.WriteString(header + "\n")
	sb.WriteString(strings.Repeat("-", len(header)) + "\n")

	var baseline *VersionStats
	for i := range all {
		if all[i].Version == "headscale-base" {
			baseline = &all[i]
			break
		}
	}

	for _, vs := range all {
		st := vs.Stats
		delta := ""
		if baseline != nil && vs.Version != "headscale-base" && baseline.Stats.TotalSec > 0 {
			pct := (baseline.Stats.TotalSec - st.TotalSec) / baseline.Stats.TotalSec * 100
			if pct > 0 {
				delta = fmt.Sprintf(" (+%.1f%% faster)", pct)
			} else {
				delta = fmt.Sprintf(" (%.1f%% slower)", -pct)
			}
		}
		sb.WriteString(fmt.Sprintf("%-35s  %8d %8d %8d  %8d %8d  %8.1f  %7d%s\n",
			vs.Version,
			st.RegP50, st.RegP95, st.RegP99,
			st.MapP50, st.MapP95,
			st.TotalSec, st.Failures,
			delta,
		))
	}
	sb.WriteString("```\n\n")
	sb.WriteString("*All times in milliseconds. Reg = registration time, Map = first map response time.*\n\n")

	// Diff details for failing versions
	sb.WriteString("## Correctness Diff Details\n\n")
	anyFail := false
	for _, vs := range all {
		if !vs.Comparison.Pass && vs.Comparison.ErrorMsg == "" && len(vs.Comparison.Diffs) > 0 {
			anyFail = true
			sb.WriteString(fmt.Sprintf("### %s\n\n```\n", vs.Version))
			sb.WriteString(compare.FormatDiffs(vs.Comparison.Diffs, 10))
			sb.WriteString("```\n\n")
		}
	}
	if !anyFail {
		sb.WriteString("All tested versions passed correctness checks.\n\n")
	}

	return sb.String()
}
