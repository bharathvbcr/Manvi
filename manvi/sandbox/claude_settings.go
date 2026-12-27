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
	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
)

// ClaudeSandboxConfig describes the lane-scoped filesystem and network rules
// serialized into Claude Code's --settings JSON payload.
type ClaudeSandboxConfig struct {
	WorktreeRoot    string
	HomeDir         string
	RepoSecretFiles []string
	RepoSecretDirs  []string
	// DenyWorktreeWrites adds WorktreeRoot to the paths sandboxed commands may
	// not write, for a run that only reads. Temporary folders stay writable.
	DenyWorktreeWrites  bool
	SecretDiscoveryMode SecretDiscoveryMode
	SecretWalk          SecretWalkOptions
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
	Sandbox     ClaudeSandboxBlock     `json:"sandbox"`
	Permissions ClaudePermissionsBlock `json:"permissions"`
}

// ClaudeSandboxBlock maps directly to Claude Code's sandbox settings object.
type ClaudeSandboxBlock struct {
	Enabled                  bool                    `json:"enabled"`
	FailIfUnavailable        bool                    `json:"failIfUnavailable"`
	AllowUnsandboxedCommands bool                    `json:"allowUnsandboxedCommands"`
	Filesystem               ClaudeFilesystemSandbox `json:"filesystem"`
	Network                  ClaudeNetworkSandbox    `json:"network"`
}

// ClaudePermissionsBlock restricts built-in Claude Code tools outside the Bash
// sandbox (Read, Edit, WebFetch) and prevents enabling bypass permissions mode.
// Per https://code.claude.com/docs/en/permissions, absolute paths in Read(...)
// and Edit(...) rules use a double leading `//` (a single `/` is relative).
type ClaudePermissionsBlock struct {
	DisableBypassPermissionsMode string   `json:"disableBypassPermissionsMode"`
	Deny                         []string `json:"deny"`
}

// ClaudeFilesystemSandbox holds denyRead and denyWrite path lists.
type ClaudeFilesystemSandbox struct {
	DenyRead  []string `json:"denyRead"`
	DenyWrite []string `json:"denyWrite"`
	// Disabled is set, to false, only beside a denial that must not be switched
	// off by the operator's own settings.
	Disabled *bool `json:"disabled,omitempty"`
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

	if err := cfg.SecretDiscoveryMode.Validate(); err != nil {
		return nil, err
	}
	if cfg.SecretDiscoveryMode == SecretDiscoveryMerge {
		files, dirs, sErr := discoverWorkspaceSecrets(ctx, cfg.WorktreeRoot, cfg.GitRepoRoot, m, cfg.SecretWalk)
		if sErr != nil {
			return nil, sErr
		}
		cfg.RepoSecretFiles = mergeSecretPaths(cfg.RepoSecretFiles, files)
		cfg.RepoSecretDirs = mergeSecretPaths(cfg.RepoSecretDirs, dirs)
	}

	filteredRead := assembleClaudeDenyRead(claudeDenyReadInputs{
		HomeDir:         cfg.HomeDir,
		HomePaths:       protectedHomePaths(cfg.HomeDir),
		RepoSecretFiles: cfg.RepoSecretFiles,
		RepoSecretDirs:  cfg.RepoSecretDirs,
	})

	gitDirs, gitFiles := protectedGitPaths(WorkspaceSpec{
		WorktreeRoot:   cfg.WorktreeRoot,
		GitRepoRoot:    cfg.GitRepoRoot,
		GitDir:         cfg.GitDir,
		GitCommonDir:   cfg.GitCommonDir,
		HooksPath:      cfg.HooksPath,
		GitPointerFile: cfg.GitPointerFile,
	})
	denyWrite := dedupeSortedNonNil(append(gitDirs, gitFiles...))
	var filesystemDisabled *bool
	if cfg.DenyWorktreeWrites {
		denyWrite = dedupeSortedNonNil(append(denyWrite, cfg.WorktreeRoot))
		filesystemDisabled = new(bool)
	}

	domains := make([]string, 0, len(cfg.AllowedDomains))
	for _, d := range cfg.AllowedDomains {
		clean := strings.TrimSpace(strings.ToLower(d))
		if clean != "" && clean != "*" {
			domains = append(domains, clean)
		}
	}
	domains = dedupeSortedNonNil(domains)

	knownSecretFiles := make(map[string]bool, len(cfg.RepoSecretFiles))
	for _, f := range cfg.RepoSecretFiles {
		knownSecretFiles[f] = true
	}
	knownGitFiles := make(map[string]bool, len(gitFiles))
	for _, f := range gitFiles {
		knownGitFiles[f] = true
	}
	permDeny := buildClaudePermissionDenyRules(filteredRead, knownSecretFiles, denyWrite, knownGitFiles, domains)

	payload := ClaudeSettings{
		Sandbox: ClaudeSandboxBlock{
			Enabled:                  true,
			FailIfUnavailable:        true,
			AllowUnsandboxedCommands: false,
			Filesystem: ClaudeFilesystemSandbox{
				DenyRead:  filteredRead,
				DenyWrite: denyWrite,
				Disabled:  filesystemDisabled,
			},
			Network: ClaudeNetworkSandbox{
				AllowedDomains: domains,
			},
		},
		Permissions: ClaudePermissionsBlock{
			DisableBypassPermissionsMode: "disable",
			Deny:                         permDeny,
		},
	}
	return json.Marshal(payload)
}

