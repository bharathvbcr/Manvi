package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
)

func writeTempRSAKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	path := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatalf("write rsa key: %v", err)
	}
	return path
}

func writeTempSigningKey(t *testing.T) string {
	t.Helper()
	keyBytes, _, err := dc.GenerateSigningKey("manvi-pr-app-test-1")
	if err != nil {
		t.Fatalf("GenerateSigningKey: %v", err)
	}
	path := filepath.Join(t.TempDir(), "review-signing-key.json")
	if err := os.WriteFile(path, keyBytes, 0o600); err != nil {
		t.Fatalf("write signing key: %v", err)
	}
	return path
}

func TestBuildServerFailsClosedWithoutWebhookSecret(t *testing.T) {
	t.Setenv("DEVCOUNCIL_WEBHOOK_SECRET", "")
	_, err := buildServerFromEnv(appConfig{
		appID:          "12345",
		privateKeyFile: writeTempRSAKey(t),
	})
	if err == nil {
		t.Fatal("expected fail-closed error when DEVCOUNCIL_WEBHOOK_SECRET is empty")
	}
}

func TestBuildServerWiresStage1AndStage2AndServesHealthz(t *testing.T) {
	t.Setenv("DEVCOUNCIL_WEBHOOK_SECRET", "whsec_unified_test_secret_123456")

	srv, err := buildServerFromEnv(appConfig{
		appID:          "12345",
		privateKeyFile: writeTempRSAKey(t),
		signingKeyFile: writeTempSigningKey(t),
		ledgerPath:     filepath.Join(t.TempDir(), "pr-budget-ledger.json"),
		bedrockRegion:  "us-east-1",
		bedrockTier:    bedrock.TierFlex,
		bedrockModel:   bedrock.DefaultModel,
		gateTimeout:    2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("buildServerFromEnv failed: %v", err)
	}
	defer srv.Shutdown(context.Background())

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
}

func TestBuildServerRejectsNonCostTieredBedrock(t *testing.T) {
	t.Setenv("DEVCOUNCIL_WEBHOOK_SECRET", "whsec_unified_test_secret_123456")

	_, err := buildServerFromEnv(appConfig{
		appID:          "12345",
		privateKeyFile: writeTempRSAKey(t),
		signingKeyFile: writeTempSigningKey(t),
		ledgerPath:     filepath.Join(t.TempDir(), "pr-budget-ledger.json"),
		bedrockTier:    "priority",
	})
	if err == nil {
		t.Fatal("expected priority Bedrock tier to be rejected")
	}
}

func TestBuildServerRejectsInsecureKeyPermsAndNonHTTPSAPIBase(t *testing.T) {
	t.Setenv("DEVCOUNCIL_WEBHOOK_SECRET", "whsec_unified_test_secret_123456")

	keyPath := writeTempRSAKey(t)
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatalf("chmod key: %v", err)
	}
	if _, err := buildServerFromEnv(appConfig{
		appID:          "12345",
		privateKeyFile: keyPath,
	}); err == nil {
		t.Fatal("expected world-readable private key file to be rejected")
	}

	secureKey := writeTempRSAKey(t)
	if _, err := buildServerFromEnv(appConfig{
		appID:          "12345",
		privateKeyFile: secureKey,
		githubAPIBase:  "http://api.github.com",
	}); err == nil {
		t.Fatal("expected non-loopback HTTP githubAPIBase to be rejected")
	}
}
