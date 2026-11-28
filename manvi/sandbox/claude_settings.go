package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// ClaudeSandboxConfig describes the lane-scoped filesystem and network rules
// serialized into Claude Code's --settings JSON payload.
type ClaudeSandboxConfig struct {
	WorktreeRoot        string
	HomeDir             string
	RepoSecretFiles     []string
	RepoSecretDirs      []string
	AutoDiscoverSecrets bool
	GitRepoRoot         string
	GitDir              string
	GitCommonDir        string
	HooksPath           string
	GitPointerFile      bool
	AllowedDomains      []string
}

// ClaudeSettings is the deterministic JSON shape passed to Claude Code via
// --settings without reading or modifying ~/.claude/settings.json.
type ClaudeSettings struct {
	Sandbox ClaudeSandboxBlock `json:"sandbox"`
}

// ClaudeSandboxBlock maps directly to Claude Code's sandbox settings object.
type ClaudeSandboxBlock struct {
	Enabled           bool                    `json:"enabled"`
	FailIfUnavailable bool                    `json:"failIfUnavailable"`
	Filesystem        ClaudeFilesystemSandbox `json:"filesystem"`
	Network           ClaudeNetworkSandbox    `json:"network"`
}

// ClaudeFilesystemSandbox holds denyRead and denyWrite path lists.
type ClaudeFilesystemSandbox struct {
	DenyRead  []string `json:"denyRead"`
	DenyWrite []string `json:"denyWrite"`
}

// ClaudeNetworkSandbox holds allowed egress domains.
type ClaudeNetworkSandbox struct {
	AllowedDomains []string `json:"allowedDomains"`
}

// BuildClaudeSandboxSettings generates deterministic lane-scoped Claude Code
// sandbox settings JSON. It never reads or writes ~/.claude/settings.json and
// explicitly avoids blocking macOS Keychain paths.
func BuildClaudeSandboxSettings(ctx context.Context, cfg ClaudeSandboxConfig, m policy.Matcher) ([]byte, error) {
	if strings.TrimSpace(cfg.WorktreeRoot) == "" {
		return nil, errors.New("sandbox: worktree root is required for Claude sandbox settings")
	}
	realRoot, err := filepath.EvalSymlinks(cfg.WorktreeRoot)
	if err != nil {
		return nil, fmt.Errorf("sandbox: resolving worktree %s: %w", cfg.WorktreeRoot, err)
	}
	cfg.WorktreeRoot = realRoot

	if cfg.HomeDir == "" {
		if h, hErr := os.UserHomeDir(); hErr == nil {
			cfg.HomeDir = h
		}
	}
	if cfg.HomeDir != "" {
		if realHome, hErr := filepath.EvalSymlinks(cfg.HomeDir); hErr == nil {
			cfg.HomeDir = realHome
		} else {
			cfg.HomeDir = filepath.Clean(cfg.HomeDir)
		}
	}

	if cfg.GitDir == "" && cfg.GitCommonDir == "" {
		gb, gErr := ResolveGitBoundary(cfg.WorktreeRoot, cfg.HomeDir)
		if gErr == nil {
			cfg.GitRepoRoot = gb.RepoRoot
			cfg.GitDir = gb.GitDir
			cfg.GitCommonDir = gb.GitCommonDir
			cfg.HooksPath = gb.HooksPath
			cfg.GitPointerFile = gb.PointerFile
		}
	}
	if cfg.GitRepoRoot == "" {
		cfg.GitRepoRoot = cfg.WorktreeRoot
	}

	if cfg.AutoDiscoverSecrets && len(cfg.RepoSecretFiles) == 0 && len(cfg.RepoSecretDirs) == 0 {
		files, dirs, sErr := FindSecretPaths(ctx, cfg.WorktreeRoot, m)
		if sErr != nil {
			return nil, sErr
		}
		cfg.RepoSecretFiles = files
		cfg.RepoSecretDirs = dirs
	}

	denyRead := make([]string, 0)
	denyRead = append(denyRead, protectedHomePaths(cfg.HomeDir)...)
	denyRead = append(denyRead, cfg.RepoSecretFiles...)
	denyRead = append(denyRead, cfg.RepoSecretDirs...)
	denyRead = dedupeSortedNonNil(denyRead)

	// Explicitly verify macOS Keychain is never placed in denyRead.
	filteredRead := make([]string, 0, len(denyRead))
	for _, p := range denyRead {
		if strings.Contains(p, "Keychains") {
			continue
		}
		filteredRead = append(filteredRead, p)
	}

	gitDirs, gitFiles, _ := protectedGitPaths(WorkspaceSpec{
		WorktreeRoot:   cfg.WorktreeRoot,
		GitRepoRoot:    cfg.GitRepoRoot,
		GitDir:         cfg.GitDir,
		GitCommonDir:   cfg.GitCommonDir,
		HooksPath:      cfg.HooksPath,
		GitPointerFile: cfg.GitPointerFile,
	})
	denyWrite := dedupeSortedNonNil(append(gitDirs, gitFiles...))

	domains := make([]string, 0, len(cfg.AllowedDomains))
	for _, d := range cfg.AllowedDomains {
		clean := strings.TrimSpace(strings.ToLower(d))
		if clean != "" && clean != "*" {
			domains = append(domains, clean)
		}
	}
	domains = dedupeSortedNonNil(domains)

	payload := ClaudeSettings{
		Sandbox: ClaudeSandboxBlock{
			Enabled:           true,
			FailIfUnavailable: true,
			Filesystem: ClaudeFilesystemSandbox{
				DenyRead:  filteredRead,
				DenyWrite: denyWrite,
			},
			Network: ClaudeNetworkSandbox{
				AllowedDomains: domains,
			},
		},
	}
	return json.Marshal(payload)
}

// WriteClaudeSandboxSettingsFile writes settingsJSON to a lane-scoped file inside
// laneDir (never ~/.claude/settings.json) with 0600 permissions.
func WriteClaudeSandboxSettingsFile(laneDir string, settingsJSON []byte) (string, error) {
	if strings.TrimSpace(laneDir) == "" {
		return "", errors.New("sandbox: lane directory is required")
	}
	if err := os.MkdirAll(laneDir, 0o700); err != nil {
		return "", err
	}
	outPath := filepath.Join(laneDir, "claude-sandbox-settings.json")
	if err := os.WriteFile(outPath, settingsJSON, 0o600); err != nil {
		return "", err
	}
	return outPath, nil
}

func dedupeSortedNonNil(in []string) []string {
	out := dedupeSorted(in)
	if out == nil {
		return []string{}
	}
	return out
}
