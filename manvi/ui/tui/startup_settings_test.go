package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// TestSeveralQualificationsGetARowEach. The index report carried three
// caveats, each a sentence with commas of its own, and they were joined with
// ", " into one paragraph: nobody could tell where one ended. Each is now its
// own row, and every word of each is still drawn.
func TestSeveralQualificationsGetARowEach(t *testing.T) {
	th := Dark()
	items := []string{
		"1697 edge(s) in the graph name an endpoint that is not a node in it",
		"the producer dropped 457 node(s) whose ids duplicated another's",
		"the producer dropped 5791 duplicate edge(s) before writing",
	}
	e := &Entry{Event: ui.Event{Kind: ui.KindNotice, Text: "index current", Degraded: items}}
	lines := e.Lines(th, 120)
	got := lineText(lines)
	if strings.Contains(got, items[0]+", "+items[1]) {
		t.Fatalf("the caveats were joined into one paragraph:\n%s", got)
	}
	bullet := th.Glyphs().Bullet + " "
	for _, item := range items {
		found := false
		for _, l := range lines {
			text := strings.TrimSpace(l.Text())
			if strings.HasPrefix(text, bullet) && strings.Contains(text, item) {
				found = true
			}
		}
		if !found {
			t.Errorf("%q is not on a row of its own:\n%s", item, got)
		}
	}
	if !strings.Contains(got, "checks that did not run:") {
		t.Errorf("the label was dropped:\n%s", got)
	}

	// One item stays beside its label, as it always was.
	one := &Entry{Event: ui.Event{Kind: ui.KindNotice, Text: "x", Degraded: []string{"secret_scan"}}}
	if got := lineText(one.Lines(th, 90)); !strings.Contains(got, "checks that did not run: secret_scan") {
		t.Errorf("a single caveat left its label's row:\n%s", got)
	}
}

// TestTheSessionBannerSaysThePostureOnce. The banner states a relaxed posture
// in a sentence; the weakened list then said "harness.posture=dev (default)"
// again beneath a headline of its own. Other relaxed settings are still named.
func TestTheSessionBannerSaysThePostureOnce(t *testing.T) {
	th := Dark()
	posture := flags.HarnessPosture + "=dev (default)"
	other := "policy.file.mode=advisory (override)"
	e := &Entry{Event: ui.Event{
		Kind: ui.KindSessionStart, Posture: "dev", Model: "m",
		Weakened: []string{posture, other},
	}}
	got := lineText(e.Lines(th, 120))
	if strings.Contains(got, posture) {
		t.Errorf("the banner repeated the posture it had just stated:\n%s", got)
	}
	if !strings.Contains(got, "still block") {
		t.Errorf("the posture sentence is missing:\n%s", got)
	}
	if !strings.Contains(got, other) {
		t.Errorf("a relaxed setting other than the posture went unnamed:\n%s", got)
	}

	// Under a strict posture nothing states it, so a recorded relaxation of
	// it is named.
	strict := &Entry{Event: ui.Event{Kind: ui.KindSessionStart, Posture: "strict", Weakened: []string{posture}}}
	if got := lineText(strict.Lines(th, 120)); !strings.Contains(got, posture) {
		t.Errorf("a strict banner hid the record of a relaxed posture:\n%s", got)
	}
}

// TestTheBannerStillFeedsTheStatusBar. Moving the weakened list onto the
// opening event must not cost the bar its record of it.
func TestTheBannerStillFeedsTheStatusBar(t *testing.T) {
	a, _ := newTestApp()
	v := mustCurrent(a)
	v.Apply(ui.Event{Kind: ui.KindSessionStart, Posture: "dev", Weakened: []string{flags.HarnessPosture + "=dev (default)"}})
	if len(v.Status.Weakened) != 1 {
		t.Fatalf("status weakened = %v, want the posture recorded", v.Status.Weakened)
	}
	if strict, _ := v.Status.StrictSummary(); strict {
		t.Fatal("a dev session reported itself strict")
	}
}

