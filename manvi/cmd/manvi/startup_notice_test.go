package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/ui"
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
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureYolo); err != nil {
		t.Fatal(err)
	}
	names := weakenedNames(reg)
	found := false
	for _, n := range names {
		if strings.HasPrefix(n, flags.HarnessPosture+"="+flags.PostureYolo) {
			found = true
		}
	}
	if !found {
		t.Fatalf("weakened = %v, want an entry starting %s=%s", names, flags.HarnessPosture, flags.PostureYolo)
	}
}

// TestThePickerShowsWhatTheGateObeys: under the default dev posture
// policy.file.mode is stored "enforce" and obeyed as "advisory". The picker
// read the stored value, so it marked the gate at its safest while it only
// reported.
func TestThePickerShowsWhatTheGateObeys(t *testing.T) {
	for _, posture := range []string{"", flags.PostureYolo, flags.PostureStrict} {
		var settings map[string]string
		if posture != "" {
			settings = map[string]string{flags.HarnessPosture: posture}
		}
		reg := registryWith(t, settings)
		h := &harnessHost{reg: reg}
		for _, s := range h.Settings() {
			switch s.Key {
			case flags.PolicyFileMode, flags.PolicyCommandMode, flags.PolicyHardRules:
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
		if s.Key == flags.PolicyFileMode && (s.Value != flags.ModeAdvisory || s.AtSafest) {
			t.Errorf("default posture: %s = %s, at safest %v; want advisory and relaxed", s.Key, s.Value, s.AtSafest)
		}
	}
}

func TestPlanIndexRefreshFoldsLongErrorIntoDetail(t *testing.T) {
	longErr := errors.New("repo map degraded: source tree differs from the indexed generation; rebuild or drain watcher edits; partial: call extraction did not cover the whole corpus: 0 file(s) failed to parse, 15 recovered by pattern")
	plan := planIndexRefresh(nil, longErr, nil)
	if !plan.Build || plan.Kind != ui.KindNotice {
		t.Fatalf("plan = %+v, want Build=true Kind=KindNotice", plan)
	}
	if strings.Contains(plan.Text, "call extraction") {
		t.Fatalf("long error leaked into headline Text: %q", plan.Text)
	}
	if !strings.Contains(plan.Detail, "call extraction") {
		t.Fatalf("long error missing from foldable Detail: %q", plan.Detail)
	}
}
