package relayworker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func buildTestGitRepoArchive(t *testing.T) (archiveBytes []byte, baseSHA, headSHA string) {
	t.Helper()
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "--quiet")
	if err := os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package app\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go")
	runGit("commit", "-m", "base")
	baseSHA = runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package app\nfunc Hello() { println(\"ok\") }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go")
	runGit("commit", "-m", "head")
	headSHA = runGit("rev-parse", "HEAD")

	// Include an optional BaseSHA devmap.sqlite snapshot under .devcouncil/.
	if err := os.MkdirAll(filepath.Join(repoDir, ".devcouncil"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".devcouncil", "devmap.sqlite"), []byte("SQLite format 3\x00test"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(repoDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || path == repoDir {
			return walkErr
		}
		rel, err := filepath.Rel(repoDir, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			_ = f.Close()
			return copyErr
		}
		return nil
	})
	if err != nil {
		t.Fatalf("tar repo: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), baseSHA, headSHA
}

func TestRepoCacheClientPrepareCheckoutRedeemReadOnlyAndCleanup(t *testing.T) {
	archiveBytes, baseSHA, headSHA := buildTestGitRepoArchive(t)
	const workerSecret = "worker-repocache-hmac-secret"
	const validLease = "lease-token-valid-123"
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ts := r.Header.Get(HeaderAppTimestamp)
		sig := r.Header.Get(HeaderAppSignature)
		if !VerifyRelaySignature(workerSecret, r.Method, r.URL.Path, ts, body, sig) {
			http.Error(w, "invalid_signature", http.StatusUnauthorized)
			return
		}
		var req RedeemCheckoutRequest
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "invalid_json", http.StatusBadRequest)
			return
		}
		if req.LeaseToken != validLease {
			http.Error(w, "invalid_lease_token", http.StatusUnauthorized)
			return
		}
		if req.InstallationID != 77 {
			http.Error(w, "tenant_mismatch", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(archiveBytes)
	}))
	defer srv.Close()

	client := &RepoCacheClient{
		BaseURL:       srv.URL,
		WorkerSecret:  workerSecret,
		Now:           func() time.Time { return now },
		WorkDir:       t.TempDir(),
		DevMapVersion: "devmap 1.0.0",
		SchemaVersion: 30,
	}

	job := ReviewJob{
		JobID:              "job-1",
		InstallationID:     77,
		Owner:              "acme",
		Repo:               "payments",
		BaseSHA:            baseSHA,
		HeadSHA:            headSHA,
		CheckoutLeaseToken: validLease,
	}

	checkoutPath, cleanup, err := client.PrepareCheckout(context.Background(), job)
	if err != nil {
		t.Fatalf("PrepareCheckout: %v", err)
	}
	if checkoutPath == "" || cleanup == nil {
		t.Fatalf("expected non-empty checkoutPath and cleanup func")
	}

	// Verify working-tree file exists and is read-only (0444).
	appInfo, err := os.Stat(filepath.Join(checkoutPath, "app.go"))
	if err != nil {
		t.Fatalf("stat app.go: %v", err)
	}
	if appInfo.Mode().Perm()&0o222 != 0 {
		t.Fatalf("expected read-only working tree file, got mode %o", appInfo.Mode().Perm())
	}

	// Verify optional BaseSHA DevMap snapshot was unpacked.
	if _, err := os.Stat(filepath.Join(checkoutPath, ".devcouncil", "devmap.sqlite")); err != nil {
		t.Fatalf("expected unpacked .devcouncil/devmap.sqlite: %v", err)
	}

	// Cleanup must delete the ephemeral checkout directory completely.
	cleanup()
	if _, err := os.Stat(checkoutPath); !os.IsNotExist(err) {
		t.Fatalf("expected cleanup to delete ephemeral dir %s, stat err=%v", checkoutPath, err)
	}

	// Missing lease token must fail closed.
	noLeaseJob := job
	noLeaseJob.CheckoutLeaseToken = ""
	if _, _, err := client.PrepareCheckout(context.Background(), noLeaseJob); err == nil {
		t.Fatalf("expected error when checkout_lease_token is missing")
	}

	// Cross-tenant rejection (HTTP 403) must fail closed.
	crossTenantJob := job
	crossTenantJob.InstallationID = 999
	if _, _, err := client.PrepareCheckout(context.Background(), crossTenantJob); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("expected HTTP 403 error on cross-tenant lease, got %v", err)
	}

	// Expired/tampered lease rejection (HTTP 401) must fail closed.
	badLeaseJob := job
	badLeaseJob.CheckoutLeaseToken = "tampered-lease"
	if _, _, err := client.PrepareCheckout(context.Background(), badLeaseJob); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("expected HTTP 401 error on invalid lease, got %v", err)
	}
}

func TestExtractCheckoutTarGzRejectsPathTraversalAndEscapingSymlink(t *testing.T) {
	makeArchive := func(hdr *tar.Header, content []byte) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if len(content) > 0 {
			if _, err := tw.Write(content); err != nil {
				t.Fatal(err)
			}
		}
		_ = tw.Close()
		_ = gz.Close()
		return buf.Bytes()
	}

	traversal := makeArchive(&tar.Header{
		Name:     "../escape.txt",
		Mode:     0o644,
		Size:     4,
		Typeflag: tar.TypeReg,
	}, []byte("evil"))
	if err := extractCheckoutTarGz(bytes.NewReader(traversal), t.TempDir(), 1<<20, 100); err == nil {
		t.Fatalf("expected path traversal archive to be rejected")
	}

	escapingSymlink := makeArchive(&tar.Header{
		Name:     "link",
		Mode:     0o777,
		Typeflag: tar.TypeSymlink,
		Linkname: "../../etc/passwd",
	}, nil)
	if err := extractCheckoutTarGz(bytes.NewReader(escapingSymlink), t.TempDir(), 1<<20, 100); err == nil {
		t.Fatalf("expected escaping symlink archive to be rejected")
	}
}