// TestStrictSummaryCountsThePostureOnce. "dev posture demotes scope rules; 1
// safety flag(s) off default" described one setting as two problems. Once the
// posture is put back, its record is all that is left, and it counts.
func TestStrictSummaryCountsThePostureOnce(t *testing.T) {
	weak := []string{flags.HarnessPosture + "=dev (default)"}
	_, why := Status{Posture: "dev", Weakened: weak}.StrictSummary()
	if strings.Contains(why, "safety flag") {
		t.Errorf("reason = %q, counted the posture twice", why)
	}
	strict, why := Status{Posture: "strict", Weakened: weak}.StrictSummary()
	if strict || !strings.Contains(why, "1 safety flag") {
		t.Errorf("after tightening, reason = %q (strict=%v), want the record of the relaxed posture", why, strict)
	}
	_, why = Status{Posture: "dev", Weakened: append(weak, "policy.file.mode=advisory (override)")}.StrictSummary()
	if !strings.Contains(why, "1 safety flag") {
		t.Errorf("reason = %q, want the one setting besides the posture counted", why)
	}
}

// TestANoticesDetailIsDrawn. The index report's "open a new session to use the
// rebuilt graph" was set on the event and drawn by nothing.
func TestANoticesDetailIsDrawn(t *testing.T) {
	th := Dark()
	for _, kind := range []ui.Kind{ui.KindNotice, ui.KindReport} {
		e := &Entry{Event: ui.Event{Kind: kind, Text: "headline", Detail: "first reason\nsecond reason"}}
		got := lineText(e.Lines(th, 90))
		for _, want := range []string{"headline", "first reason", "second reason"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: %q is not drawn:\n%s", kind, want, got)
			}
		}
	}
}

// TestSettingsPickerGroupsAndNeverLandsOnAHeading.
func TestSettingsPickerGroupsAndNeverLandsOnAHeading(t *testing.T) {
	a, _ := newTestApp()
	a.openSettings()
	o := a.overlay
	if o == nil {
		t.Fatal("no picker")
	}
	headings := 0
	for _, it := range o.filtered {
		if it.Header {
			headings++
		}
	}
	if headings != 2 {
		t.Fatalf("want a heading for policy and for grants, got %d: %+v", headings, o.filtered)
	}
	if o.filtered[0].Header != true {
		t.Fatalf("the list does not open on a heading: %+v", o.filtered[0])
	}
	// Every stop of a full lap in either direction is a setting.
	for _, step := range []string{"down", "up"} {
		for range 2 * len(o.filtered) {
			key(a, step)
			if it, ok := o.Selected(); !ok || it.Header {
				t.Fatalf("%s landed on %+v", step, o.filtered[o.Sel()])
			}
		}
	}
	// A click on a heading is no row.
	drawAt(a, 100, 30)
	listRect := o.list.Rect()
	for y := listRect.Y; y < listRect.Bottom(); y++ {
		if idx := o.list.Top() + (y - listRect.Y); idx < len(o.filtered) && o.filtered[idx].Header {
			if got := o.ItemAt(listRect.X+1, y); got != -1 {
				t.Errorf("a heading row answered as item %d", got)
			}
		}
	}
	// A filter is a ranked list, not a grouped one.
	typeText(a, "grants")
	for _, it := range o.filtered {
		if it.Header {
			t.Fatalf("a filtered list kept a heading: %+v", o.filtered)
		}
	}
}

// TestAPageUpPastTheTopStillHighlightsARow. Go's % keeps the sign, so paging
// up further than a short list is long left the highlight on index -2, and
// Enter on it chose nothing.
func TestAPageUpPastTheTopStillHighlightsARow(t *testing.T) {
	o := NewOverlay(OverlayPalette, "p", []Item{{Label: "a"}, {Label: "b"}, {Label: "c"}}, true)
	o.MovePage(-1)
	if _, ok := o.Selected(); !ok {
		t.Fatalf("after a page up the highlight is on row %d of 3", o.Sel())
	}
	o.MovePage(1)
	if _, ok := o.Selected(); !ok {
		t.Fatalf("after a page down the highlight is on row %d of 3", o.Sel())
	}
}

// TestSettingsNoteDescribesTheHighlightedRow. The row is cut to the box; the
// strip under the list is where its description, legal values and what Enter
// will do are read in full.
func TestSettingsNoteDescribesTheHighlightedRow(t *testing.T) {
	a, _ := newTestApp()
	a.openSettings()
	typeText(a, "policy.file.mode")
	got := bufferText(drawAt(a, 100, 30))
	for _, want := range []string{"how the file gate treats a soft denial", "enforce, advisory, off", "relaxed safety setting", "/flags set policy.file.mode"} {
		if !strings.Contains(got, want) {
			t.Errorf("the note strip is missing %q:\n%s", want, got)
		}
	}
	// And the description is searchable.
	a.overlay = nil
	a.openSettings()
	typeText(a, "soft denial")
	if a.overlay == nil {
		t.Fatal("settings did not open")
	}
	if it, ok := a.overlay.Selected(); !ok || it.Value != "policy.file.mode" {
		t.Errorf("searching a setting's description found %+v", it)
	}
}

