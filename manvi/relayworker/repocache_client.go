package relayworker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
)

const (
	// DefaultRepoCacheRedeemPath is the HMAC-authenticated repo-cache endpoint
	// redeemed by `manvi-review-worker` to obtain an ephemeral read-only checkout.
	DefaultRepoCacheRedeemPath = "/v1/repo-cache/redeem"

	// DefaultMaxCheckoutArchiveBytes caps total uncompressed bytes unpacked from
	// a repo-cache checkout archive (512 MiB).
	DefaultMaxCheckoutArchiveBytes int64 = 512 << 20

	// DefaultMaxCheckoutFiles caps total file/directory entries unpacked from a
	// repo-cache checkout archive.
	DefaultMaxCheckoutFiles = 100_000
)

// RedeemCheckoutRequest matches DevCouncil's `repocache.RedeemCheckoutRequest`
// wire contract.
type RedeemCheckoutRequest struct {
	LeaseToken      string `json:"lease_token"`
	InstallationID  int64  `json:"installation_id"`
	Owner           string `json:"owner"`
	Repo            string `json:"repo"`
	BaseSHA         string `json:"base_sha"`
	HeadSHA         string `json:"head_sha"`
	IncludeSnapshot bool   `json:"include_snapshot,omitempty"`
	DevMapVersion   string `json:"devmap_version,omitempty"`
	SchemaVersion   int    `json:"schema_version,omitempty"`
}

// RepoCacheClient redeems single-job checkout lease tokens against the
// sandboxed `devcouncil-repocache` service over HTTPS (or loopback HTTP in
// tests) without ever holding GitHub credentials.
type RepoCacheClient struct {
	BaseURL         string
	RedeemPath      string
	WorkerSecret    string
	HTTPClient      *http.Client
	Now             func() time.Time
	WorkDir         string
	MaxArchiveBytes int64
	MaxFiles        int
	DevMapVersion   string
	SchemaVersion   int
}

func (c *RepoCacheClient) resolveEndpoint() (string, string, error) {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return "", "", errors.New("repo-cache URL is not configured")
	}
	if !strings.HasPrefix(base, "https://") && !prgate.IsLoopbackHTTPURL(base) {
		return "", "", errors.New("repo-cache URL must use https://")
	}
	if strings.TrimSpace(c.WorkerSecret) == "" {
		return "", "", errors.New("repo-cache worker HMAC secret is not configured")
	}
	p := strings.TrimSpace(c.RedeemPath)
	if p == "" {
		p = DefaultRepoCacheRedeemPath
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return base + p, p, nil
}

// Preparer returns a CheckoutPreparer backed by this RepoCacheClient.
func (c *RepoCacheClient) Preparer() CheckoutPreparer {
	return c.PrepareCheckout
}

// PrepareCheckout redeems job.CheckoutLeaseToken against the repo-cache
// service, unpacks the read-only checkout (and optional BaseSHA DevMap
// snapshot) into an ephemeral job directory, verifies HEAD == job.HeadSHA with
// hardened git flags, and returns a cleanup function that deletes the directory.
func (c *RepoCacheClient) PrepareCheckout(ctx context.Context, job ReviewJob) (string, func(), error) {
	if c == nil {
		return "", nil, errors.New("repo-cache client is nil")
	}
	leaseToken := strings.TrimSpace(job.CheckoutLeaseToken)
	if leaseToken == "" {
		return "", nil, errors.New("review job is missing checkout_lease_token")
	}
	endpoint, path, err := c.resolveEndpoint()
	if err != nil {
		return "", nil, err
	}

	reqBody := RedeemCheckoutRequest{
		LeaseToken:      leaseToken,
		InstallationID:  job.InstallationID,
		Owner:           job.Owner,
		Repo:            job.Repo,
		BaseSHA:         job.BaseSHA,
		HeadSHA:         job.HeadSHA,
		IncludeSnapshot: strings.TrimSpace(c.DevMapVersion) != "" && c.SchemaVersion > 0,
		DevMapVersion:   strings.TrimSpace(c.DevMapVersion),
		SchemaVersion:   c.SchemaVersion,
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return "", nil, fmt.Errorf("marshal redeem checkout request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", nil, err
	}
	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ts := strconv.FormatInt(nowFn().Unix(), 10)
	sig := ComputeRelaySignature(strings.TrimSpace(c.WorkerSecret), http.MethodPost, path, ts, payload)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/gzip")
	httpReq.Header.Set("User-Agent", "manvi-review-worker")
	httpReq.Header.Set(HeaderAppTimestamp, ts)
	httpReq.Header.Set(HeaderAppSignature, sig)

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return "", nil, fmt.Errorf("redeem checkout lease: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(errBody))
		if msg != "" {
			return "", nil, fmt.Errorf("redeem checkout lease failed (HTTP %d): %s", resp.StatusCode, msg)
		}
		return "", nil, fmt.Errorf("redeem checkout lease failed (HTTP %d)", resp.StatusCode)
	}

	ephemeralDir, err := os.MkdirTemp(strings.TrimSpace(c.WorkDir), "manvi-review-job-*")
	if err != nil {
		return "", nil, fmt.Errorf("create ephemeral checkout dir: %w", err)
	}
	cleanup := func() {
		forceRemoveAllDir(ephemeralDir)
	}
	success := false
	defer func() {
		if !success {
			cleanup()
		}
	}()

	maxBytes := c.MaxArchiveBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxCheckoutArchiveBytes
	}
	maxFiles := c.MaxFiles
	if maxFiles <= 0 {
		maxFiles = DefaultMaxCheckoutFiles
	}

	if err := extractCheckoutTarGz(resp.Body, ephemeralDir, maxBytes, maxFiles); err != nil {
		return "", nil, fmt.Errorf("unpack checkout archive: %w", err)
	}

	actualHead, err := verifyCheckoutHead(ctx, ephemeralDir)
	if err != nil {
		return "", nil, fmt.Errorf("verify unpacked checkout HEAD: %w", err)
	}
	if !strings.EqualFold(actualHead, strings.TrimSpace(job.HeadSHA)) {
		return "", nil, fmt.Errorf("unpacked checkout HEAD mismatch: got %s, expected %s", actualHead, job.HeadSHA)
	}

	success = true
	return ephemeralDir, cleanup, nil
}

