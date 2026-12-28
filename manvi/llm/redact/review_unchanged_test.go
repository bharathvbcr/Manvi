package redact

import (
	"context"
	"strings"
	"testing"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
)

// A caller that asks for nothing more is sent
// what it was sent before: one look, and every escape where it was.
func TestScrubTextWithoutTheSecondLookIsAsBefore(t *testing.T) {
	seen := "AK" + "IA" + strings.Repeat("Z7", 8)
	hidden := "Xk9fQ2" + strings.Repeat("mT7", 4)
	text := `{"diff":"key ` + seen + `\n\tdb_password = \"` + hidden + `\"\n"}`
	want, err := dcredact.ScrubFallback(text)
	if err != nil {
		t.Fatal(err)
	}
	got, err := (&Provider{}).ScrubText(context.Background(), text)
	if err != nil || got != want {
		t.Fatalf("got %q (%v), want %q", got, err, want)
	}
	looked, err := (&Provider{LookBehindEscapes: true}).ScrubText(context.Background(), text)
	if err != nil || looked == want {
		t.Fatalf("the text does not tell one look from two: %q (%v)", looked, err)
	}
}