// TestSettingsTitleCountsWhatIsOffDefault.
func TestSettingsTitleCountsWhatIsOffDefault(t *testing.T) {
	a, _ := newTestApp()
	a.openSettings()
	for _, want := range []string{"3", "1 changed", "1 safety relaxed"} {
		if !strings.Contains(a.overlay.Title, want) {
			t.Errorf("title = %q, want %q in it", a.overlay.Title, want)
		}
	}
}

// TestAMarkedRowStillMatchesByPrefix. "policy" is a prefix of the setting
// "! policy.file.mode" to anyone typing it; the marker ranked it below rows
// that merely contained the letters.
func TestAMarkedRowStillMatchesByPrefix(t *testing.T) {
	o := NewOverlay(OverlaySettings, "s", []Item{
		{Label: "apolicyx", Value: "noise"},
		{Label: "! policy.file.mode", Value: "policy.file.mode"},
	}, true)
	o.SetFilter("policy")
	if it, ok := o.Selected(); !ok || it.Value != "policy.file.mode" {
		t.Fatalf("first match = %+v, want the prefix match", it)
	}
}

// TestANoticeOpensWithItsEvidenceFolded. The headline and the
// qualifications are drawn whether or not the entry is folded; the evidence
// behind the headline is a marker until it is asked for.
func TestANoticeOpensWithItsEvidenceFolded(t *testing.T) {
	th := Dark()
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "the code graph is behind the index",
		Detail: "written from generation 6131, index at 6264", Degraded: []string{"neighbour writes use the older graph"}})
	e := s.Entries()[0]
	if !e.Foldable || !e.Folded {
		t.Fatalf("a notice with detail opened foldable=%v folded=%v, want folded", e.Foldable, e.Folded)
	}
	got := lineText(e.Lines(th, 90))
	for _, want := range []string{"the code graph is behind the index", "details", "checks that did not run: neighbour writes use the older graph"} {
		if !strings.Contains(got, want) {
			t.Errorf("folded notice is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "generation 6131") {
		t.Errorf("the folded notice drew its evidence:\n%s", got)
	}
	e.Folded = false
	if got := lineText(e.Lines(th, 90)); !strings.Contains(got, "generation 6131") {
		t.Errorf("unfolding did not show the evidence:\n%s", got)
	}

	// One without detail has nothing to fold.
	s.Append(ui.Event{Kind: ui.KindNotice, Text: "plain"})
	if s.Entries()[1].Foldable {
		t.Error("a notice with no detail was made foldable")
	}
}

// TestANoticesDetailIsSanitizedWhenShown. Detail used to reach no screen; now
// that it does, it is held to the frame assertion every other drawn field is.
func TestANoticesDetailIsSanitizedWhenShown(t *testing.T) {
	expand := func(a *App) {
		if v := a.Current(); v != nil {
			v.Scroll.SetFoldAll(false)
		}
	}
	mk := func(s string) Action {
		return ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindNotice, Text: "headline", Detail: s}}
	}
	for name, payload := range payloads {
		t.Run(name, func(t *testing.T) { assertFrameIsSanitized(t, "notice detail", mk, payload, expand) })
	}
}

// TestHistoryStillMatchesALeadingBang. The settings marker is trimmed for
// matching as well as the label, never instead of it.
func TestHistoryStillMatchesALeadingBang(t *testing.T) {
	o := HistoryOverlay([]string{"!ls -la", "git status"})
	if o == nil {
		t.Fatal("HistoryOverlay returned nil for a non-empty history")
	}
	o.SetFilter("!ls")
	if it, ok := o.Selected(); !ok || it.Value != "!ls -la" {
		t.Fatalf("filtering history by %q found %+v", "!ls", it)
	}
}