// ClaudeInspectAdditions is what an inspect run adds over a sandbox the
// operator configured: the strict values and the Edit rules of the settings
// BuildClaudeSandboxSettings makes for a run that only reads.
func ClaudeInspectAdditions(ctx context.Context, root string) ([]byte, error) {
	raw, err := BuildClaudeSandboxSettings(ctx, ClaudeSandboxConfig{WorktreeRoot: root, DenyWorktreeWrites: true}, nil)
	if err != nil {
		return nil, err
	}
	var full ClaudeSettings
	if err := json.Unmarshal(raw, &full); err != nil {
		return nil, fmt.Errorf("sandbox: reading the built Claude settings: %w", err)
	}
	edits := make([]string, 0, len(full.Permissions.Deny))
	for _, rule := range full.Permissions.Deny {
		if strings.HasPrefix(rule, "Edit(") {
			edits = append(edits, rule)
		}
	}
	return json.Marshal(map[string]any{
		"sandbox": map[string]any{
			"failIfUnavailable":        full.Sandbox.FailIfUnavailable,
			"allowUnsandboxedCommands": full.Sandbox.AllowUnsandboxedCommands,
			"filesystem": map[string]any{
				"denyWrite": full.Sandbox.Filesystem.DenyWrite,
				"disabled":  false,
			},
		},
		"permissions": map[string]any{
			"disableBypassPermissionsMode": full.Permissions.DisableBypassPermissionsMode,
			"deny":                         edits,
		},
	})
}

type claudeDenyReadInputs struct {
	HomeDir         string
	HomePaths       []string
	RepoSecretFiles []string
	RepoSecretDirs  []string
}

// assembleClaudeDenyRead filters exact macOS Keychain paths out of HomePaths
// before merging untouched repository secret files and directories.
func assembleClaudeDenyRead(in claudeDenyReadInputs) []string {
	var keychainDir string
	if strings.TrimSpace(in.HomeDir) != "" {
		keychainDir = filepath.Clean(filepath.Join(in.HomeDir, "Library", "Keychains"))
	}

	denyRead := make([]string, 0, len(in.HomePaths)+len(in.RepoSecretFiles)+len(in.RepoSecretDirs))
	for _, p := range in.HomePaths {
		clean := filepath.Clean(p)
		if keychainDir != "" && (clean == keychainDir || strings.HasPrefix(clean, keychainDir+string(filepath.Separator))) {
			continue
		}
		denyRead = append(denyRead, p)
	}
	denyRead = append(denyRead, in.RepoSecretFiles...)
	denyRead = append(denyRead, in.RepoSecretDirs...)
	return dedupeSortedNonNil(denyRead)
}

func buildClaudePermissionDenyRules(
	denyRead []string,
	knownReadFiles map[string]bool,
	denyWrite []string,
	knownWriteFiles map[string]bool,
	allowedDomains []string,
) []string {
	rules := make([]string, 0, len(denyRead)*2+len(denyWrite)*2+1)
	for _, p := range denyRead {
		pat := claudePermissionPathPattern(p)
		if pat == "" {
			continue
		}
		rules = append(rules, "Read("+pat+"/**)", "Edit("+pat+"/**)")
		if isLikelyClaudeFilePath(p, knownReadFiles) {
			rules = append(rules, "Read("+pat+")", "Edit("+pat+")")
		}
	}
	for _, p := range denyWrite {
		pat := claudePermissionPathPattern(p)
		if pat == "" {
			continue
		}
		rules = append(rules, "Edit("+pat+"/**)")
		if isLikelyClaudeFilePath(p, knownWriteFiles) {
			rules = append(rules, "Edit("+pat+")")
		}
	}
	if len(allowedDomains) == 0 {
		rules = append(rules, "WebFetch")
	}
	return dedupeSortedNonNil(rules)
}

func claudePermissionPathPattern(p string) string {
	stripped := winpath.StripNamespacePrefix(strings.TrimSpace(p))
	if stripped == "" {
		return ""
	}
	// Per https://code.claude.com/docs/en/permissions, on Windows paths are
	// normalized to POSIX form before matching: C:\Users\alice (and its
	// extended-length, Win32 device, or NT object manager forms such as
	// \\?\C:\Users\alice, \\.\C:\Users\alice, or \??/C:/Users/alice) becomes
	// /c/Users/alice, so the absolute rule for it is //c/Users/alice. Emitted
	// as C:/Users/alice it had no leading slash, which the same table reads as
	// relative to the current directory, so no deny rule matched the path it
	// named.
	if drive, rest, ok := winpath.SplitDrivePrefix(stripped); ok {
		restNorm := strings.TrimRight(strings.ReplaceAll(rest, `\`, "/"), "/")
		return "//" + strings.ToLower(string(drive)) + restNorm
	}
	norm := strings.TrimRight(filepath.ToSlash(stripped), "/")
	if strings.HasPrefix(stripped, `\\`) || strings.HasPrefix(stripped, `//`) {
		norm = strings.TrimRight(strings.ReplaceAll(stripped, `\`, "/"), "/")
	}
	if norm == "" {
		return ""
	}
	if strings.HasPrefix(norm, "//") {
		return norm
	}
	if strings.HasPrefix(norm, "/") {
		// Per https://code.claude.com/docs/en/permissions, a single leading `/`
		// in Read(...)/Edit(...) rules is relative to the settings file;
		// absolute filesystem paths require double leading `//`.
		return "/" + norm
	}
	return norm
}

func isLikelyClaudeFilePath(p string, knownFiles map[string]bool) bool {
	if knownFiles[p] {
		return true
	}
	norm := strings.TrimRight(filepath.ToSlash(p), "/")
	for _, suffix := range []string{
		"/config",
		"/commondir",
		"/config.worktree",
		"/.netrc",
		"/.git-credentials",
		"/.docker/config.json",
		"/.npmrc",
		"/.cargo/credentials.toml",
		"/.pypirc",
		"/.codex/auth.json",
	} {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	if st, err := os.Lstat(p); err == nil && !st.IsDir() {
		return true
	}
	return false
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
