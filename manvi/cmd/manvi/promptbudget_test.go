package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/session/sessiontest"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// chdir moves into dir for the duration of the test, for the tests that prove
// the working directory is not what the instructions are read from.
func chdir(t *testing.T, dir string) {
	t.Helper()
	t.Chdir(dir)
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Prompt assembly is a single greedy pass in section order under a budget that
// is a fraction of the model's window. Two things follow from that and neither
// was visible before: what gets dropped is decided by section order, and the
// account of what got dropped went to stderr — invisible under the alternate
// screen and absent from every session log.

// TestOversizedProjectInstructionsDoNotDisplaceTheGuidance is the defect.
//
// project-instructions sits at order 35, ahead of problem-deconstruction at 42,
// hardening at 43, inquiry at 44 and working-method at 50. An instructions file
// large enough to fit and large enough to exhaust the rest of the budget
// therefore consumed exactly the four sections that carry hypotheses, hardening
// and method — the guidance most likely to be missed and least likely to be
// noticed missing.
func TestOversizedProjectInstructionsDoNotDisplaceTheGuidance(t *testing.T) {
	dir := realRoot(t)

	// Far larger than any budget: the point is that it cannot take everything
	// with it, however big it is.
	var huge strings.Builder
	for range 4000 {
		huge.WriteString("- always run the full suite before claiming a fix is complete\n")
	}
	writeFile(t, dir, "AGENTS.md", huge.String())

	const budget = 2000
	src, notices := projectInstructionsSource(devcouncil.RepoReaderAt(context.Background(), dir), budget)
	if src == nil {
		t.Fatalf("the instructions file was not picked up at all: %v", notices)
	}
	sections, err := src.Sections()
	if err != nil {
		t.Fatal(err)
	}
	if len(sections) != 1 {
		t.Fatalf("sections = %d, want 1", len(sections))
	}
	got := prompt.EstimateTokens(sections[0].Text)
	if limit := budget / projectInstructionShare; got > limit+64 {
		t.Fatalf("the instructions section is %d tokens against a %d-token share; it can still "+
			"displace the guidance behind it", got, limit)
	}
	if !strings.Contains(sections[0].Text, "cut here") {
		t.Fatal("the file was shortened without saying so, so an operator whose rules stop being " +
			"followed has no way to learn why")
	}
	// Cut on a line boundary: half a rule reads as a whole rule that happens to
	// be wrong.
	body := sections[0].Text[:strings.Index(sections[0].Text, "[this instructions file")]
	if strings.HasSuffix(strings.TrimRight(body, "\n"), "before claiming a fix is comp") {
		t.Fatal("the cut landed mid-line")
	}
}

// An unbounded budget is what every non-local provider gets, and nothing is
// scarce there, so nothing is cut.
func TestProjectInstructionsAreNotCutWithoutABudget(t *testing.T) {
	dir := realRoot(t)
	writeFile(t, dir, "AGENTS.md", strings.Repeat("- a rule\n", 5000))

	src, notices := projectInstructionsSource(devcouncil.RepoReaderAt(context.Background(), dir), 0)
	if src == nil {
		t.Fatalf("not picked up: %v", notices)
	}
	sections, _ := src.Sections()
	if strings.Contains(sections[0].Text, "cut here") {
		t.Fatal("an unbounded prompt cut the instructions file anyway")
	}
}

// The four guidance sections survive an oversized instructions file. This is
// the property the bound exists for, asserted end to end rather than through
// the token arithmetic above.
func TestGuidanceSurvivesAnOversizedInstructionsFile(t *testing.T) {
	dir := realRoot(t)
	writeFile(t, dir, "AGENTS.md", strings.Repeat("- always run the full suite\n", 4000))

	text, _ := instructionsTurn(t, "local", repoReader(dir))
	for _, want := range []string{
		"Problem Deconstruction & Hypotheses",
		"Hardening & Adversarial Stress-Testing",
		"Inquiry & Decision Impact",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("an oversized AGENTS.md displaced %q", want)
		}
	}
}

