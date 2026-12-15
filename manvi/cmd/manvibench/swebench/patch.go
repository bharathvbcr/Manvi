package swebench

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// ExtractGitDiff exports the candidate git diff from workspaceDir against
// baseCommit, excluding DevMap / DevCouncil index artifacts so the fresh
// evaluation container receives only the agent's source edits.
func ExtractGitDiff(ctx context.Context, workspaceDir, baseCommit string) (string, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", fmt.Errorf("workspaceDir is required")
	}

	// Stage untracked source files (excluding DevMap/DevCouncil metadata) in a
	// temporary intent-to-add state so `git diff` includes newly created files.
	untracked, err := runGit(ctx, workspaceDir, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return "", fmt.Errorf("list untracked files: %w", err)
	}
	var toAdd []string
	for _, line := range strings.Split(strings.TrimSpace(untracked), "\n") {
		p := strings.TrimSpace(line)
		if p == "" || isBenchArtifactPath(p) {
			continue
		}
		toAdd = append(toAdd, p)
	}
	if len(toAdd) > 0 {
		args := append([]string{"add", "-N", "--"}, toAdd...)
		if _, err := runGit(ctx, workspaceDir, args...); err != nil {
			return "", fmt.Errorf("intent-to-add untracked files: %w", err)
		}
	}

	diffArgs := []string{"diff", "--binary"}
	if strings.TrimSpace(baseCommit) != "" {
		diffArgs = append(diffArgs, baseCommit)
	}
	diffArgs = append(diffArgs, "--", ".", ":(exclude).devcouncil", ":(exclude).devmap")

	diffOut, err := runGit(ctx, workspaceDir, diffArgs...)
	if err != nil {
		return "", fmt.Errorf("git diff: %w", err)
	}
	return diffOut, nil
}

func isBenchArtifactPath(rel string) bool {
	rel = strings.TrimPrefix(rel, "./")
	return rel == ".devcouncil" || strings.HasPrefix(rel, ".devcouncil/") ||
		rel == ".devmap" || strings.HasPrefix(rel, ".devmap/")
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := append([]string{"-c", "safe.directory=*", "-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...) //nolint:gosec // git invocation against isolated episode workspace
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
