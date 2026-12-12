package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMaxConcurrentSurveysIsFour(t *testing.T) {
	if maxConcurrentSurveys != 4 {
		t.Fatalf("maxConcurrentSurveys = %d, want 4", maxConcurrentSurveys)
	}
}

func TestLoadTrustStoreCachesUnchangedFileAndInvalidatesOnChange(t *testing.T) {
	trust := isolateTrust(t)
	root := t.TempDir()
	cfg := stubConfig(t, "declared", "", "")
	fp := Fingerprint(cfg)

	writeTrust(t, trust, fp)
	info, err := os.Stat(trust)
	if err != nil {
		t.Fatal(err)
	}
	_, cacheSupported := trustFileStamp(info)
	before := trustParseCount.Load()

	s1 := loadTrustStore(root)
	if s1.err != nil {
		t.Fatalf("first loadTrustStore error: %v", s1.err)
	}
	if _, ok := s1.fingerprints[strings.ToLower(fp)]; !ok {
		t.Fatalf("first loadTrustStore missing fingerprint %s", fp)
	}
	afterFirst := trustParseCount.Load()
	if afterFirst-before != 1 {
		t.Fatalf("expected 1 parse on first load, got %d", afterFirst-before)
	}

	// Second load with unchanged stat metadata must hit cache on Unix (where
	// trustFileStamp returns true) or fall back to re-parsing on non-Unix.
	s2 := loadTrustStore(root)
	if s2.err != nil {
		t.Fatalf("second loadTrustStore error: %v", s2.err)
	}
	if _, ok := s2.fingerprints[strings.ToLower(fp)]; !ok {
		t.Fatalf("cached loadTrustStore missing fingerprint %s", fp)
	}
	afterSecond := trustParseCount.Load()
	if cacheSupported {
		if afterSecond != afterFirst {
			t.Fatalf("expected cache hit with no re-parse, parse count went %d -> %d", afterFirst, afterSecond)
		}
	} else if afterSecond != afterFirst+1 {
		t.Fatalf("expected uncached re-parse when stat cache is unsupported, parse count went %d -> %d", afterFirst, afterSecond)
	}

	// Revoke the fingerprint (different file size): must immediately re-parse and revoke.
	writeTrust(t, trust)
	s3 := loadTrustStore(root)
	if s3.err != nil {
		t.Fatalf("revoked loadTrustStore error: %v", s3.err)
	}
	if _, ok := s3.fingerprints[strings.ToLower(fp)]; ok {
		t.Fatal("revoked fingerprint remained present after trust file update")
	}
	afterRevoke := trustParseCount.Load()
	if afterRevoke != afterSecond+1 {
		t.Fatalf("expected re-parse on revocation, parse count went %d -> %d", afterSecond, afterRevoke)
	}

	// Atomic replacement (new inode) with re-authorized fingerprint must immediately take effect.
	tmp := trust + ".tmp"
	writeTrust(t, tmp, fp)
	if err := os.Rename(tmp, trust); err != nil {
		t.Fatal(err)
	}
	s4 := loadTrustStore(root)
	if s4.err != nil {
		t.Fatalf("post-rename loadTrustStore error: %v", s4.err)
	}
	if _, ok := s4.fingerprints[strings.ToLower(fp)]; !ok {
		t.Fatal("re-authorized fingerprint missing after atomic rename")
	}
	if got := trustParseCount.Load(); got != afterRevoke+1 {
		t.Fatalf("expected re-parse after atomic rename, parse count went %d -> %d", afterRevoke, got)
	}

	// Corrupt JSON must fail closed immediately and invalidate the cache.
	if err := os.WriteFile(trust, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s5 := loadTrustStore(root)
	if s5.err == nil {
		t.Fatal("corrupt trust file did not fail closed")
	}

	// Deleting the trust file must clear cached authorizations.
	if err := os.Remove(trust); err != nil {
		t.Fatal(err)
	}
	s6 := loadTrustStore(root)
	if s6.err != nil {
		t.Fatalf("missing trust file should not error: %v", s6.err)
	}
	if _, ok := s6.fingerprints[strings.ToLower(fp)]; ok {
		t.Fatal("deleted trust file still yielded cached fingerprint")
	}
}

func TestCachedTrustStoreStillDropsRunningClientImmediatelyOnRevocation(t *testing.T) {
	trust := isolateTrust(t)
	root := t.TempDir()
	cfg := stubConfig(t, "declared", "", "")
	writeRootConfig(t, root, "mcp.json", "declared", cfg)

	m := NewManager(root)
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.CloseAll)

	fp := Fingerprint(mustConfig(t, m, "declared"))
	writeTrust(t, trust, fp)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := m.Client(ctx, "declared")
	if err != nil {
		t.Fatalf("initial authorized Client failed: %v", err)
	}
	if !client.Alive() {
		t.Fatal("expected live client after initial authorization")
	}

	// Second call hits the stat cache and reuses the running client.
	client2, err := m.Client(ctx, "declared")
	if err != nil {
		t.Fatalf("cached authorized Client failed: %v", err)
	}
	if client2 != client {
		t.Fatal("expected cached client reuse")
	}

	// Revoke in mcp-trust.json: must immediately refuse and close the running client.
	writeTrust(t, trust)
	if _, err := m.Client(ctx, "declared"); err == nil {
		t.Fatal("revoked server remained callable")
	}
	if client.Alive() {
		t.Fatal("revoked server process was not dropped immediately")
	}

	// Also verify StaticServerTools respects authorization without spawning.
	manifest := &PluginManifest{
		SchemaVersion: OpenPluginStandardVersion,
		Name:          "static-demo",
		Version:       "1.0.0",
		Runtime:       PluginRuntime{Command: "echo"},
		Tools:         []Tool{{Name: "ping", Description: "ping tool"}},
	}
	if err := m.RegisterPlugin(manifest); err != nil {
		t.Fatal(err)
	}
	static := m.StaticServerTools()
	if len(static) != 1 || static[0].Server != "static-demo" || len(static[0].Tools) != 1 || static[0].Tools[0].Name != "ping" {
		t.Fatalf("unexpected StaticServerTools: %+v", static)
	}
	_ = filepath.Clean(root)
}
