package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

func TestIsSecretRelPathWinpathNormalization(t *testing.T) {
	secrets := []struct {
		rel   string
		isDir bool
	}{
		{".env::$DATA", false},
		{"id_rsa:stream", false},
		{"server.pem.", false},
		{"secrets./token", false},
		{"secrets.", true},
		{`secrets.\token`, false},
		{".env ", false},
		{"sub/server.pem::$DATA", false},
	}
	for _, tc := range secrets {
		if !isSecretRelPath(tc.rel, tc.isDir) {
			t.Errorf("isSecretRelPath(%q, isDir=%v) = false, want true", tc.rel, tc.isDir)
		}
	}

	benign := []struct {
		rel   string
		isDir bool
	}{
		{"notes/meeting:2026.txt", false},
		{"logs/2026:01:01.txt", false},
		{"src/main.go", false},
		{"docs", true},
	}
	for _, tc := range benign {
		if isSecretRelPath(tc.rel, tc.isDir) {
			t.Errorf("isSecretRelPath(%q, isDir=%v) = true, want false", tc.rel, tc.isDir)
		}
	}
}

func TestFindSecretPathsWinpathNormalization(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("NTFS forbids creating literal colon and trailing-dot filenames via os.WriteFile")
	}

	root := t.TempDir()
	writeTestFiles(t, root, map[string]string{
		".env::$DATA":            "SECRET=1\n",
		"id_rsa:stream":          "KEY=1\n",
		"server.pem.":            "PEM=1\n",
		"secrets./token":         "TOKEN=1\n",
		"notes/meeting:2026.txt": "benign meeting notes\n",
		"logs/2026:01:01.txt":    "benign log entry\n",
		"targets/real_env.txt":   "real\n",
		"targets/real_dir/a.txt": "realdir\n",
	})

	if err := os.Symlink(filepath.Join(root, "targets/real_env.txt"), filepath.Join(root, "link.pem.")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "targets/real_dir"), filepath.Join(root, "secrets:stream")); err != nil {
		t.Fatal(err)
	}

	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	wantFiles := []string{
		filepath.Join(realRoot, ".env::$DATA"),
		filepath.Join(realRoot, "id_rsa:stream"),
		filepath.Join(realRoot, "server.pem."),
		filepath.Join(realRoot, "targets/real_env.txt"),
	}
	slices.Sort(wantFiles)

	wantDirs := []string{
		filepath.Join(realRoot, "secrets."),
		filepath.Join(realRoot, "targets/real_dir"),
	}
	slices.Sort(wantDirs)

	ctx := context.Background()
	gotFiles, gotDirs, err := FindSecretPaths(ctx, root, nil)
	if err != nil {
		t.Fatalf("FindSecretPaths: %v", err)
	}
	if !slices.Equal(gotFiles, wantFiles) {
		t.Errorf("uncached FindSecretPaths files:\n got  %v\n want %v", gotFiles, wantFiles)
	}
	if !slices.Equal(gotDirs, wantDirs) {
		t.Errorf("uncached FindSecretPaths dirs:\n got  %v\n want %v", gotDirs, wantDirs)
	}

	cache := NewSecretPathCache()
	cache.Now = func() time.Time { return time.Now().Add(time.Hour) }
	cachedFiles, cachedDirs, _ := assertParityWithUncached(t, cache, root, nil)
	if !slices.Equal(cachedFiles, wantFiles) {
		t.Errorf("cached FindSecretPaths files:\n got  %v\n want %v", cachedFiles, wantFiles)
	}
	if !slices.Equal(cachedDirs, wantDirs) {
		t.Errorf("cached FindSecretPaths dirs:\n got  %v\n want %v", cachedDirs, wantDirs)
	}

	// Second call hits cache and must remain identical.
	assertParityWithUncached(t, cache, root, nil)
}
