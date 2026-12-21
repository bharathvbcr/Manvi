package sandbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestClaudePermissionPathPatternWindowsExtendedPaths(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{`\\?\C:\Users\alice\.ssh`, `//c/Users/alice/.ssh`},
		{`\\?\C:\Users\alice\.ssh\`, `//c/Users/alice/.ssh`},
		{`//?/C:/Users/alice/.ssh`, `//c/Users/alice/.ssh`},
		{`//?/d:/work/repo/`, `//d/work/repo`},
		{`C:\Users\alice\.ssh`, `//c/Users/alice/.ssh`},
		{`C:/Users/alice/.ssh`, `//c/Users/alice/.ssh`},
		{`\\?\UNC\server\share\.ssh`, `//server/share/.ssh`},
		{`/Users/alice/.ssh`, `//Users/alice/.ssh`},
		{`//Users/alice/.ssh`, `//Users/alice/.ssh`},
		{`relative/path`, `relative/path`},
		{``, ``},
	}
	for _, tc := range tests {
		if got := claudePermissionPathPattern(tc.in); got != tc.want {
			t.Errorf("claudePermissionPathPattern(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBuildClaudeSandboxSettings_PreservesRepoKeychainsSecrets(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}

	homeDir := filepath.Join(realBase, "home")
	keychainDir := filepath.Join(homeDir, "Library", "Keychains")
	repoDir := filepath.Join(realBase, "Keychains-app")
	repoKeychainsDir := filepath.Join(repoDir, "Keychains")

	for _, d := range []string{
		keychainDir,
		filepath.Join(repoDir, ".git", "hooks"),
		repoKeychainsDir,
	} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keychainDir, "login.keychain-db"), []byte("KEYCHAIN_OK"), 0o600); err != nil {
		t.Fatal(err)
	}

	repoKeychainsEnv := filepath.Join(repoKeychainsDir, ".env")
	if err := os.WriteFile(repoKeychainsEnv, []byte("SECRET_KEYCHAINS_SUBDIR=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoRootEnv := filepath.Join(repoDir, ".env")
	if err := os.WriteFile(repoRootEnv, []byte("SECRET_KEYCHAINS_APP=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	raw, err := BuildClaudeSandboxSettings(context.Background(), ClaudeSandboxConfig{
		WorktreeRoot: repoDir,
		HomeDir:      homeDir,
	}, nil)
	if err != nil {
		t.Fatalf("BuildClaudeSandboxSettings: %v", err)
	}

	var parsed ClaudeSettings
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal ClaudeSettings: %v", err)
	}

	// Both Keychains/.env and .../Keychains-app/.env must remain denied.
	for _, wantDenied := range []string{repoKeychainsEnv, repoRootEnv} {
		if !slices.Contains(parsed.Sandbox.Filesystem.DenyRead, wantDenied) {
			t.Errorf("denyRead dropped repo secret %q: denyRead=%v", wantDenied, parsed.Sandbox.Filesystem.DenyRead)
		}
		wantReadRule := "Read(" + claudePermissionPathPattern(wantDenied) + ")"
		if !slices.Contains(parsed.Permissions.Deny, wantReadRule) {
			t.Errorf("permissions.deny missing %q: deny=%v", wantReadRule, parsed.Permissions.Deny)
		}
	}

	// macOS <HomeDir>/Library/Keychains must never be placed in denyRead.
	if slices.Contains(parsed.Sandbox.Filesystem.DenyRead, keychainDir) {
		t.Errorf("denyRead must exclude macOS Keychain dir %q: denyRead=%v", keychainDir, parsed.Sandbox.Filesystem.DenyRead)
	}

	// Verify typed assembly explicitly strips <HomeDir>/Library/Keychains (and
	// its subpaths) from HomePaths without touching RepoSecretFiles/Dirs,
	// sibling directories with a Keychains prefix, or unrelated paths whose
	// parent contains "Keychains".
	keychainSibling := filepath.Join(homeDir, "Library", "KeychainsBackup", "secret")
	assembled := assembleClaudeDenyRead(claudeDenyReadInputs{
		HomeDir: homeDir,
		HomePaths: []string{
			filepath.Join(homeDir, ".ssh"),
			keychainDir,
			filepath.Join(keychainDir, "login.keychain-db"),
			keychainSibling,
		},
		RepoSecretFiles: []string{
			repoKeychainsEnv,
			"/Users/dev/Keychains-app/.env",
		},
		RepoSecretDirs: []string{
			filepath.Join(repoKeychainsDir, "secrets"),
		},
	})
	for _, want := range []string{
		filepath.Join(homeDir, ".ssh"),
		keychainSibling,
		repoKeychainsEnv,
		"/Users/dev/Keychains-app/.env",
		filepath.Join(repoKeychainsDir, "secrets"),
	} {
		if !slices.Contains(assembled, want) {
			t.Errorf("assembleClaudeDenyRead missing %q: got=%v", want, assembled)
		}
	}
	for _, unwanted := range []string{
		keychainDir,
		filepath.Join(keychainDir, "login.keychain-db"),
	} {
		if slices.Contains(assembled, unwanted) {
			t.Errorf("assembleClaudeDenyRead must exclude %q: got=%v", unwanted, assembled)
		}
	}

	// With an empty HomeDir, no home Keychains anchor exists, so paths remain intact.
	emptyHomeAssembled := assembleClaudeDenyRead(claudeDenyReadInputs{
		HomeDir:   "",
		HomePaths: []string{keychainDir},
	})
	if !slices.Contains(emptyHomeAssembled, keychainDir) {
		t.Errorf("assembleClaudeDenyRead with empty HomeDir should keep %q: got=%v", keychainDir, emptyHomeAssembled)
	}
}

func TestBuildClaudeSandboxSettings_SecretDiscoveryModeMergeAndExplicitOnly(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(homeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatal(err)
	}

	envFile := filepath.Join(repoDir, ".env")
	explicitFile := filepath.Join(repoDir, "custom-secret.txt")
	if err := os.WriteFile(envFile, []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(explicitFile, []byte("EXPLICIT=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Zero-value SecretDiscoveryMode (SecretDiscoveryMerge) must discover .env
	// even when explicit RepoSecretFiles are supplied.
	rawMerge, err := BuildClaudeSandboxSettings(context.Background(), ClaudeSandboxConfig{
		WorktreeRoot:    repoDir,
		HomeDir:         homeDir,
		RepoSecretFiles: []string{explicitFile},
	}, nil)
	if err != nil {
		t.Fatalf("BuildClaudeSandboxSettings(merge): %v", err)
	}
	var parsedMerge ClaudeSettings
	if err := json.Unmarshal(rawMerge, &parsedMerge); err != nil {
		t.Fatalf("unmarshal merge settings: %v", err)
	}
	for _, want := range []string{envFile, explicitFile} {
		if !slices.Contains(parsedMerge.Sandbox.Filesystem.DenyRead, want) {
			t.Errorf("merge mode denyRead missing %q: got %v", want, parsedMerge.Sandbox.Filesystem.DenyRead)
		}
		wantRule := "Read(" + claudePermissionPathPattern(want) + ")"
		if !slices.Contains(parsedMerge.Permissions.Deny, wantRule) {
			t.Errorf("merge mode permissions.deny missing %q: got %v", wantRule, parsedMerge.Permissions.Deny)
		}
	}

	// SecretDiscoveryExplicitOnly skips walking and enforces only explicit entries.
	rawExplicit, err := BuildClaudeSandboxSettings(context.Background(), ClaudeSandboxConfig{
		WorktreeRoot:        repoDir,
		HomeDir:             homeDir,
		RepoSecretFiles:     []string{explicitFile},
		SecretDiscoveryMode: SecretDiscoveryExplicitOnly,
	}, nil)
	if err != nil {
		t.Fatalf("BuildClaudeSandboxSettings(explicit_only): %v", err)
	}
	var parsedExplicit ClaudeSettings
	if err := json.Unmarshal(rawExplicit, &parsedExplicit); err != nil {
		t.Fatalf("unmarshal explicit_only settings: %v", err)
	}
	if !slices.Contains(parsedExplicit.Sandbox.Filesystem.DenyRead, explicitFile) {
		t.Errorf("explicit_only denyRead missing %q: got %v", explicitFile, parsedExplicit.Sandbox.Filesystem.DenyRead)
	}
	if slices.Contains(parsedExplicit.Sandbox.Filesystem.DenyRead, envFile) {
		t.Errorf("explicit_only denyRead unexpectedly discovered %q: got %v", envFile, parsedExplicit.Sandbox.Filesystem.DenyRead)
	}

	// Unknown SecretDiscoveryMode must fail closed with an explicit error.
	if _, err := BuildClaudeSandboxSettings(context.Background(), ClaudeSandboxConfig{
		WorktreeRoot:        repoDir,
		HomeDir:             homeDir,
		SecretDiscoveryMode: SecretDiscoveryMode("bogus"),
	}, nil); err == nil {
		t.Fatalf("expected error for unknown SecretDiscoveryMode")
	}
}
