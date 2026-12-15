package main

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

func TestLoadPRReviewSigningKeyFromEnv(t *testing.T) {
	t.Run("unset returns empty key", func(t *testing.T) {
		t.Setenv(prReviewSigningKeyFileEnv, "")
		keyID, priv, err := loadPRReviewSigningKeyFromEnv()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if keyID != "" || len(priv) != 0 {
			t.Fatalf("expected empty key when unset, got keyID=%q len=%d", keyID, len(priv))
		}
	})

	t.Run("loads valid 0600 key file", func(t *testing.T) {
		keyBytes, _, err := dc.GenerateSigningKey("prod-pr-review-2026")
		if err != nil {
			t.Fatalf("GenerateSigningKey: %v", err)
		}
		keyPath := filepath.Join(t.TempDir(), "pr-review.key.json")
		if err := os.WriteFile(keyPath, keyBytes, 0o600); err != nil {
			t.Fatalf("write key: %v", err)
		}
		t.Setenv(prReviewSigningKeyFileEnv, keyPath)

		keyID, priv, err := loadPRReviewSigningKeyFromEnv()
		if err != nil {
			t.Fatalf("loadPRReviewSigningKeyFromEnv: %v", err)
		}
		if keyID != "prod-pr-review-2026" {
			t.Fatalf("keyID = %q, want prod-pr-review-2026", keyID)
		}
		if len(priv) != ed25519.PrivateKeySize {
			t.Fatalf("priv len = %d, want %d", len(priv), ed25519.PrivateKeySize)
		}
	})

	t.Run("children do not inherit the key path", func(t *testing.T) {
		keyBytes, _, err := dc.GenerateSigningKey("prod-pr-review-env")
		if err != nil {
			t.Fatalf("GenerateSigningKey: %v", err)
		}
		keyPath := filepath.Join(t.TempDir(), "pr-review.key.json")
		if err := os.WriteFile(keyPath, keyBytes, 0o600); err != nil {
			t.Fatalf("write key: %v", err)
		}
		t.Setenv(prReviewSigningKeyFileEnv, keyPath)
		if _, _, err := loadPRReviewSigningKeyFromEnv(); err != nil {
			t.Fatalf("loadPRReviewSigningKeyFromEnv: %v", err)
		}
		// Every child of serve starts from childenv.Inherit (this process's
		// environment minus provider credentials), so the variable must be
		// gone from this process once the key is loaded: a managed agent that
		// is told where the signing key lives can read it and forge reviews.
		if v, ok := os.LookupEnv(prReviewSigningKeyFileEnv); ok {
			t.Fatalf("%s still set to %q after load", prReviewSigningKeyFileEnv, v)
		}
		for _, kv := range childenv.Inherit() {
			if strings.HasPrefix(kv, prReviewSigningKeyFileEnv+"=") {
				t.Fatalf("child environment carries %q", kv)
			}
		}
	})

	t.Run("rejects malformed key files", func(t *testing.T) {
		for name, body := range map[string]string{
			"not json":       "not a key",
			"bad base64":     `{"key_id":"prod","private_key":"%%%"}`,
			"short key":      `{"key_id":"prod","private_key":"AAAA"}`,
			"missing key_id": `{"private_key":"AAAA"}`,
			"empty file":     "",
		} {
			t.Run(name, func(t *testing.T) {
				keyPath := filepath.Join(t.TempDir(), "bad.key.json")
				if err := os.WriteFile(keyPath, []byte(body), 0o600); err != nil {
					t.Fatalf("write key: %v", err)
				}
				t.Setenv(prReviewSigningKeyFileEnv, keyPath)
				keyID, priv, err := loadPRReviewSigningKeyFromEnv()
				if err == nil {
					t.Fatalf("malformed key accepted: keyID=%q len=%d", keyID, len(priv))
				}
				if priv != nil {
					t.Fatalf("malformed key returned %d key bytes with error %v", len(priv), err)
				}
			})
		}
	})

	t.Run("rejects relative path", func(t *testing.T) {
		t.Setenv(prReviewSigningKeyFileEnv, "relative/pr-review.key.json")
		if _, _, err := loadPRReviewSigningKeyFromEnv(); err == nil {
			t.Fatalf("expected error for relative path")
		}
	})

	t.Run("rejects loose permissions on unix", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix mode test")
		}
		keyBytes, _, err := dc.GenerateSigningKey("prod-pr-review-loose")
		if err != nil {
			t.Fatalf("GenerateSigningKey: %v", err)
		}
		keyPath := filepath.Join(t.TempDir(), "loose.key.json")
		if err := os.WriteFile(keyPath, keyBytes, 0o644); err != nil {
			t.Fatalf("write key: %v", err)
		}
		if err := os.Chmod(keyPath, 0o644); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		t.Setenv(prReviewSigningKeyFileEnv, keyPath)

		if _, _, err := loadPRReviewSigningKeyFromEnv(); err == nil {
			t.Fatalf("expected error for 0644 key file")
		}
	})

	t.Run("rejects reserved ephemeral key id", func(t *testing.T) {
		keyBytes, _, err := dc.GenerateSigningKey("manvi-pr-review-ephemeral")
		if err != nil {
			t.Fatalf("GenerateSigningKey: %v", err)
		}
		keyPath := filepath.Join(t.TempDir(), "ephemeral.key.json")
		if err := os.WriteFile(keyPath, keyBytes, 0o600); err != nil {
			t.Fatalf("write key: %v", err)
		}
		t.Setenv(prReviewSigningKeyFileEnv, keyPath)

		_, _, err = loadPRReviewSigningKeyFromEnv()
		if err == nil || !strings.Contains(err.Error(), "manvi-pr-review-ephemeral") {
			t.Fatalf("expected ephemeral key ID rejection, got %v", err)
		}
	})
}
