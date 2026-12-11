package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTrustStoreCacheReusesUnchangedFileAndInvalidatesOnRevocationOrRemoval(t *testing.T) {
	trust := isolateTrust(t)
	root := t.TempDir()
	writeRootConfig(t, root, "mcp.json", "docs", w23Config(t, "docs", ""))

	m := NewManager(root)
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatalf("AutoDiscover: %v", err)
	}
	t.Cleanup(m.CloseAll)

	fp := Fingerprint(mustConfig(t, m, "docs"))
	writeTrust(t, trust, fp)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	info, err := os.Stat(trust)
	if err != nil {
		t.Fatalf("stat trust file: %v", err)
	}
	_, _, hasInode := fileStatIdentity(info)

	// First Client call reads mcp-trust.json once.
	c1, err := m.Client(ctx, "docs")
	if err != nil {
		t.Fatalf("first Client: %v", err)
	}
	if !c1.Alive() {
		t.Fatal("expected live client after first connect")
	}
	if reads := m.trustFileReadCount(); reads != 1 {
		t.Fatalf("expected 1 trust file read after first Client, got %d", reads)
	}

	// Repeated Client and CallTool calls reuse the cached trust store while
	// stat metadata is unchanged (on platforms exposing inode identity).
	for i := 0; i < 4; i++ {
		if _, err := m.Client(ctx, "docs"); err != nil {
			t.Fatalf("cached Client #%d: %v", i, err)
		}
		if _, err := m.CallTool(ctx, "docs", "ping", map[string]any{}); err != nil {
			t.Fatalf("cached CallTool #%d: %v", i, err)
		}
	}
	readsBeforeRevoke := m.trustFileReadCount()
	if hasInode && readsBeforeRevoke != 1 {
		t.Fatalf("expected trust store cache hits (still 1 file read), got %d", readsBeforeRevoke)
	}

	// Revoke authorization by rewriting mcp-trust.json with an empty list.
	// Advance mtime explicitly so even coarse filesystems observe a stat change.
	writeTrust(t, trust)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(trust, future, future)

	_, err = m.CallTool(ctx, "docs", "ping", map[string]any{})
	if err == nil {
		t.Fatal("expected CallTool to fail immediately after trust revocation")
	}
	if !strings.Contains(err.Error(), "was closed") {
		t.Fatalf("expected running server to be dropped on revocation, got: %v", err)
	}
	if reads := m.trustFileReadCount(); reads != readsBeforeRevoke+1 {
		t.Fatalf("expected trust file reload on modification (%d reads), got %d", readsBeforeRevoke+1, reads)
	}
	if c1.Alive() {
		t.Fatal("revoked client process is still alive")
	}

	// Re-authorize, connect again, then remove mcp-trust.json completely.
	writeTrust(t, trust, fp)
	future2 := future.Add(2 * time.Second)
	_ = os.Chtimes(trust, future2, future2)

	c2, err := m.Client(ctx, "docs")
	if err != nil {
		t.Fatalf("re-authorized Client: %v", err)
	}
	if err := os.Remove(trust); err != nil {
		t.Fatalf("removing trust file: %v", err)
	}

	_, err = m.Client(ctx, "docs")
	if err == nil {
		t.Fatal("expected Client to fail immediately when mcp-trust.json disappears")
	}
	if c2.Alive() {
		t.Fatal("client process remained alive after trust file removal")
	}
}

func TestTrustStoreCacheFailsClosedIfPathMovesInsideRepo(t *testing.T) {
	trust := isolateTrust(t)
	root := t.TempDir()
	writeRootConfig(t, root, "mcp.json", "docs", w23Config(t, "docs", ""))

	m := NewManager(root)
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatalf("AutoDiscover: %v", err)
	}
	t.Cleanup(m.CloseAll)

	fp := Fingerprint(mustConfig(t, m, "docs"))
	writeTrust(t, trust, fp)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := m.Client(ctx, "docs"); err != nil {
		t.Fatalf("initial authorized Client: %v", err)
	}

	// Point MANVI_MCP_TRUST_FILE inside the repository root; must fail closed.
	inRepoTrust := filepath.Join(root, "mcp-trust.json")
	writeTrust(t, inRepoTrust, fp)
	t.Setenv(TrustFileEnv, inRepoTrust)

	_, err := m.Client(ctx, "docs")
	if err == nil || !strings.Contains(err.Error(), "lies inside the repository") {
		t.Fatalf("expected fail-closed refusal for in-repo trust file, got: %v", err)
	}
}

func TestMaxConcurrentSurveysIsCappedAtFour(t *testing.T) {
	if maxConcurrentSurveys != 4 {
		t.Fatalf("maxConcurrentSurveys = %d, want 4", maxConcurrentSurveys)
	}
}