// The account of the assembly reaches the session log, which is the only place
// a resumed session or an evidence report can read it.
func TestPromptAssemblyIsRecorded(t *testing.T) {
	log := session.NewLog()
	report := prompt.Report{
		Included: []prompt.Included{{Name: "identity", Source: "identity"}},
		Omitted:  []prompt.Omitted{{Name: "working-method", Reason: "dropped: over budget"}},
		Tokens:   1234,
	}
	if err := recordPromptAssembly(log, report, "the assembled prompt", 4096, specIdentity{}); err != nil {
		t.Fatal(err)
	}

	var found bool
	for _, e := range log.Events() {
		if e.Type != session.PromptAssembled {
			continue
		}
		found = true
		var d session.PromptAssembledData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Tokens != 1234 || d.Budget != 4096 {
			t.Fatalf("data = %+v, want the measured tokens and the budget", d)
		}
		if len(d.Included) != 1 || d.Included[0] != "identity" {
			t.Fatalf("included = %v", d.Included)
		}
		if len(d.Dropped) != 1 || !strings.Contains(d.Dropped[0], "working-method") {
			t.Fatalf("dropped = %v, want the section and its reason", d.Dropped)
		}
		sum := sha256.Sum256([]byte("the assembled prompt"))
		if want := hex.EncodeToString(sum[:]); d.Digest != want {
			t.Fatalf("digest = %q, want the hex sha256 of the assembled text %q", d.Digest, want)
		}
	}
	if !found {
		t.Fatal("the assembly left no trace in the log")
	}
}

// recordedDigest records one assembly of text and returns the digest the log
// holds for it.
func recordedDigest(t *testing.T, text string) string {
	t.Helper()
	log := session.NewLog()
	if err := recordPromptAssembly(log, prompt.Report{Tokens: 1}, text, 0, specIdentity{}); err != nil {
		t.Fatal(err)
	}
	for _, e := range log.Events() {
		if e.Type != session.PromptAssembled {
			continue
		}
		var d session.PromptAssembledData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		return d.Digest
	}
	t.Fatal("the assembly left no trace in the log")
	return ""
}

// The digest is what says a prompt-cache prefix went cold, so it has to be a
// function of the text alone and has to move on a single changed byte.
func TestPromptDigestTracksTheTextByteForByte(t *testing.T) {
	a := recordedDigest(t, "you are a builder")
	if a == "" {
		t.Fatal("no digest was recorded")
	}
	if b := recordedDigest(t, "you are a builder"); a != b {
		t.Errorf("identical assemblies digest differently: %s vs %s", a, b)
	}
	if c := recordedDigest(t, "you are a builder."); a == c {
		t.Error("one added byte left the digest unchanged")
	}
	if d := recordedDigest(t, "you are a Builder"); a == d {
		t.Error("one changed byte left the digest unchanged")
	}
}

// A nil log is the case where nothing is recording, and it must not be an
// error: the assembly still happened and the turn still runs.
func TestPromptAssemblyRecordingToleratesNoLog(t *testing.T) {
	if err := recordPromptAssembly(nil, prompt.Report{}, "", 0, specIdentity{}); err != nil {
		t.Fatalf("recording to no log returned %v", err)
	}
}

// TestTUISessionsPersist closes the gap root.go's own comment already claimed
// was closed: "sessionsDir is where headless and TUI sessions persist", while
// only the headless path ever called Save. Closing the window discarded the
// conversation, and the resume the CLI advertises had no counterpart here.
func TestTUISessionsPersist(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MANVI_STATE_DIR", dir)

	log := session.NewLog()
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	h := &harnessHost{}
	t.Cleanup(func() { _ = h.closeSessionStore() })
	s := &tuiSession{id: "S1", storeID: "abc123", log: log}
	if err := h.persist(s); err != nil {
		t.Fatalf("persist: %v", err)
	}
	h.Flush()

	store := sessiontest.NewStore(t, sessionsDir())
	loaded, _, err := store.Load("abc123")
	if err != nil {
		t.Fatalf("the session did not come back: %v", err)
	}
	if len(loaded.Events()) != len(log.Events()) {
		t.Fatalf("loaded %d events, saved %d", len(loaded.Events()), len(log.Events()))
	}
}

// A session with no log is not an error. It is a tab nobody has typed into, and
// refusing to "save" it would turn an empty tab into a failed turn.
func TestPersistToleratesAnEmptySession(t *testing.T) {
	h := &harnessHost{}
	t.Cleanup(func() { _ = h.closeSessionStore() })
	if err := h.persist(nil); err != nil {
		t.Fatalf("persist(nil) = %v", err)
	}
	if err := h.persist(&tuiSession{id: "x"}); err != nil {
		t.Fatalf("persist with no log = %v", err)
	}
	// A session that has a log and no identifier is a real fault and must be
	// reported, not quietly skipped: quietly skipping is what this replaced.
	if err := h.persist(&tuiSession{id: "x", log: session.NewLog()}); err == nil {
		t.Fatal("a session with no durable identifier was silently not saved")
	}
}

