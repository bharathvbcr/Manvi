package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func withEmptyStdinPipe(t *testing.T) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	orig := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = orig
		_ = r.Close()
	})
}

func TestServeAllowVerificationExecFlag(t *testing.T) {
	t.Run("help_documents_allow_verification_exec", func(t *testing.T) {
		var out, notes bytes.Buffer
		if err := serveCommandNotes(&out, &notes, registryWith(t, nil), []string{"--help"}); err != nil {
			t.Fatalf("serve --help: %v", err)
		}
		if !strings.Contains(out.String(), "--allow-verification-exec") {
			t.Fatalf("serve --help missing --allow-verification-exec:\n%s", out.String())
		}
	})

	t.Run("default_off_emits_no_opt_in_note", func(t *testing.T) {
		t.Setenv("MANVI_PR_REVIEW_SIGNING_KEY", "")
		t.Setenv("MANVI_PR_REVIEW_SIGNING_KEY_PATH", "")
		withEmptyStdinPipe(t)

		var out, notes bytes.Buffer
		if err := serveCommandNotes(&out, &notes, registryWith(t, nil), nil); err != nil {
			t.Fatalf("serve default: %v", err)
		}
		if strings.Contains(notes.String(), "--allow-verification-exec enabled") {
			t.Fatalf("expected verification exec off by default, got notes:\n%s", notes.String())
		}
	})

	t.Run("explicit_opt_in_emits_note", func(t *testing.T) {
		t.Setenv("MANVI_PR_REVIEW_SIGNING_KEY", "")
		t.Setenv("MANVI_PR_REVIEW_SIGNING_KEY_PATH", "")
		withEmptyStdinPipe(t)

		var out, notes bytes.Buffer
		if err := serveCommandNotes(&out, &notes, registryWith(t, nil), []string{"--allow-verification-exec"}); err != nil {
			t.Fatalf("serve --allow-verification-exec: %v", err)
		}
		if !strings.Contains(notes.String(), "--allow-verification-exec enabled") {
			t.Fatalf("expected opt-in note on stderr, got notes:\n%s", notes.String())
		}
	})
}
