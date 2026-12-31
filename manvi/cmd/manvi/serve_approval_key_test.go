// SPDX-FileCopyrightText: 2026 Bharath Chandra Vaddaram
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"path/filepath"
	"testing"
)

func TestParseApprovalPublicKey(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	pub, ok := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	if !ok {
		t.Fatalf("unexpected public key type")
	}

	t.Run("standard base64", func(t *testing.T) {
		got, err := parseApprovalPublicKey(base64.StdEncoding.EncodeToString(pub))
		if err != nil {
			t.Fatalf("parseApprovalPublicKey(base64) failed: %v", err)
		}
		if !pub.Equal(got) {
			t.Fatalf("parsed key mismatch")
		}
	})

	t.Run("raw base64", func(t *testing.T) {
		got, err := parseApprovalPublicKey(base64.RawStdEncoding.EncodeToString(pub))
		if err != nil {
			t.Fatalf("parseApprovalPublicKey(raw base64) failed: %v", err)
		}
		if !pub.Equal(got) {
			t.Fatalf("parsed key mismatch")
		}
	})

	t.Run("hex", func(t *testing.T) {
		got, err := parseApprovalPublicKey(hex.EncodeToString(pub))
		if err != nil {
			t.Fatalf("parseApprovalPublicKey(hex) failed: %v", err)
		}
		if !pub.Equal(got) {
			t.Fatalf("parsed key mismatch")
		}
	})

	for _, bad := range []string{"", "   ", "not-a-key", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := parseApprovalPublicKey(bad); err == nil {
			t.Fatalf("expected error for invalid key %q", bad)
		}
	}
}

func TestApprovalKeyNeedsALedgerThatOutlivesTheServer(t *testing.T) {
	abs := t.TempDir()
	if got, err := approvalNonceLedgerPath("", abs); err != nil || got != filepath.Join(abs, "approval-nonces.json") {
		t.Fatalf("absolute state dir: %q, %v", got, err)
	}
	if got, err := approvalNonceLedgerPath(filepath.Join(abs, "n.json"), "state"); err != nil || got != filepath.Join(abs, "n.json") {
		t.Fatalf("flag: %q, %v", got, err)
	}
	for _, stateDir := range []string{"", "  ", ".devcouncil"} {
		if got, err := approvalNonceLedgerPath("", stateDir); err == nil {
			t.Fatalf("state dir %q was accepted as %q", stateDir, got)
		}
	}
}
