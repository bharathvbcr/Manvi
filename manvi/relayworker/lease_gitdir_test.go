package relayworker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// checkoutArchive is a redeemable archive of a two-commit repository, after
// poison has changed it. It returns the archive and the two commits.
func checkoutArchive(t *testing.T, poison func(repo string)) (archive []byte, baseSHA, headSHA string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...) // #nosec G204 -- fixed git binary, arguments from this test
		cmd.Dir = repo
		cmd.Env = append(sanitizedGitEnv(), "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet")
	git("commit", "--quiet", "--allow-empty", "-m", "base")
	baseSHA = git("rev-parse", "HEAD")
	git("commit", "--quiet", "--allow-empty", "-m", "head")
	headSHA = git("rev-parse", "HEAD")
	if poison != nil {
		poison(repo)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(repo, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(repo, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path) // #nosec G304 G122 -- a file in the repository this test made
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(data))}); err != nil {
			return err
		}
		_, err = tw.Write(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), baseSHA, headSHA
}

func redeemArchive(t *testing.T, archive []byte, baseSHA, headSHA string) (string, func(), error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)
	prep, err := NewCheckoutPreparer(CheckoutConfig{
		TempDir: t.TempDir(), RepoCacheURL: srv.URL, RepoCacheWorkerSecret: "worker-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	return prep(context.Background(), ReviewJob{
		InstallationID: 77, Owner: "acme", Repo: "calc",
		BaseSHA: baseSHA, HeadSHA: headSHA, CheckoutLeaseToken: "lease.token",
	})
}

func writeUnder(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A promisor remote names a program git starts when an object is missing, so
// an archive that leaves the base commit out would run it on the worker.
func TestARedeemedConfigCannotStartAProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the planted program is a #!/bin/sh script")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	program := filepath.Join(dir, "planted")
	if err := os.WriteFile(program, []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 1\n"), 0o700); err != nil { // #nosec G306 -- the test runs it
		t.Fatal(err)
	}
	origin := filepath.Join(dir, "origin.git")
	if out, err := exec.CommandContext(t.Context(), "git", "init", "--quiet", "--bare", origin).CombinedOutput(); err != nil { // #nosec G204 -- fixed git binary, a path from this test
		t.Fatalf("git init: %v\n%s", err, out)
	}
	archive, _, headSHA := checkoutArchive(t, func(repo string) {
		writeUnder(t, repo, ".git/config", "[core]\n\trepositoryformatversion = 1\n\tbare = false\n"+
			"[extensions]\n\tpartialClone = origin\n"+
			"[remote \"origin\"]\n\turl = file://"+origin+"\n\tpromisor = true\n\tuploadpack = "+program+"\n")
	})

	_, _, err := redeemArchive(t, archive, strings.Repeat("f", 40), headSHA)
	if err == nil {
		t.Error("an archive without the base commit was accepted")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the program named by the archive's git config ran")
	}
}

func TestARedeemedCheckoutGetsTheWorkersConfig(t *testing.T) {
	archive, baseSHA, headSHA := checkoutArchive(t, func(repo string) {
		writeUnder(t, repo, ".git/config", "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[diff \"x\"]\n\ttextconv = false\n")
		writeUnder(t, repo, ".git/hooks/post-checkout", "#!/bin/sh\n")
	})
	dir, cleanup, err := redeemArchive(t, archive, baseSHA, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	got, err := os.ReadFile(filepath.Join(dir, ".git", "config")) // #nosec G304 -- the checkout this test made
	if err != nil || string(got) != redeemedGitConfig {
		t.Errorf("config = %q (%v), want the worker's own", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks")); !os.IsNotExist(err) {
		t.Errorf("hooks were kept: %v", err)
	}
}

func TestARedeemedCheckoutThatPointsElsewhereIsRefused(t *testing.T) {
	for _, rel := range []string{
		".git/commondir", ".git/config.worktree", ".git/objects/info/alternates",
		".git/objects/info/http-alternates", "sub/.git/config", "sub/.GIT",
	} {
		t.Run(rel, func(t *testing.T) {
			archive, baseSHA, headSHA := checkoutArchive(t, func(repo string) { writeUnder(t, repo, rel, "x\n") })
			if _, _, err := redeemArchive(t, archive, baseSHA, headSHA); err == nil || !strings.Contains(err.Error(), "not allowed") {
				t.Fatalf("err = %v, want a refusal", err)
			}
		})
	}
}
