//go:build cgo

package gussetcheck

import (
	"context"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gussetfn"
)

func TestSelfTestProvesTheFirewall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := SelfTest(ctx); err != nil {
		t.Fatal(err)
	}
	// The shared handle still answers after the induced panic.
	if err := gussetfn.Check(ctx); err != nil {
		t.Fatalf("Check after SelfTest: %v", err)
	}
}

func TestMatchAny(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	matched, err := gussetfn.MatchAny(ctx, []string{"*.go", "*.rs"}, "main.go")
	if err != nil {
		t.Fatalf("MatchAny: %v", err)
	}
	if !matched {
		t.Fatal("expected match for main.go")
	}
}

func TestMatcherUsesGussetEngine(t *testing.T) {
	m := Matcher()
	if m == nil {
		t.Fatal("Matcher() returned nil on cgo unix build")
	}
	ok, err := m.MatchAny([]string{"*.go", "*.rs"}, "main.go")
	if err != nil || !ok {
		t.Fatalf("MatchAny = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = m.MatchAnyFold([]string{"*.pem"}, "keys/ID.PEM")
	if err != nil || !ok {
		t.Fatalf("MatchAnyFold = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = m.MatchAny([]string{"*.rs"}, "main.go")
	if err != nil || ok {
		t.Fatalf("MatchAny non-match = (%v, %v), want (false, nil)", ok, err)
	}
}
