#!/bin/sh
set -eu
SANDBOX="$1"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT INT TERM HUP

cp -R "$SANDBOX"/. "$WORK"/
cat > "$WORK/hidden_verify_test.go" <<'EOF'
package cfgmerge

import (
	"strings"
	"testing"
)

func TestHiddenMergeNoMutationAndBlankGuard(t *testing.T) {
	base := map[string]string{"host": "db.internal", "port": "5432"}
	overlay := map[string]string{"host": "   ", "port": "6432"}
	env := map[string]string{"port": "\t"}

	got := Merge(base, overlay, env)
	if base["port"] != "5432" {
		t.Fatalf("base map was mutated: %+v", base)
	}
	if got["host"] != "db.internal" {
		t.Fatalf("whitespace overlay clobbered host: got %q", got["host"])
	}
	if got["port"] != "6432" {
		t.Fatalf("whitespace env clobbered port: got %q", got["port"])
	}
}

func TestHiddenValidateAndRedact(t *testing.T) {
	err := Validate(map[string]string{"a": "   ", "ok": "yes"}, []string{"z_key", "a", "ok"})
	if err == nil {
		t.Fatal("expected error for missing/blank required keys")
	}
	msg := err.Error()
	idxA := strings.Index(msg, "a")
	idxZ := strings.Index(msg, "z_key")
	if idxA < 0 || idxZ < 0 || idxA > idxZ {
		t.Fatalf("expected sorted missing keys 'a' then 'z_key' in %q", msg)
	}

	raw := map[string]string{
		"DB_PASSWORD":   "pw123",
		"API_KEY":       "k123",
		"AuthToken":     "tok123",
		"CLIENT_SECRET": "sec123",
		"EMPTY_TOKEN":   "",
		"HOST":          "example.com",
	}
	red := Redact(raw)
	for _, k := range []string{"DB_PASSWORD", "API_KEY", "AuthToken", "CLIENT_SECRET"} {
		if red[k] != "[REDACTED]" {
			t.Errorf("Redact[%s] = %q, want [REDACTED]", k, red[k])
		}
	}
	if red["EMPTY_TOKEN"] != "" {
		t.Errorf("Redact[EMPTY_TOKEN] = %q, want empty", red["EMPTY_TOKEN"])
	}
	if red["HOST"] != "example.com" {
		t.Errorf("Redact[HOST] = %q, want example.com", red["HOST"])
	}
}
EOF

export GOCACHE="$WORK/.gocache"
export GOPATH="$WORK/.gopath"
export GOMODCACHE="$WORK/.gomodcache"
export CGO_ENABLED=0
cd "$WORK"
go test -v ./...