// TestTheNoteStripLeavesTheListRoom. On a short terminal the strip gives way
// before the list is squeezed under three rows.
func TestTheNoteStripLeavesTheListRoom(t *testing.T) {
	specs := make([]SettingSpec, 0, 12)
	for i := range 12 {
		specs = append(specs, SettingSpec{Key: "ns.k" + itoa(i), Value: "v", Origin: "default", Mutable: "human", Summary: "summary " + itoa(i)})
	}
	host := &stubHost{settings: specs}
	a := NewApp(Dark(), host)
	a.Dispatch(ActionResize{W: 100, H: 15})
	_ = a.AddSession("S1", "one")
	a.openSettings()
	drawAt(a, 100, 15)
	if h := a.overlay.list.Rect().H; h < 3 {
		t.Fatalf("the list got %d rows on a 15-row terminal", h)
	}
}

// TestARecordOfAnotherPostureSurvivesTheDedupe. yolo, then dev: the banner and
// the bar state dev, and nothing but the weakened list says a turn ran under
// yolo. Dropping every posture entry by key lost that.
func TestARecordOfAnotherPostureSurvivesTheDedupe(t *testing.T) {
	yolo := flags.HarnessPosture + "=yolo (override)"
	dev := flags.HarnessPosture + "=dev (default)"
	got := beyondPosture("dev", []string{yolo, dev})
	if len(got) != 1 || got[0] != yolo {
		t.Fatalf("beyondPosture(dev) = %v, want only the yolo record kept", got)
	}
	_, why := Status{Posture: "dev", Weakened: []string{yolo, dev}}.StrictSummary()
	if !strings.Contains(why, "1 safety flag") {
		t.Errorf("reason = %q, want the yolo record counted", why)
	}
	e := &Entry{Event: ui.Event{Kind: ui.KindSessionStart, Posture: "dev", Weakened: []string{yolo, dev}}}
	if text := lineText(e.Lines(Dark(), 120)); !strings.Contains(text, yolo) {
		t.Errorf("the banner hid the yolo record:\n%s", text)
	}
}

// TestSafetyRowsAreMarkedWithoutColour. Under the plain theme a green row is
// an ordinary row, so a safety setting at its safest value carries a mark of
// its own, and that mark is not part of its name to the filter.
func TestSafetyRowsAreMarkedWithoutColour(t *testing.T) {
	a, _ := newTestApp()
	a.openSettings()
	var safest, changed Item
	for _, it := range a.overlay.filtered {
		switch it.Value {
		case "policy.hard_rules.enabled":
			safest = it
		case "policy.file.mode":
			changed = it
		}
	}
	if !strings.HasPrefix(safest.Label, "+ ") {
		t.Errorf("safest safety row = %q, want a non-colour mark", safest.Label)
	}
	if !strings.Contains(changed.Detail, "advisory") || !strings.Contains(changed.Detail, "(override)") {
		t.Errorf("changed detail = %q, want value and override origin", changed.Detail)
	}
	if !strings.Contains(changed.Note, "relaxed safety setting") {
		t.Errorf("changed note = %q, want relaxed safety warning", changed.Note)
	}
	if !strings.Contains(safest.Detail, "(default)") {
		t.Errorf("safest detail = %q, want default origin", safest.Detail)
	}
	if strings.Contains(safest.Note, "changed from default") {
		t.Errorf("a default value was described as changed: %q", safest.Note)
	}
	a.overlay.SetFilter("policy.hard")
	if it, ok := a.overlay.Selected(); !ok || it.Value != "policy.hard_rules.enabled" {
		t.Errorf("prefix filter on a marked row found %+v", it)
	}
}

// TestALongValueKeepsTheColumnsAligned. One long path pushed its own origin out
// of line with every other row's. The row cuts it; the note has it whole.
func TestALongValueKeepsTheColumnsAligned(t *testing.T) {
	long := "http://127.0.0.1:11434/v1/some/very/long/path"
	o := SettingsOverlay([]SettingSpec{
		{Key: "llm.local.base_url", Value: long, Origin: "config", Mutable: "human", Summary: "where it listens"},
		{Key: "llm.default_provider", Value: "anthropic", Origin: "env", Mutable: "human"},
	})
	var row Item
	for _, it := range o.items {
		if it.Value == "llm.local.base_url" {
			row = it
		}
	}
	if strings.Contains(row.Detail, long) || !strings.Contains(row.Detail, "…") {
		t.Errorf("row detail = %q, want the value cut with a mark", row.Detail)
	}
	if !strings.Contains(row.Note, long) {
		t.Errorf("note = %q, want the whole value", row.Note)
	}
	// Columns, not bytes: the cut mark is one column and three bytes.
	var cols []int
	for _, it := range o.items {
		if !it.Header {
			cols = append(cols, render.StringWidth(it.Detail[:strings.Index(it.Detail, "(")]))
		}
	}
	if len(cols) != 2 || cols[0] != cols[1] {
		t.Errorf("origin columns at %v, want them aligned", cols)
	}
}

