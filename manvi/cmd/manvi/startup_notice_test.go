package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	dcflags "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/flagreg"
)

// TestTheRefreshReportSaysTheGraphWasRewritten. A session that was told
// "rewriting the code graph in the background" was then told "index already
// current … nothing to rebuild", which read as the rewrite having been skipped.
// refreshIndex always rewrites the artifacts, so both describing lines say so.
func TestTheRefreshReportSaysTheGraphWasRewritten(t *testing.T) {
	report := &devmap.BuildReport{Stats: map[string]any{
		"unchanged": true, "files": float64(4321), "generation": float64(6264),
	}}
	if line := describeIndex(report); strings.Contains(line, "nothing to rebuild") {
		t.Errorf("headline = %q: the artifacts are rewritten after it, so something was", line)
	}
	ev := refreshedEvent(report)
	if !strings.Contains(ev.Text, "4321") || !strings.Contains(ev.Text, "code graph rewritten") {
		t.Errorf("text = %q, want the file count and that the graph was rewritten", ev.Text)
	}
	if !strings.Contains(ev.Text, "new session") {
		t.Errorf("text = %q: the pointer to open a new session was dropped", ev.Text)
	}
	if ev.Kind != ui.KindReport {
		t.Errorf("kind = %q, want a report for a clean build", ev.Kind)
	}
}

// TestTheSessionBannerCanTellThePostureEntryApart. The TUI banner drops the
// weakened entry for the posture because it states the posture in words, and
// it recognises the entry by its key. This pins the KEY=VALUE shape that
// recognition depends on.
func TestTheSessionBannerCanTellThePostureEntryApart(t *testing.T) {
	reg := newTestRegistry(t)
	if err := reg.Set(flagreg.Human, dcflags.HarnessPosture, dcflags.PostureYolo); err != nil {
		t.Fatal(err)
	}
	names := weakenedNames(reg)
	found := false
	for _, n := range names {
		if strings.HasPrefix(n, dcflags.HarnessPosture+"="+dcflags.PostureYolo) {
			found = true
		}
	}
	if !found {
		t.Fatalf("weakened = %v, want an entry starting %s=%s", names, dcflags.HarnessPosture, dcflags.PostureYolo)
	}
}

// TestThePickerShowsWhatTheGateObeys: under the default dev posture
// policy.file.mode is stored "enforce" and obeyed as "advisory". The picker
// read the stored value, so it marked the gate at its safest while it only
// reported.
func TestThePickerShowsWhatTheGateObeys(t *testing.T) {
	for _, posture := range []string{"", dcflags.PostureYolo, dcflags.PostureStrict} {
		var settings map[string]string
		if posture != "" {
			settings = map[string]string{dcflags.HarnessPosture: posture}
		}
		reg := registryWith(t, settings)
		h := &harnessHost{reg: reg}
		for _, s := range h.Settings() {
			switch s.Key {
			case dcflags.PolicyFileMode, dcflags.PolicyCommandMode, dcflags.PolicyHardRules:
			default:
				continue
			}
			want, err := effectiveFlagValue(reg, s.Key)
			if err != nil {
				t.Fatal(err)
			}
			if s.Value != want.Raw || s.Origin != string(want.Origin) {
				t.Errorf("posture %q: %s = %s (%s), the gate obeys %s (%s)",
					posture, s.Key, s.Value, s.Origin, want.Raw, want.Origin)
			}
		}
	}
	for _, s := range (&harnessHost{reg: newTestRegistry(t)}).Settings() {
		if s.Key == dcflags.PolicyFileMode && (s.Value != dcflags.ModeAdvisory || s.AtSafest) {
			t.Errorf("default posture: %s = %s, at safest %v; want advisory and relaxed", s.Key, s.Value, s.AtSafest)
		}
	}
}
