package sandbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuildClaudeSandboxSettings_PreservesRepoKeychainsSecrets(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	repoRoot := filepath.Join(realBase, "repo")
	keychainsDir := filepath.Join(repoRoot, "Keychains")
	homeDir := filepath.Join(realBase, "home")
	homeKeychainsDir := filepath.Join(homeDir, "Library", "Keychains")
	for _, d := range []string{keychainsDir, homeKeychainsDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	repoKeychainsEnv := filepath.Join(keychainsDir, ".env")
	if err := os.WriteFile(repoKeychainsEnv, []byte("REPO_KEYCHAIN_SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeKeychainsDir, "login.keychain-db"), []byte("KEYCHAIN_OK\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	raw, err := BuildClaudeSandboxSettings(context.Background(), ClaudeSandboxConfig{
		WorktreeRoot:        repoRoot,
		HomeDir:             homeDir,
		AutoDiscoverSecrets: true,
	}, nil)
	if err != nil {
		t.Fatalf("BuildClaudeSandboxSettings: %v", err)
	}

	var parsed ClaudeSettings
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	if !slices.Contains(parsed.Sandbox.Filesystem.DenyRead, repoKeychainsEnv) {
		t.Errorf("Sandbox.Filesystem.DenyRead missing %q: %v", repoKeychainsEnv, parsed.Sandbox.Filesystem.DenyRead)
	}

	wantPat := claudePermissionPathPattern(repoKeychainsEnv)
	for _, wantRule := range []string{
		"Read(" + wantPat + ")",
		"Edit(" + wantPat + ")",
		"Read(" + wantPat + "/**)",
		"Edit(" + wantPat + "/**)",
	} {
		if !slices.Contains(parsed.Permissions.Deny, wantRule) {
			t.Errorf("Permissions.Deny missing %q: %v", wantRule, parsed.Permissions.Deny)
		}
	}

	for _, p := range parsed.Sandbox.Filesystem.DenyRead {
		if p == homeKeychainsDir || strings.HasPrefix(p, homeKeychainsDir+string(filepath.Separator)) {
			t.Errorf("home Keychains path must never be placed in DenyRead: %q", p)
		}
	}
}

func TestIsHomeKeychainsPath(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "Users", "alice")
	cases := []struct {
		name string
		home string
		path string
		want bool
	}{
		{
			name: "exact home Keychains dir",
			home: home,
			path: filepath.Join(home, "Library", "Keychains"),
			want: true,
		},
		{
			name: "file inside home Keychains dir",
			home: home,
			path: filepath.Join(home, "Library", "Keychains", "login.keychain-db"),
			want: true,
		},
		{
			name: "sibling dir with Keychains prefix",
			home: home,
			path: filepath.Join(home, "Library", "KeychainsBackup", "secret"),
			want: false,
		},
		{
			name: "repo Keychains path outside home",
			home: home,
			path: filepath.Join(string(filepath.Separator), "workspace", "repo", "Keychains", ".env"),
			want: false,
		},
		{
			name: "repo Keychains path inside home",
			home: home,
			path: filepath.Join(home, "src", "repo", "Keychains", ".env"),
			want: false,
		},
		{
			name: "empty home dir",
			home: "",
			path: filepath.Join(home, "Library", "Keychains"),
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isHomeKeychainsPath(tc.home, tc.path); got != tc.want {
				t.Errorf("isHomeKeychainsPath(%q, %q) = %v, want %v", tc.home, tc.path, got, tc.want)
			}
		})
	}
}