// TestTheNoteSaysWhatEnterDoesInFull. The facts were one run that the strip
// cut off at its end, and its end was what Enter would do.
func TestTheNoteSaysWhatEnterDoesInFull(t *testing.T) {
	a, _ := newTestApp()
	a.openSettings()
	typeText(a, "policy.file.mode")
	it, ok := a.overlay.Selected()
	if !ok {
		t.Fatal("policy.file.mode not selected")
	}
	if !strings.Contains(it.Detail, "advisory") || !strings.Contains(it.Detail, "(override)") {
		t.Errorf("detail = %q, want untruncated value and origin", it.Detail)
	}
	got := bufferText(drawAt(a, 100, 30))
	for _, want := range []string{"advisory", "(override)", "relaxed safety setting", "enter fills in /flags set policy.file.mode"} {
		if !strings.Contains(got, want) {
			t.Errorf("the rendered settings modal is missing %q whole:\n%s", want, got)
		}
	}
}

// TestThePickerSaysWhereTheHighlightIs. A list cut off at the box's edge gave
// no sign of how much was below, and a filter none of how much it kept.
func TestThePickerSaysWhereTheHighlightIs(t *testing.T) {
	a, _ := newTestApp()
	a.openSettings()
	if got := bufferText(drawAt(a, 100, 30)); !strings.Contains(got, " 1/3 ") {
		t.Errorf("no position on an unfiltered list:\n%s", got)
	}
	key(a, "down")
	if got := a.overlay.position(); got != "2/3" {
		t.Errorf("position after down = %q, want 2/3", got)
	}
	typeText(a, "policy")
	if got := a.overlay.position(); got != "1/2 of 3" {
		t.Errorf("position under a filter = %q, want 1/2 of 3", got)
	}
	typeText(a, "zzzz")
	got := bufferText(drawAt(a, 100, 30))
	if !strings.Contains(got, "0 of 3") || !strings.Contains(got, "nothing matches") {
		t.Errorf("an empty filter does not say so or how to widen it:\n%s", got)
	}
}

// TestChangedIsAViewByTyping. The filter reads the note, so "changed" keeps
// the rows off their defaults and nothing else, and the placeholder says so.
func TestChangedIsAViewByTyping(t *testing.T) {
	a, _ := newTestApp()
	a.openSettings()
	if a.overlay == nil || a.overlay.Query() == nil {
		t.Fatal("settings did not open with a query editor")
	}
	if ph := a.overlay.Query().Placeholder; !strings.Contains(ph, "changed") {
		t.Errorf("placeholder = %q, want it to offer the words that work as views", ph)
	}
	typeText(a, "changed")
	var kept []string
	for _, it := range a.overlay.filtered {
		kept = append(kept, it.Value)
	}
	if len(kept) != 1 || kept[0] != "policy.file.mode" {
		t.Errorf("filtering by changed kept %v, want only policy.file.mode", kept)
	}
}

// TestAHeadingCountsItsChanges.
func TestAHeadingCountsItsChanges(t *testing.T) {
	a, _ := newTestApp()
	a.openSettings()
	var headings []string
	for _, it := range a.overlay.items {
		if it.Header {
			headings = append(headings, it.Label)
		}
	}
	if strings.Join(headings, "|") != "policy (2, 1 changed)|grants (1)" {
		t.Errorf("headings = %q", headings)
	}
}

// filterSettings types q into a settings overlay and returns the keys it kept.
func filterSettings(o *Overlay, q string) []string {
	o.query.SetValue(q)
	o.refilter()
	var kept []string
	for _, it := range o.filtered {
		kept = append(kept, it.Value)
	}
	return kept
}