func extractCheckoutTarGz(r io.Reader, dstRoot string, maxBytes int64, maxFiles int) error {
	absRoot, err := filepath.Abs(dstRoot)
	if err != nil {
		return err
	}
	gz, err := gzip.NewReader(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return fmt.Errorf("open gzip stream: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var (
		totalBytes int64
		fileCount  int
	)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}
		fileCount++
		if fileCount > maxFiles {
			return fmt.Errorf("checkout archive exceeds max entry count (%d)", maxFiles)
		}

		name := filepath.ToSlash(hdr.Name)
		if name == "" || name == "." || name == "./" {
			continue
		}
		if strings.HasPrefix(name, "/") || strings.Contains(name, "\x00") {
			return fmt.Errorf("unsafe archive path %q", hdr.Name)
		}
		cleaned := filepath.Clean(filepath.FromSlash(name))
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) || filepath.IsAbs(cleaned) {
			return fmt.Errorf("archive path traversal %q", hdr.Name)
		}
		target := filepath.Join(absRoot, cleaned)
		rel, err := filepath.Rel(absRoot, target)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("archive path escapes root: %q", hdr.Name)
		}

		isMeta := isCheckoutMetaPath(cleaned)

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || totalBytes+hdr.Size > maxBytes {
				return fmt.Errorf("checkout archive exceeds max uncompressed size (%d bytes)", maxBytes)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			n, copyErr := io.Copy(f, io.LimitReader(tr, maxBytes-totalBytes+1))
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			totalBytes += n
			if totalBytes > maxBytes {
				return fmt.Errorf("checkout archive exceeds max uncompressed size (%d bytes)", maxBytes)
			}
			if !isMeta {
				// Enforce read-only permissions on untrusted repository source files.
				if err := os.Chmod(target, 0o444); err != nil {
					return err
				}
			}
		case tar.TypeSymlink:
			link := hdr.Linkname
			if link == "" || filepath.IsAbs(link) || strings.Contains(link, "\x00") {
				return fmt.Errorf("unsafe symlink target %q for %q", link, hdr.Name)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(target), filepath.FromSlash(link)))
			relLink, err := filepath.Rel(absRoot, resolved)
			if err != nil || relLink == ".." || strings.HasPrefix(relLink, ".."+string(os.PathSeparator)) {
				return fmt.Errorf("symlink %q escapes checkout root via %q", hdr.Name, link)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			if err := os.Symlink(link, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported tar entry type %d for %q", hdr.Typeflag, hdr.Name)
		}
	}
	return nil
}

func isCheckoutMetaPath(cleaned string) bool {
	s := filepath.ToSlash(cleaned)
	return s == ".git" || strings.HasPrefix(s, ".git/") ||
		s == ".devcouncil" || strings.HasPrefix(s, ".devcouncil/")
}

func verifyCheckoutHead(ctx context.Context, repoDir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "protocol.file.allow=never",
		"-c", "submodule.recurse=false",
		"rev-parse", "HEAD",
	)
	cmd.Dir = repoDir
	cmd.Env = []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	}
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TZ"} {
		if v := os.Getenv(key); v != "" {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func forceRemoveAllDir(root string) {
	if root == "" {
		return
	}
	if err := os.RemoveAll(root); err == nil {
		return
	}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700)
		} else {
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	_ = os.RemoveAll(root)
}
