// Package setup handles building headscale binaries for benchmarking.
package setup

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Commit describes one optimization commit.
type Commit struct {
	Number int
	SHA    string
	Short  string
}

// AllCommits lists the commits to benchmark. headscale-base (main branch)
// is always included as the baseline; these are the optimization commits.
var AllCommits = []Commit{
	{17, "87419442", "17"},
}

// CommitVersionName returns the bench version name for a commit.
func CommitVersionName(c Commit) string {
	return "commit-" + c.Short
}

// BuildBinaries cross-compiles headscale for baseline and commit-17.
func BuildBinaries(baseRepoDir, buildsDir string) error {
	if err := os.MkdirAll(buildsDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", buildsDir, err)
	}

	// Build baseline (main branch)
	baseOut := filepath.Join(buildsDir, "headscale-base")
	if _, err := os.Stat(baseOut); err != nil {
		fmt.Println("  Building headscale-base (main branch)...")
		if err := buildBinaryAtRef(baseRepoDir, baseOut, "main"); err != nil {
			return fmt.Errorf("build headscale-base: %w", err)
		}
		fmt.Println("  Built headscale-base")
	} else {
		fmt.Println("  headscale-base binary exists, skipping")
	}

	// Build commit-17 (latest perf/registration-optimizations)
	c17Out := filepath.Join(buildsDir, "headscale-commit-17")
	if _, err := os.Stat(c17Out); err != nil {
		fmt.Println("  Building commit-17 (perf/registration-optimizations HEAD)...")
		if err := buildBinaryAtRef(baseRepoDir, c17Out, "perf/registration-optimizations"); err != nil {
			return fmt.Errorf("build commit-17: %w", err)
		}
		fmt.Println("  Built commit-17")
	} else {
		fmt.Println("  commit-17 binary exists, skipping")
	}

	return nil
}

func buildBinaryAtRef(repoDir, outPath, ref string) error {
	// Stash, checkout, build, restore
	origRef, _ := gitCmd(repoDir, "rev-parse", "--abbrev-ref", "HEAD")

	if _, err := gitCmd(repoDir, "checkout", ref); err != nil {
		return fmt.Errorf("checkout %s: %w", ref, err)
	}
	defer func() {
		gitCmd(repoDir, "checkout", origRef)
	}()

	return buildBinary(repoDir, outPath)
}

func buildBinary(srcDir, outPath string) error {
	cmd := exec.Command("go", "build",
		"-o", outPath,
		"./cmd/headscale/",
	)
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(),
		"GOOS=linux",
		"GOARCH=amd64",
		"CGO_ENABLED=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go build: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

func gitCmd(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