// Persisting is per turn, so the second turn's save is the one that matters.
// A store refuses to replace a generation it has no record of writing, and a
// store built afresh for each save has no record of any — every save after the
// first was refused as another run's work.
func TestTUISessionsPersistEveryTurn(t *testing.T) {
	t.Setenv("MANVI_STATE_DIR", t.TempDir())

	log := session.NewLog()
	h := &harnessHost{}
	t.Cleanup(func() { _ = h.closeSessionStore() })
	s := &tuiSession{id: "S1", storeID: "abc123", log: log}
	for turn, text := range []string{"first", "second", "third"} {
		if _, err := log.Append(session.UserMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.persist(s); err != nil {
			t.Fatalf("persist after turn %d: %v", turn+1, err)
		}
	}
	h.Flush()

	loaded, _, err := sessiontest.NewStore(t, sessionsDir()).Load("abc123")
	if err != nil {
		t.Fatalf("the session did not come back: %v", err)
	}
	if got, want := len(loaded.Events()), len(log.Events()); got != want {
		t.Fatalf("restored %d events, want %d", got, want)
	}
}

// One store per process keeps the conflict check meaningful: a second run that
// saved this session between two of this process's turns must still be
// refused, not overwritten by the next persist.
func TestTUIPersistStillRefusesAnotherRunsNewerGeneration(t *testing.T) {
	t.Setenv("MANVI_STATE_DIR", t.TempDir())

	log := session.NewLog()
	sink := &capturingSink{}
	h := &harnessHost{
		sinks: func(string) ui.Sink { return sink },
	}
	t.Cleanup(func() { _ = h.closeSessionStore() })
	s := &tuiSession{id: "S1", storeID: "abc123", log: log}
	appendUser := func(text string) {
		t.Helper()
		if _, err := log.Append(session.UserMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	appendUser("first")
	if err := h.persist(s); err != nil {
		t.Fatalf("first persist: %v", err)
	}
	h.Flush()

	other := sessiontest.NewStore(t, sessionsDir())
	resumed, _, err := other.Load("abc123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "from another run"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Save("abc123", resumed); err != nil {
		t.Fatal(err)
	}

	appendUser("second")
	if err := h.persist(s); err != nil {
		t.Fatalf("second persist enqueue: %v", err)
	}
	h.Flush()

	sink.mu.Lock()
	events := append([]ui.Event(nil), sink.events...)
	sink.mu.Unlock()
	if len(events) == 0 {
		t.Fatal("persist over another run's generation emitted no notice on the session sink")
	}
	foundConflict := false
	for _, ev := range events {
		if ev.Kind == ui.KindNotice && strings.Contains(ev.Text, "was written by another run") {
			foundConflict = true
		}
	}
	if !foundConflict {
		t.Fatalf("session sink events = %+v, want a KindNotice reporting the conflict", events)
	}
}

// An essential section kept past the budget reaches the log as an overrun, not
// as a dropped section: the model saw it.
func TestPromptAssemblyRecordsAKeptEssentialSectionAsAnOverrunNotADrop(t *testing.T) {
	log := session.NewLog()
	report := prompt.Report{
		Included: []prompt.Included{{Name: "scope", Source: "scope"}},
		Overrun:  []prompt.Overrun{{Name: "scope", Source: "scope", Reason: "exceeded the 10-token budget but was kept"}},
		Tokens:   40,
	}
	if err := recordPromptAssembly(log, report, "text", 10, specIdentity{}); err != nil {
		t.Fatal(err)
	}
	for _, e := range log.Events() {
		if e.Type != session.PromptAssembled {
			continue
		}
		var d session.PromptAssembledData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if len(d.Dropped) != 0 {
			t.Fatalf("dropped = %v, want none: the section was kept", d.Dropped)
		}
		if len(d.Overrun) != 1 || !strings.HasPrefix(d.Overrun[0], "scope: ") {
			t.Fatalf("overrun = %v, want the kept section and its reason", d.Overrun)
		}
		return
	}
	t.Fatal("no prompt.assembled event was recorded")
}
