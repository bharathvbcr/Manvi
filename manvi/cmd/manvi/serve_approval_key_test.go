// SPDX-FileCopyrightText: 2026 Bharath Chandra Vaddaram
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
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
