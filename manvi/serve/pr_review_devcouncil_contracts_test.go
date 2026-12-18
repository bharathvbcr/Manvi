package serve

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

func TestParsePersonaResponsePreservesCategoryAndConfidence(t *testing.T) {
	raw := `{"summary":"checked","findings":[{"id":"f-1","severity":"major","path":"a.go","line":10,"quote":"return nil","summary":"missing check","category":"correctness","confidence":"high"}]}`
	summary, findings, err := parsePersonaResponse("correctness", raw)
	if err != nil {
		t.Fatalf("parsePersonaResponse failed: %v", err)
	}
	if summary != "checked" {
		t.Fatalf("got summary %q, want %q", summary, "checked")
	}
	if len(findings) != 1 {
		t.Fatalf("got %d findings, want 1", len(findings))
	}
	f := findings[0]
	if f.Quote != "return nil" || f.Persona != "correctness" || f.Category != "correctness" || f.Confidence != "high" {
		t.Fatalf("finding metadata not preserved: %+v", f)
	}
}

func TestWritePRImpactSectionRendersBlastImpactConfidence(t *testing.T) {
	var b strings.Builder
	v := prImpactView{
		report: PRDevMapImpact{
			Status:        PRDevMapImpactUsed,
			Since:         "aaaaaaa",
			IndexedHead:   "bbbbbbb",
			Depth:         3,
			Complete:      true,
			DirectCallers: PRImpactCount{Shown: 2, Total: 2},
		},
		directCallers: []mapclient.BlastImpact{
			{Distance: 1, FilePath: "a.go", QualifiedName: "pkg::HighConf", Confidence: 1.0},
			{Distance: 1, FilePath: "b.go", QualifiedName: "pkg::MediumConf", Confidence: 0.65},
		},
	}
	writePRImpactSection(&b, v, []string{"a.go", "b.go"})
	out := b.String()
	// 0.65 is below prLowConfidenceThreshold, so the annotation flags it as low.
	if !strings.Contains(out, "pkg::MediumConf  [low confidence 0.65]") {
		t.Fatalf("expected confidence annotation for <1.0 caller, got:\n%s", out)
	}
	if strings.Contains(out, "pkg::HighConf  [") {
		t.Fatalf("did not expect redundant confidence annotation for 1.0 caller, got:\n%s", out)
	}
}

func TestNewReviewRecordFieldsPopulateAndValidate(t *testing.T) {
	rec := dc.NewReviewRecord(
		"task-1",
		"pr-multi-persona-review",
		"commit-sha256:"+strings.Repeat("a", 64),
		strings.Repeat("b", 64),
		"manvi-serve",
		dc.ReviewRubric{Path: "rubric.md", SHA256: strings.Repeat("c", 64)},
		dc.ReviewIsolation{Probe: dc.IsolationPassed, Detail: "isolated"},
		[]dc.ReviewerRun{{ID: "r-1", Persona: "correctness", Model: "test", Status: dc.ReviewerCompleted}},
		[]dc.ReviewFinding{{
			ID:         "f-1",
			Severity:   dc.SeverityMajor,
			Summary:    "check error",
			Location:   "a.go:10",
			Quote:      "return nil",
			Persona:    "correctness",
			Category:   "correctness",
			Confidence: "high",
			Resolution: dc.ResolutionOpen,
		}},
		dc.VerdictPassed,
	)
	if rec.Schema != dc.ReviewRecordSchema || rec.Verdict != dc.VerdictPassed {
		t.Fatalf("unexpected record header: schema=%d verdict=%q", rec.Schema, rec.Verdict)
	}
	if len(rec.Findings) != 1 || rec.Findings[0].Quote != "return nil" || rec.Findings[0].Persona != "correctness" || rec.Findings[0].Category != "correctness" || rec.Findings[0].Confidence != "high" {
		t.Fatalf("unexpected finding metadata: %+v", rec.Findings)
	}
}