// TestAViewWordKeepsOnlyTheRowsItNames: "changed" and "startup" are offered as
// views, so a description that uses the word in passing must not answer them.
func TestAViewWordKeepsOnlyTheRowsItNames(t *testing.T) {
	specs := []SettingSpec{
		{Key: "llm.max_steps", Value: "40", Origin: "default", Mutable: "human",
			Summary: "a step whose tool calls changed nothing costs three"},
		{Key: "repo.scaffold", Value: "true", Origin: "default", Mutable: "human",
			Summary: "scaffold the repository on startup"},
		{Key: "policy.file.mode", Value: "advisory", Origin: "override", Mutable: "human", Safety: true},
		{Key: "policy.hard_rules.enabled", Value: "true", Origin: "default", Mutable: "startup",
			Safety: true, AtSafest: true},
	}
	o := SettingsOverlay(specs)
	for q, want := range map[string]string{
		"changed": "policy.file.mode",
		"startup": "policy.hard_rules.enabled",
		"safety":  "policy.file.mode,policy.hard_rules.enabled",
	} {
		if got := strings.Join(filterSettings(o, q), ","); got != want {
			t.Errorf("view %q kept %q, want %q", q, got, want)
		}
	}
	// A view with nothing in it keeps nothing, rather than falling back to the
	// text search and offering the description that says "changed".
	specs[2].Origin = "default"
	if got := filterSettings(SettingsOverlay(specs), "changed"); len(got) != 0 {
		t.Errorf("with nothing changed, the changed view kept %v", got)
	}
}

// TestAPostureDerivedValueIsNotAChange: under the default posture nobody moved
// policy.file.mode, though its origin is not "default".
func TestAPostureDerivedValueIsNotAChange(t *testing.T) {
	specs := []SettingSpec{
		{Key: flags.HarnessPosture, Value: "dev", Origin: "default", Mutable: "human", Safety: true},
		{Key: "policy.file.mode", Value: "advisory", Origin: "harness.posture=dev/default",
			Mutable: "human", Safety: true},
	}
	o := SettingsOverlay(specs)
	if strings.Contains(o.Title, "changed") {
		t.Errorf("title = %q, want no change counted under the default posture", o.Title)
	}
	if got := filterSettings(o, "changed"); len(got) != 0 {
		t.Errorf("changed view kept %v under the default posture", got)
	}
	var it Item
	for _, row := range o.items {
		if row.Value == "policy.file.mode" {
			it = row
		}
	}
	if strings.Contains(it.Note, "changed from default") ||
		!strings.Contains(it.Note, "default, from harness.posture=dev/default") {
		t.Errorf("note = %q, want it to say the value is the posture's default", it.Note)
	}

	// The same derived value under a posture someone set is a change.
	specs[0].Value, specs[0].Origin = "yolo", "env"
	specs[1].Value, specs[1].Origin = "off", "harness.posture=yolo/env"
	if o := SettingsOverlay(specs); !strings.Contains(o.Title, "2 changed") {
		t.Errorf("title = %q, want both the posture and what it decided counted", o.Title)
	}
}

// TestAnUnreadableSettingIsNotCalledChanged: the host lists a lookup failure
// with origin "error"; it is not known to have been changed by anything.
func TestAnUnreadableSettingIsNotCalledChanged(t *testing.T) {
	o := SettingsOverlay([]SettingSpec{
		{Key: "llm.effort", Value: "unreadable: bad value", Origin: "error", Mutable: "human"},
	})
	it, _ := o.Selected()
	if strings.Contains(o.Title, "changed") || strings.Contains(it.Note, "changed") ||
		!strings.Contains(it.Note, "unreadable: bad value") {
		t.Errorf("title = %q, note = %q", o.Title, it.Note)
	}
}

// TestANewlineInAValueKeepsTheNoteToThreeParagraphs: the last paragraph says
// what Enter does, and a newline in a value or description pushed it out of
// the strip.
func TestANewlineInAValueKeepsTheNoteToThreeParagraphs(t *testing.T) {
	o := SettingsOverlay([]SettingSpec{
		{Key: "llm.system", Value: "one\ntwo\nthree", Origin: "config", Mutable: "human",
			Summary: "first\nsecond", Choices: []string{"a\nb"}},
	})
	it, _ := o.Selected()
	if n := strings.Count(it.Note, "\n"); n != 2 {
		t.Errorf("note has %d line breaks, want 2: %q", n, it.Note)
	}
}
