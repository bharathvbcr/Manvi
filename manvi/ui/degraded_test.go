package ui

import (
	"bytes"
	"strings"
	"testing"
)

func TestCaveatsSeparateOutcomesFromUnrunChecks(t *testing.T) {
	var buf bytes.Buffer
	r := NewRenderer(&buf, nil)
	r.Emit(Event{Kind: KindToolResult, Text: "done", Degraded: []string{"end-of-turn check failed", "secret_scan", "a note nobody knows"}})
	for _, want := range []string{
		"checks that did not run: secret_scan, a note nobody knows",
		"not a clean result: end-of-turn check failed",
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("missing %q:\n%s", want, buf.String())
		}
	}
}
