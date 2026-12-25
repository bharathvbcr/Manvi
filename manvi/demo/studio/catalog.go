package studio

import (
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// Catalog is what the running program offers that this package cannot reach by
// itself: the slash commands and the settings, from the tables the real host
// answers with.
//
// Settings are drawn as given. A caller that wants a recording safe to publish
// passes the declared defaults, not values read from somebody's configuration.
type Catalog struct {
	HostCommands []tui.CommandSpec
	Settings     []tui.SettingSpec
}

// features is every thing the app can show that a segment has to exist for.
// It is a value so a test can add an invented member and see it reported.
type features struct {
	overlays []string
	kinds    []ui.Kind
	commands []string
	outcomes []string
	themes   []string
}

// featuresOf reads the real catalogues.
func featuresOf(cat Catalog) features {
	f := features{
		overlays: tui.OverlayNames(),
		outcomes: policyOutcomes(),
		themes:   themeNames(),
	}
	for _, k := range eventKinds() {
		if !k.WireOnly() {
			f.kinds = append(f.kinds, k)
		}
	}
	for _, c := range tui.BuiltinCommands() {
		f.commands = append(f.commands, c.Name)
	}
	for _, c := range cat.HostCommands {
		if !slices.Contains(f.commands, c.Name) {
			f.commands = append(f.commands, c.Name)
		}
	}
	return f
}

// eventKinds is every ui.Kind. The ui package exports the constants and no
// list, so a test reads its source and fails when the two differ.
func eventKinds() []ui.Kind {
	return []ui.Kind{
		ui.KindSessionStart, ui.KindTurnStart, ui.KindText, ui.KindReasoning,
		ui.KindToolStart, ui.KindToolResult, ui.KindApproval, ui.KindApprovalDone,
		ui.KindPolicy, ui.KindLease, ui.KindUsage, ui.KindTurnEnd, ui.KindReport,
		ui.KindError, ui.KindNotice, ui.KindHarnessMessage, ui.KindStepUsage,
		ui.KindVerifyReport, ui.KindDiagnostic, ui.KindStatus, ui.KindRunSummary,
	}
}

// policyOutcomes is the five answers a policy decision can end in.
func policyOutcomes() []string {
	return []string{"passed", "blocked", "granted", "demoted", "degraded"}
}

// themeNames is every palette the theme picker offers.
func themeNames() []string { return []string{"dark", "light", "terminal", "plain"} }

// ids lists the segment id each feature is shown by, in catalogue order.
func (f features) ids() []string {
	var out []string
	for _, n := range f.overlays {
		out = append(out, segmentID(spec.SegmentOverlay, n))
	}
	for _, n := range f.commands {
		out = append(out, segmentID(spec.SegmentCommand, n))
	}
	for _, k := range f.kinds {
		out = append(out, segmentID(spec.SegmentEvent, string(k)))
	}
	for _, n := range f.outcomes {
		out = append(out, segmentID(spec.SegmentPolicy, n))
	}
	for _, n := range f.themes {
		out = append(out, segmentID(spec.SegmentView, "theme-"+n))
	}
	return out
}

func segmentID(kind spec.SegmentKind, name string) string { return string(kind) + ":" + name }

// stageSegments is every scene that applies to this catalogue. A scene for a
// command, overlay or outcome the catalogue does not hold is left out: the real
// program would answer that command with "no command".
func stageSegments(f features, scenes map[string]scene, cat Catalog) []spec.Segment {
	offered := map[string]bool{}
	for _, id := range f.ids() {
		offered[id] = true
	}
	var out []spec.Segment
	for _, id := range sceneOrder() {
		sc := scenes[id]
		kind, _, _ := strings.Cut(id, ":")
		switch spec.SegmentKind(kind) {
		case spec.SegmentOverlay, spec.SegmentCommand, spec.SegmentPolicy:
			if !offered[id] {
				continue
			}
		}
		if sc.needsSettings && len(cat.Settings) == 0 {
			continue
		}
		out = append(out, spec.Segment{
			ID: id, Kind: spec.SegmentKind(kind), Title: sc.title, Summary: sc.summary,
			Labs: sc.labs, Fictional: true,
		})
	}
	return out
}

// uncovered is the features no segment shows.
func uncovered(f features, segments []spec.Segment) []string {
	shown := map[string]bool{}
	for _, s := range segments {
		shown[s.ID] = true
	}
	var out []string
	for _, id := range f.ids() {
		if !shown[id] {
			out = append(out, id)
		}
	}
	return out
}

// Uncovered lists the features in the real catalogues that no segment shows,
// as the segment id each would have. Empty means the studio covers them all.
func Uncovered(cat Catalog) []string {
	f := featuresOf(cat)
	return uncovered(f, stageSegments(f, scenes(), cat))
}
