package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

// These tests drive the verification op against a real git repository and the
// real profile store. The pieces that are expensive or non-deterministic — the
// critic's model turn and DevMap's index — are scripted, because what is under
// test is what the op concludes from what they say.

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// scriptedCritic answers from a function and counts its calls.
type scriptedCritic struct {
	calls   atomic.Int32
	answer  func(ctx context.Context, prompt string, criteria int) (string, error)
	lastMu  sync.Mutex
	lastReq string
	// lastWorktree is the worktree the critic was last asked to judge.
	lastWorktree string
}

func allPass(_ context.Context, _ string, criteria int) (string, error) {
	var b strings.Builder
	b.WriteString("I read the change.\n")
	for i := 1; i <= criteria; i++ {
		fmt.Fprintf(&b, "MANVI-VERDICT[%d]: PASS\n", i)
	}
	return b.String(), nil
}

func (c *scriptedCritic) Judge(ctx context.Context, worktree, prompt string, criteria int) (string, error) {
	c.calls.Add(1)
	c.lastMu.Lock()
	c.lastReq, c.lastWorktree = prompt, worktree
	c.lastMu.Unlock()
	if c.answer == nil {
		return allPass(ctx, prompt, criteria)
	}
	return c.answer(ctx, prompt, criteria)
}

// scriptedDevmap is a DevmapClient whose index state and affected-test answer
// a test sets.
type scriptedDevmap struct {
	status    *mapclient.Status
	statusErr error
	tests     string
	err       error
	queries   atomic.Int32
	targets   atomic.Int64
	// batchLimit, when non-zero, refuses a query with more targets than this,
	// the way the devmap CLI refuses more than 16. Zero means no limit, so
	// tests written against one query stay on that path.
	batchLimit int
}

const devmapOneTest = `{"items":[{"path":"pkg/a_test.go","depth":1}],"resolution":"Available","shown":1,"total":1,"hidden":0,"truncated":false,"tokens_used":3}`

func freshDevmapStatus() *mapclient.Status {
	return &mapclient.Status{DBPath: "db", HostContractVersion: mapclient.HostContractVersion, SchemaVersion: 26, ExpectedSchemaVersion: 26,
		SchemaRelation: "current", ReaderReady: true, QueryReady: true, GenerationID: 7, IsFresh: true,
		Capabilities: map[string]any{"affected": true}}
}

func newScriptedDevmap() *scriptedDevmap {
	return &scriptedDevmap{status: freshDevmapStatus(), tests: devmapOneTest}
}

func (d *scriptedDevmap) Status(context.Context) (*mapclient.Status, error) {
	return d.status, d.statusErr
}

func (d *scriptedDevmap) Advanced(_ context.Context, q mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	d.queries.Add(1)
	n := len(q.Targets)
	d.targets.Store(int64(n))
	if d.batchLimit > 0 && n > d.batchLimit {
		return mapclient.AdvancedResult{}, fmt.Errorf("affected accepts at most %d targets, got %d", d.batchLimit, n)
	}
	if d.err != nil {
		return mapclient.AdvancedResult{}, d.err
	}
	data := `{"targets":[],"blast_radius":{"layers":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"truncated":false,"tokens_used":1},"unmatched_targets":[]},"tests":` + d.tests + `}`
	return mapclient.AdvancedResult{Data: json.RawMessage(data), Index: d.status}, nil
}

// fakeChecker is a PathChecker that reports what it is told and remembers what
// it was asked.
type fakeChecker struct {
	report  devcouncil.PathReport
	mu      sync.Mutex
	paths   []string
	command string
	calls   int
}

func (f *fakeChecker) VerifyPaths(_ context.Context, paths []string, command string, _ devcouncil.Baseline) devcouncil.PathReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths, f.command = append([]string(nil), paths...), command
	f.calls++
	report := f.report
	report.Examined = paths
	return report
}

func (f *fakeChecker) ExistingPaths(paths []string) (present, missing []string) { return paths, nil }

func passingChecker() *fakeChecker {
	return &fakeChecker{report: devcouncil.PathReport{Verdict: devcouncil.VerdictPassed, Source: "test"}}
}

type verifyHarness struct {
	t      *testing.T
	client *store.Client
	// db is the profile store file, for a test that opens it from a second process.
	db     string
	runner *VerifyRunner
	repo   string
	base   string
	critic *scriptedCritic
	devmap *scriptedDevmap
}

// newVerifyHarness builds a repository with one committed file, a board item
// with the given criteria, and a runner over a scripted critic and DevMap. The
// checker defaults to a passing fake; set deps.NewVerifier to use the real one.
func newVerifyHarness(t *testing.T, criteria []string, configure func(*VerifyDeps)) *verifyHarness {
	t.Helper()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "-q", "-b", "main")
	writeFile(t, repo, "pkg/a.go", "package pkg\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "base")
	base := gitIn(t, repo, "rev-parse", "HEAD")

	db := filepath.Join(t.TempDir(), "profile.sqlite")
	client := storeguard.NewClient(t, testsupport.DCStore(t), db)
	t.Cleanup(client.Close)
	enhancementCall(t, client, "repositories.put", `{"request_id":"r","id":"r","expected_revision":0,"name":"repo","identity_key":"r"}`)
	encoded, _ := json.Marshal(criteria)
	h := &verifyHarness{t: t, client: client, db: db, repo: repo, base: base, critic: &scriptedCritic{}, devmap: newScriptedDevmap()}
	h.putItem("t", string(encoded))

	checker := passingChecker()
	// The test binary itself: a file that exists and resolves on every platform
	// (there is no /bin/sh on Windows).
	existing, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	deps := VerifyDeps{
		Client: client, Critic: h.critic,
		Devmap:      func(context.Context, string) DevmapClient { return h.devmap },
		NewVerifier: func(string, string, string) (devcouncil.PathChecker, error) { return checker, nil },
		// A binary that exists, so the missing-verifier check is not what a
		// test is accidentally exercising.
		VerifierBinary: existing,
	}
	if configure != nil {
		configure(&deps)
	}
	h.runner, err = NewVerifyRunner(deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := h.runner.Close(); err != nil {
			t.Error(err)
		}
	})
	return h
}

func (h *verifyHarness) putItem(id, criteriaJSON string) {
	h.t.Helper()
	enhancementCall(h.t, h.client, "items.put", fmt.Sprintf(
		`{"request_id":"put-%s","id":%q,"expected_revision":0,"title":"fix E42","description":"d","acceptance_criteria":%s,"repository_ids":["r"],"primary_repository_id":"r"}`,
		id, id, criteriaJSON))
}

func (h *verifyHarness) params(item, request string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"request_id":%q,"item_id":%q,"worktree":%q,"base":%q,"head":"HEAD"}`, request, item, h.repo, h.base))
}

// change commits nothing: it leaves work in the tree, which is what an agent's
// finished task looks like to the verifier.
func (h *verifyHarness) change() {
	writeFile(h.t, h.repo, "pkg/a.go", "package pkg\n\nfunc A() int { return 1 }\n")
}

func (h *verifyHarness) start(item, request string) VerifyResult {
	h.t.Helper()
	result, err := h.runner.Start(context.Background(), h.params(item, request))
	if err != nil {
		h.t.Fatalf("Start: %v", err)
	}
	return result
}

// settled starts a verification and waits for its verdict.
func (h *verifyHarness) settled(item, request string) VerifyRecord {
	h.t.Helper()
	h.start(item, request)
	return h.wait(item, request)
}

func (h *verifyHarness) wait(item, request string) VerifyRecord {
	h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		got, err := h.runner.Get(context.Background(), json.RawMessage(fmt.Sprintf(`{"item_id":%q,"request_id":%q}`, item, request)))
		if err != nil {
			h.t.Fatalf("Get: %v", err)
		}
		if got.Record.State == verifySettled {
			return got.Record
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatal("verification did not settle")
	return VerifyRecord{}
}

func requireDegraded(t *testing.T, record VerifyRecord, want string) {
	t.Helper()
	if record.Outcome != VerifyDegraded {
		t.Fatalf("outcome = %q, want degraded (record %+v)", record.Outcome, record)
	}
	all := strings.Join(record.Degraded, "\n")
	if rigor := record.Rigor; rigor != nil {
		all += "\n" + strings.Join(rigor.Degraded, "\n") + "\n" + strings.Join(rigor.Omitted, "\n")
	}
	if !strings.Contains(all, want) {
		t.Fatalf("degraded reasons do not name %q:\n%s", want, all)
	}
}

func TestVerifyPassesOnlyWhenEveryCheckRanAndEveryCriterionIsMet(t *testing.T) {
	checker := passingChecker()
	h := newVerifyHarness(t, []string{"adds A", "A returns 1"}, func(d *VerifyDeps) {
		d.NewVerifier = func(string, string, string) (devcouncil.PathChecker, error) { return checker, nil }
		d.Command = "operator-verify-command"
	})
	h.change()
	record := h.settled("t", "req-1")
	if record.Outcome != VerifyPassed || len(record.Degraded) != 0 {
		t.Fatalf("outcome = %q degraded = %v, want a clean pass", record.Outcome, record.Degraded)
	}
	if len(record.Criteria) != 2 || record.Criteria[0].Status != devcouncil.CriterionMet || record.Criteria[1].Status != devcouncil.CriterionMet {
		t.Fatalf("criteria = %+v", record.Criteria)
	}
	if got := strings.Join(checker.paths, ","); got != "pkg/a.go" {
		t.Fatalf("verifier saw paths %q, want only the changed file", got)
	}
	if checker.command != "operator-verify-command" {
		t.Fatalf("verifier ran %q, want the operator's command", checker.command)
	}
	if record.Tests == nil || !record.Tests.Queried || len(record.Tests.Candidates) != 1 || record.Tests.Candidates[0] != "pkg/a_test.go" {
		t.Fatalf("tests = %+v", record.Tests)
	}
}

func TestVerifyRecordIsPersistedInTheStoreAsEvidence(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.change()
	record := h.settled("t", "req-1")
	rows, truncated, err := h.client.EvidenceList(context.Background(), "t")
	if err != nil || truncated {
		t.Fatalf("EvidenceList: %v truncated=%v", err, truncated)
	}
	var found VerifyRecord
	for _, row := range rows {
		if row.Type == verifyEvidenceType {
			if err := json.Unmarshal(row.DataJSON, &found); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if found.RequestID != "req-1" || found.State != verifySettled || found.Outcome != record.Outcome {
		t.Fatalf("stored record = %+v, want the settled verdict", found)
	}
}

func TestVerifyUntrackedFileIsInTheChangedSetAndFailsARigorCheck(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds B"}, func(d *VerifyDeps) {
		d.VerifierBinary = testsupport.DCVerify(t)
		d.NewVerifier = nil // the real path verifier and the real dcverify
	})
	// Never added to git: the agent's most ordinary act, and the one `git diff`
	// alone cannot see.
	writeFile(t, h.repo, "pkg/b.go", "package pkg\n\n// B is not written yet: unimplemented!()\nfunc B() int { panic(\"TODO\") }\n")
	record := h.settled("t", "req-1")
	if record.Outcome != VerifyFailed {
		t.Fatalf("outcome = %q, want failed by the stub in the untracked file (record %+v)", record.Outcome, record)
	}
	if record.Changes.Untracked != 1 || !strings.Contains(strings.Join(record.Changes.Paths, ","), "pkg/b.go") {
		t.Fatalf("changes = %+v, want the untracked file counted and listed", record.Changes)
	}
	if record.Rigor == nil || !strings.Contains(strings.Join(record.Rigor.Findings, "\n"), "pkg/b.go") {
		t.Fatalf("rigor = %+v, want a finding about pkg/b.go", record.Rigor)
	}
}

func TestVerifyMissingDcverifyIsDegradedNotPassed(t *testing.T) {
	for name, binary := range map[string]string{"unset": "", "not on disk": "/nonexistent/dcverify"} {
		t.Run(name, func(t *testing.T) {
			h := newVerifyHarness(t, []string{"adds A"}, func(d *VerifyDeps) {
				d.VerifierBinary = binary
				d.NewVerifier = nil
			})
			h.change()
			requireDegraded(t, h.settled("t", "req-1"), "dcverify")
		})
	}
}

func TestVerifyStaleDevmapIndexIsDegraded(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.devmap.status.IsFresh = false
	reason := "source tree differs from the indexed generation"
	h.devmap.status.DegradedReason = &reason
	h.change()
	requireDegraded(t, h.settled("t", "req-1"), "stale")
}

func TestVerifyUnbuiltDevmapIndexIsDegraded(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.devmap.statusErr = errors.New("no devmap database")
	h.change()
	requireDegraded(t, h.settled("t", "req-1"), "devmap")
}

func TestVerifyAffectedTestsWalkIncompleteIsDegraded(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.devmap.tests = `{"items":[{"path":"pkg/a_test.go","depth":1}],"resolution":"Available","shown":1,"total":1,"hidden":0,"truncated":false,"tokens_used":3,"walk_incomplete":"the walk did not complete: stopped at depth 3"}`
	h.change()
	record := h.settled("t", "req-1")
	requireDegraded(t, record, "walk_incomplete")
	if record.Tests.WalkIncomplete == "" {
		t.Fatalf("the incompleteness was not recorded: %+v", record.Tests)
	}
}

// The walk_incomplete note quotes receiver text from source files. It is
// recorded in the verify record, which the model and the workbench read, so the
// sample stays out of it.
func TestVerifyWalkIncompleteNoteWithholdsCallSiteSamples(t *testing.T) {
	const note = `1 call site(s) the resolver could not bind name a symbol this answer reached (ZQ97LEAK_sk_live.run) — an untyped receiver — so callers through them are not in it`
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.devmap.tests = `{"items":[{"path":"pkg/a_test.go","depth":1}],"resolution":"Available","shown":1,"total":1,"hidden":0,"truncated":false,"tokens_used":3,"walk_incomplete":"` + note + `"}`
	h.change()
	record := h.settled("t", "req-1")
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "ZQ97LEAK") {
		t.Errorf("a call-site sample reached the verify record: %s", encoded)
	}
	requireDegraded(t, record, "walk_incomplete")
	if !strings.Contains(record.Tests.WalkIncomplete, "1 call site(s)") {
		t.Errorf("the count was lost: %q", record.Tests.WalkIncomplete)
	}
}

func TestVerifyAffectedTestsOverTheDevmapLimitAreQueriedInBatches(t *testing.T) {
	h := newVerifyHarness(t, []string{"the change is tested"}, nil)
	h.devmap.batchLimit = 16
	for i := 0; i < 17; i++ {
		writeFile(t, h.repo, fmt.Sprintf("pkg/f%d.go", i), "package pkg\n")
	}
	rec := h.settled("t", "req-batch")
	if h.devmap.queries.Load() < 2 {
		t.Fatalf("queries = %d, want at least 2", h.devmap.queries.Load())
	}
	if got := h.devmap.targets.Load(); got > 16 {
		t.Fatalf("last batch = %d, want at most 16", got)
	}
	for _, d := range rec.Degraded {
		if strings.Contains(d, "at most 16") {
			t.Fatalf("a batched query was refused: %s", d)
		}
	}
}

func TestVerifyAffectedTestsTruncatedIsDegraded(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.devmap.tests = `{"items":[{"path":"pkg/a_test.go","depth":1}],"resolution":"Available","shown":1,"total":3,"hidden":2,"truncated":true,"tokens_used":3}`
	h.change()
	record := h.settled("t", "req-1")
	requireDegraded(t, record, "truncated")
	if !record.Tests.Truncated || record.Tests.Total != 3 {
		t.Fatalf("tests = %+v, want truncated with both counts carried", record.Tests)
	}
}

func TestVerifyEmptyChangeSetIsDegraded(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	record := h.settled("t", "req-1") // nothing changed since base
	requireDegraded(t, record, "empty")
	if h.critic.calls.Load() != 0 {
		t.Fatal("a critic was asked to judge a change that does not exist")
	}
}

func TestVerifyCriticWithNoVerdictLineIsDegraded(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.critic.answer = func(context.Context, string, int) (string, error) {
		return "Looks fine to me, nothing wrong.", nil
	}
	h.change()
	record := h.settled("t", "req-1")
	requireDegraded(t, record, "no verdict")
	if record.Criteria[0].Status == devcouncil.CriterionMet {
		t.Fatal("a criterion nobody judged was reported met")
	}
}

func TestVerifyCriticWithConflictingVerdictLinesIsDegraded(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.critic.answer = func(context.Context, string, int) (string, error) {
		return "MANVI-VERDICT[1]: PASS\nMANVI-VERDICT[1]: FAIL\n", nil
	}
	h.change()
	record := h.settled("t", "req-1")
	requireDegraded(t, record, "conflict")
	if record.Criteria[0].Status != devcouncil.CriterionConflict {
		t.Fatalf("criterion = %+v", record.Criteria[0])
	}
}

func TestVerifyCriticFailureIsDegraded(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.critic.answer = func(context.Context, string, int) (string, error) { return "", errors.New("provider down") }
	h.change()
	requireDegraded(t, h.settled("t", "req-1"), "critic")
}

func TestVerifyChangedPathListCappedAt128IsDegraded(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds files"}, func(d *VerifyDeps) {
		d.VerifierBinary = testsupport.DCVerify(t)
		d.NewVerifier = nil
	})
	for i := range 130 {
		writeFile(t, h.repo, fmt.Sprintf("gen/f%03d.go", i), "package gen\n")
	}
	record := h.settled("t", "req-1")
	requireDegraded(t, record, "more than 128 paths")
	if record.Changes.Total != 130 {
		t.Fatalf("total = %d, want the true count 130", record.Changes.Total)
	}
}

func TestVerifyCriterionTheCriticDidNotAddressIsUnmet(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A", "handles errors"}, nil)
	h.critic.answer = func(context.Context, string, int) (string, error) {
		return "Only the first one:\nMANVI-VERDICT[1]: PASS\n", nil
	}
	h.change()
	record := h.settled("t", "req-1")
	if record.Outcome != VerifyFailed {
		t.Fatalf("outcome = %q, want failed: criterion 2 was never addressed", record.Outcome)
	}
	if record.Criteria[1].Status != devcouncil.CriterionUnaddressed {
		t.Fatalf("criterion 2 = %+v, want unaddressed", record.Criteria[1])
	}
}

func TestVerifyFailedCriterionFailsWithTheCriticsObjection(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.critic.answer = func(context.Context, string, int) (string, error) {
		return "MANVI-VERDICT[1]: FAIL\n- A never checks its input\n", nil
	}
	h.change()
	record := h.settled("t", "req-1")
	if record.Outcome != VerifyFailed || len(record.Criteria[0].Findings) != 1 {
		t.Fatalf("record = %+v", record)
	}
}

func TestVerifyTaskWithNoCriteriaIsDegraded(t *testing.T) {
	h := newVerifyHarness(t, nil, nil)
	h.change()
	requireDegraded(t, h.settled("t", "req-1"), "no acceptance criteria")
}

func TestVerifyOperatorCommandFailureFailsTheTask(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, func(d *VerifyDeps) {
		d.VerifierBinary = testsupport.DCVerify(t)
		d.NewVerifier = nil
		d.Command = "exit 3"
	})
	h.change()
	record := h.settled("t", "req-1")
	if record.Outcome != VerifyFailed || record.Rigor == nil || !strings.Contains(strings.Join(record.Rigor.Findings, "\n"), "exited 3") {
		t.Fatalf("record = %+v", record)
	}
}

func TestVerifyRequestIgnoresUnknownFieldsWithoutExecutingThem(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	// Unknown wire fields are ignored by the permissive decoder rather than
	// returning E_BAD_REQUEST, and cannot alter verification inputs.
	for i, field := range []string{`"command":"rm -rf /"`, `"paths":["a.go"]`, `"criteria":["x"]`} {
		raw := fmt.Sprintf(`{"request_id":"r-%d","item_id":"t","worktree":%q,"base":%q,"head":"HEAD",%s}`, i, h.repo, h.base, field)
		if _, err := h.runner.Start(context.Background(), json.RawMessage(raw)); err != nil {
			t.Fatalf("a request carrying unknown field %s was refused: %v", field, err)
		}
	}
}

func TestVerifyRefusesBadInputBeforeClaiming(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	cases := map[string]string{
		"relative worktree": fmt.Sprintf(`{"request_id":"r","item_id":"t","worktree":"repo","base":%q,"head":"HEAD"}`, h.base),
		"option as base":    fmt.Sprintf(`{"request_id":"r","item_id":"t","worktree":%q,"base":"--output=/tmp/x","head":"HEAD"}`, h.repo),
		"unknown revision":  fmt.Sprintf(`{"request_id":"r","item_id":"t","worktree":%q,"base":"nope","head":"HEAD"}`, h.repo),
		"unknown item":      fmt.Sprintf(`{"request_id":"r","item_id":"missing","worktree":%q,"base":%q,"head":"HEAD"}`, h.repo, h.base),
		"not a worktree":    fmt.Sprintf(`{"request_id":"r","item_id":"t","worktree":%q,"base":%q,"head":"HEAD"}`, t.TempDir(), h.base),
		"head is not HEAD":  fmt.Sprintf(`{"request_id":"r","item_id":"t","worktree":%q,"base":%q,"head":%q}`, h.repo, h.base, h.base),
	}
	gitIn(t, h.repo, "commit", "-q", "--allow-empty", "-m", "second")
	for name, raw := range cases {
		if _, err := h.runner.Start(context.Background(), json.RawMessage(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if rows, _, _ := h.client.EvidenceList(context.Background(), "t"); len(rows) != 0 {
		t.Fatalf("a refused request left %d evidence rows behind", len(rows))
	}
}

func TestVerifyRetryReturnsTheSameRecordAndDoesNotRerunTheCritic(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.change()
	first := h.settled("t", "req-1")
	again := h.start("t", "req-1")
	if !again.Replayed || again.Record.State != verifySettled || again.Record.RunID != first.RunID || again.Record.Outcome != first.Outcome {
		t.Fatalf("retry = %+v, want the settled record replayed", again)
	}
	if h.critic.calls.Load() != 1 {
		t.Fatalf("critic ran %d times, want 1", h.critic.calls.Load())
	}
}

func TestVerifyRetryWhileRunningReplaysTheClaim(t *testing.T) {
	release := make(chan struct{})
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.critic.answer = func(ctx context.Context, p string, n int) (string, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return allPass(ctx, p, n)
	}
	h.change()
	h.start("t", "req-1")
	again := h.start("t", "req-1")
	if !again.Replayed || again.Record.State != verifyRunning {
		t.Fatalf("retry = %+v, want the running claim", again)
	}
	close(release)
	h.wait("t", "req-1")
	if h.critic.calls.Load() != 1 {
		t.Fatalf("critic ran %d times, want 1", h.critic.calls.Load())
	}
}

func TestVerifyRequestIDCannotBeReusedForAnotherRange(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.change()
	h.settled("t", "req-1")
	raw := fmt.Sprintf(`{"request_id":"req-1","item_id":"t","worktree":%q,"base":"HEAD","head":"HEAD"}`, h.repo)
	if _, err := h.runner.Start(context.Background(), json.RawMessage(raw)); err == nil || !strings.Contains(err.Error(), "request_conflict") {
		t.Fatalf("err = %v, want request_conflict", err)
	}
}

// The critic is handed the worktree it is to judge: the canonical root the
// request named, never something it has to infer from its own directory.
func TestVerifyHandsTheCriticTheWorktreeItJudges(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.change()
	h.settled("t", "req-1")
	h.critic.lastMu.Lock()
	defer h.critic.lastMu.Unlock()
	if h.critic.lastWorktree != h.repo {
		t.Fatalf("the critic judged %q, want the verification's worktree %q", h.critic.lastWorktree, h.repo)
	}
}

func TestVerifyOrphanedRunningClaimSettlesDegradedWithoutRerunning(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	orphan := VerifyRecord{RequestID: "req-1", ItemID: "t", RunID: "verify-t-req-1", State: verifyRunning,
		Worktree: h.repo, Base: h.base, Head: "HEAD", StartedAt: "2026-01-01T00:00:00Z"}
	if err := h.runner.persist(context.Background(), orphan); err != nil {
		t.Fatal(err)
	}
	got := h.start("t", "req-1")
	if got.Record.State != verifySettled || got.Record.Outcome != VerifyDegraded {
		t.Fatalf("record = %+v, want an orphaned claim settled as degraded", got.Record)
	}
	if h.critic.calls.Load() != 0 {
		t.Fatal("an orphaned claim re-ran the critic")
	}
}

func TestVerifyJobDeadlineDegradesASlowCriticAndLeavesTheServerResponsive(t *testing.T) {
	h, _ := startUntilCriticAsked(t, nil,
		func(started chan<- struct{}) func(context.Context, string, int) (string, error) {
			return blockingCritic(started, make(chan struct{})) // a critic that never answers
		},
		func(h *verifyHarness) { verifyAnswersWhileTheCriticRuns(t, h) })
	requireDegraded(t, h.wait("t", "req-1"), "timed out")
}

// verifyAnswersWhileTheCriticRuns starts req-1 over the wire, beside two other
// requests, and requires the running claim back without waiting for the job.
func verifyAnswersWhileTheCriticRuns(t *testing.T, h *verifyHarness) {
	t.Helper()
	managed, err := NewManagedRunner(t.Context(), h.client, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return nil, errors.New("no session")
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = managed.Close() })

	begun := time.Now()
	responses := roundTrip(t, Options{Modules: []Module{WorkbenchModule{Client: h.client, Managed: managed, Verify: h.runner}}},
		Request{ID: "verify", Op: OpVerifyTask, Params: h.params("t", "req-1")},
		Request{ID: "stop", Op: opManagedStop, Params: json.RawMessage(`{"id":"none"}`)},
		Request{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})
	if len(responses) != 3 {
		t.Fatalf("got %d responses, want 3", len(responses))
	}
	for _, response := range byID(t, responses, "verify") {
		if !response.OK {
			t.Fatalf("verify was refused: %+v", response.Error)
		}
		var result VerifyResult
		if err := json.Unmarshal(response.Result, &result); err != nil || result.Record.State != verifyRunning {
			t.Fatalf("verify answered %s, want the running claim", response.Result)
		}
	}
	if time.Since(begun) > 5*time.Second {
		t.Fatalf("answering took %s; the op waited for the critic", time.Since(begun))
	}
}

func TestVerifyCloseCancelsAJobAndRecordsIt(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	started := make(chan struct{})
	h.critic.answer = func(ctx context.Context, _ string, _ int) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	}
	h.change()
	h.start("t", "req-1")
	<-started
	if err := h.runner.Close(); err != nil {
		t.Fatal(err)
	}
	// Read through a fresh runner: the process that cancelled it is gone.
	reader, err := NewVerifyRunner(VerifyDeps{Client: h.client, Critic: h.critic, Devmap: func(context.Context, string) DevmapClient { return h.devmap }})
	if err != nil {
		t.Fatal(err)
	}
	got, err := reader.Get(context.Background(), json.RawMessage(`{"item_id":"t","request_id":"req-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	requireDegraded(t, got.Record, "cancel")
}

func TestVerifyTwoItemsVerifyConcurrentlyWithoutCrossTalk(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.putItem("u", `["adds B"]`)
	var arrived sync.WaitGroup
	arrived.Add(2)
	barrier := make(chan struct{})
	go func() { arrived.Wait(); close(barrier) }()
	h.critic.answer = func(ctx context.Context, p string, n int) (string, error) {
		arrived.Done()
		select {
		case <-barrier: // both critics are inside Judge at once, or this never opens
		case <-time.After(10 * time.Second):
			return "", errors.New("the two verifications never overlapped")
		}
		if strings.Contains(p, "adds B") {
			return "MANVI-VERDICT[1]: FAIL\n- B is missing\n", nil
		}
		return allPass(ctx, p, n)
	}
	h.change()
	h.start("t", "req-t")
	h.start("u", "req-u")
	a, b := h.wait("t", "req-t"), h.wait("u", "req-u")
	if a.Outcome != VerifyPassed || b.Outcome != VerifyFailed {
		t.Fatalf("outcomes = %q / %q, want passed / failed; the two verdicts crossed or the run was not concurrent", a.Outcome, b.Outcome)
	}
	if a.ItemID != "t" || b.ItemID != "u" || a.RunID == b.RunID {
		t.Fatalf("records crossed: %+v / %+v", a, b)
	}
}

func TestVerifyTenThousandFileChangeIsBoundedAndDegraded(t *testing.T) {
	checker := passingChecker()
	h := newVerifyHarness(t, []string{"generates files"}, func(d *VerifyDeps) {
		d.NewVerifier = func(string, string, string) (devcouncil.PathChecker, error) { return checker, nil }
	})
	for i := range 10000 {
		writeFile(t, h.repo, fmt.Sprintf("gen/d%02d/f%05d.go", i%100, i), "package gen\n")
	}
	begun := time.Now()
	record := h.settled("t", "req-1")
	requireDegraded(t, record, "capped")
	if record.Changes.Total != 10000 || !record.Changes.Capped {
		t.Fatalf("changes total=%d capped=%v, want the true count and the cap reported", record.Changes.Total, record.Changes.Capped)
	}
	if len(record.Changes.Paths) > 128 {
		t.Fatalf("record lists %d paths, want a bounded sample", len(record.Changes.Paths))
	}
	if len(checker.paths) > maxVerifyChanged {
		t.Fatalf("verifier was handed %d paths, want at most %d", len(checker.paths), maxVerifyChanged)
	}
	if int(h.devmap.targets.Load()) > 128 {
		t.Fatalf("devmap was asked about %d targets, want at most 128", h.devmap.targets.Load())
	}
	if encoded, _ := json.Marshal(record); len(encoded) > maxVerifyRecordBytes {
		t.Fatalf("record is %d bytes, want at most %d", len(encoded), maxVerifyRecordBytes)
	}
	if time.Since(begun) > 60*time.Second {
		t.Fatalf("took %s", time.Since(begun))
	}
}

func TestVerifyOpsAreRegisteredOnlyWithARunner(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	with := opsOf(t, Options{Modules: []Module{WorkbenchModule{Client: h.client, Verify: h.runner}}})
	without := opsOf(t, Options{Modules: []Module{WorkbenchModule{Client: h.client}}})
	for _, op := range []string{OpVerifyTask, OpVerifyGet, OpVerifyCancel} {
		if !slices.Contains(with, op) || slices.Contains(without, op) {
			t.Fatalf("%s advertised with=%v without=%v", op, slices.Contains(with, op), slices.Contains(without, op))
		}
	}
}

func TestVerifyCancelStopsActiveJobAndReleasesLeaseWithinGrace(t *testing.T) {
	oldGrace := verifyStopGrace
	verifyStopGrace = 100 * time.Millisecond
	defer func() { verifyStopGrace = oldGrace }()

	for _, tc := range []struct {
		name           string
		ignoreCanceled bool
	}{
		{name: "responsive critic", ignoreCanceled: false},
		{name: "unresponsive critic bounded by verifyStopGrace", ignoreCanceled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			criticStarted := make(chan struct{})
			criticRelease := make(chan struct{})
			defer close(criticRelease)

			leaseHeld := make(chan struct{})
			leaseReleased := make(chan struct{})
			var leaseOnce sync.Once
			h := newVerifyHarness(t, []string{"adds A"}, func(d *VerifyDeps) {
				d.Lease = func(string) (func(), *Error) {
					close(leaseHeld)
					return func() { leaseOnce.Do(func() { close(leaseReleased) }) }, nil
				}
			})
			h.critic.answer = func(ctx context.Context, _ string, _ int) (string, error) {
				close(criticStarted)
				if tc.ignoreCanceled {
					<-criticRelease
					return "", errors.New("abandoned")
				}
				<-ctx.Done()
				return "", ctx.Err()
			}
			h.change()

			s := startSession(t, t.Context(), Options{Modules: []Module{
				WorkbenchModule{Client: h.client, Verify: h.runner},
			}})
			s.send("start", OpVerifyTask, string(h.params("t", "req-cancel")))
			startResp := s.await("start", 5*time.Second)
			if !startResp.OK {
				t.Fatalf("work.verify.task failed: %+v", startResp.Error)
			}
			select {
			case <-leaseHeld:
			case <-time.After(2 * time.Second):
				t.Fatal("verification did not acquire CheckoutLease")
			}
			select {
			case <-criticStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("critic did not start")
			}

			cancelBegun := time.Now()
			s.send("cancel", OpVerifyCancel, `{"request_id":"req-cancel"}`)
			cancelResp := s.await("cancel", time.Second)
			if !cancelResp.OK {
				t.Fatalf("work.verify.cancel failed: %+v", cancelResp.Error)
			}
			var res VerifyCancelResult
			if err := json.Unmarshal(cancelResp.Result, &res); err != nil {
				t.Fatal(err)
			}
			if res.RequestID != "req-cancel" || !res.Cancelled {
				t.Fatalf("cancel result = %+v, want {RequestID:req-cancel Cancelled:true}", res)
			}

			select {
			case <-leaseReleased:
			case <-time.After(verifyStopGrace + time.Second):
				t.Fatalf("CheckoutLease was not released within verifyStopGrace (%s)", verifyStopGrace)
			}
			if elapsed := time.Since(cancelBegun); elapsed > verifyStopGrace+500*time.Millisecond {
				t.Fatalf("CheckoutLease released after %v (verifyStopGrace=%v)", elapsed, verifyStopGrace)
			}

			// Unknown request_id returns cancelled=false without error.
			s.send("cancel-unknown", OpVerifyCancel, `{"request_id":"no-such-req"}`)
			unk := s.await("cancel-unknown", time.Second)
			if !unk.OK {
				t.Fatalf("cancel unknown failed: %+v", unk.Error)
			}
			var unkRes VerifyCancelResult
			if err := json.Unmarshal(unk.Result, &unkRes); err != nil {
				t.Fatal(err)
			}
			if unkRes.Cancelled {
				t.Fatalf("cancel unknown reported cancelled=true: %+v", unkRes)
			}
		})
	}
}

func TestVerifyAPanickingCheckSettlesDegradedInsteadOfEndingTheHost(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.critic.answer = func(context.Context, string, int) (string, error) { panic("critic exploded") }
	h.change()
	requireDegraded(t, h.settled("t", "req-1"), "crashed")
}

func TestVerifyAutoPerTaskCapStopsRepeatedAutoRunsButAllowsReplayAndManualVerify(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, func(d *VerifyDeps) {
		d.MaxAutoPerTask = 2
	})
	h.change()

	// Two distinct auto-verifications succeed up to the configured cap of 2.
	first := h.settled("t", "auto-t-head1")
	if first.Outcome != VerifyPassed {
		t.Fatalf("first auto outcome = %q, want passed", first.Outcome)
	}
	second := h.settled("t", "auto-t-head2")
	if second.Outcome != VerifyPassed {
		t.Fatalf("second auto outcome = %q, want passed", second.Outcome)
	}

	// Replaying an already-known auto request_id still replays cleanly at the cap.
	replayRaw, err := json.Marshal(VerifyTaskParams{
		RequestID: "auto-t-head2",
		ItemID:    "t",
		Worktree:  h.repo,
		Base:      h.base,
		Head:      "HEAD",
	})
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := h.runner.Start(context.Background(), replayRaw)
	if err != nil {
		t.Fatalf("replay at cap failed: %v", err)
	}
	if !replayed.Replayed || replayed.Record.RequestID != "auto-t-head2" {
		t.Fatalf("expected replay of auto-t-head2, got %+v", replayed)
	}

	// A third distinct auto-verification on the same task is refused with budget_exceeded.
	thirdRaw, err := json.Marshal(VerifyTaskParams{
		RequestID: "auto-t-head3",
		ItemID:    "t",
		Worktree:  h.repo,
		Base:      h.base,
		Head:      "HEAD",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.runner.Start(context.Background(), thirdRaw)
	var wbErr *store.WorkbenchError
	if !errors.As(err, &wbErr) || wbErr.Code != "budget_exceeded" {
		t.Fatalf("expected budget_exceeded on 3rd auto verification, got %v", err)
	}

	// Manual Verify on the same cap-held task still succeeds.
	manual := h.settled("t", "manual-t-head3-12345")
	if manual.Outcome != VerifyPassed {
		t.Fatalf("manual verify on cap-held task outcome = %q, want passed", manual.Outcome)
	}
}

func TestVerifyStartPreservesTypedErrorRetryableAndRefusesClosed(t *testing.T) {
	// Root refusal from canonicalRepoRoot returns typed *Error directly.
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	notRepo := t.TempDir()
	rawBadRoot, _ := json.Marshal(VerifyTaskParams{
		RequestID: "req-root", ItemID: "t", Worktree: notRepo, Base: "HEAD", Head: "HEAD",
	})
	_, err := h.runner.Start(context.Background(), rawBadRoot)
	var typed *Error
	if !errors.As(err, &typed) || typed.Code != ErrBadRoot || typed.Retryable {
		t.Fatalf("root refusal = %T (%v), want non-retryable *Error with code %s", err, err, ErrBadRoot)
	}
	if wire := workbenchHostError("verification", err); wire.Code != ErrBadRoot || wire.Retryable {
		t.Fatalf("wire root refusal = %+v, want non-retryable %s", wire, ErrBadRoot)
	}

	// Lease refusal returns typed *Error with Retryable preserved.
	leased := newVerifyHarness(t, []string{"adds A"}, func(d *VerifyDeps) {
		d.Lease = func(string) (func(), *Error) {
			return nil, &Error{Code: ErrHarnessBusy, Message: "held by harness", Retryable: true}
		}
	})
	_, err = leased.runner.Start(context.Background(), leased.params("t", "req-lease"))
	typed = nil
	if !errors.As(err, &typed) || typed.Code != ErrHarnessBusy || !typed.Retryable {
		t.Fatalf("lease refusal = %T (%v), want retryable *Error with code %s", err, err, ErrHarnessBusy)
	}
	if wire := workbenchHostError("verification", err); wire.Code != ErrHarnessBusy || !wire.Retryable {
		t.Fatalf("wire lease refusal = %+v, want retryable %s", wire, ErrHarnessBusy)
	}

	// Closed runner returns a non-retryable E_CLOSED refusal.
	if err := h.runner.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = h.runner.Start(context.Background(), h.params("t", "req-closed"))
	wire := workbenchHostError("verification", err)
	if wire.Code != ErrClosed || wire.Retryable {
		t.Fatalf("closed refusal = %+v, want non-retryable %s", wire, ErrClosed)
	}
}

// TestEncodeVerifyRecordDemotesPassedWhenShortened pins probe OC-01: a passing
// verification record whose lists must be shortened to fit maxVerifyRecordBytes
// appends a shortening note to Degraded and must be demoted to VerifyDegraded,
// while a failed record shortened for storage remains VerifyFailed.
func TestEncodeVerifyRecordDemotesPassedWhenShortened(t *testing.T) {
	oversizedPaths := make([]string, 0, 1200)
	for i := range 1200 {
		oversizedPaths = append(oversizedPaths, fmt.Sprintf("pkg/very/long/directory/name/subdir_%02d/file_%05d.go", i%50, i))
	}
	oversizedCandidates := make([]string, 0, 1200)
	for i := range 1200 {
		oversizedCandidates = append(oversizedCandidates, fmt.Sprintf("pkg/very/long/directory/name/subdir_%02d/file_%05d_test.go", i%50, i))
	}

	t.Run("passed record is demoted to degraded", func(t *testing.T) {
		rec := VerifyRecord{
			RequestID: "req-oc01-pass",
			ItemID:    "item-oc01",
			RunID:     "run-oc01",
			State:     verifySettled,
			Outcome:   VerifyPassed,
			Changes:   VerifyChanges{Total: len(oversizedPaths), Paths: oversizedPaths},
			Tests:     &VerifyTests{Candidates: oversizedCandidates},
		}
		raw, err := encodeVerifyRecord(rec, &verifyOwner{PID: 1})
		if err != nil {
			t.Fatalf("encodeVerifyRecord: %v", err)
		}
		if len(raw) > maxVerifyRecordBytes {
			t.Fatalf("encoded length = %d, want <= %d", len(raw), maxVerifyRecordBytes)
		}
		var decoded VerifyRecord
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal encoded record: %v", err)
		}
		if decoded.Outcome != VerifyDegraded {
			t.Fatalf("outcome = %q, want %q when record was shortened", decoded.Outcome, VerifyDegraded)
		}
		if len(decoded.Degraded) == 0 {
			t.Fatalf("degraded is empty, want shortening notice")
		}
	})

	t.Run("failed record stays failed when shortened", func(t *testing.T) {
		rec := VerifyRecord{
			RequestID: "req-oc01-fail",
			ItemID:    "item-oc01",
			RunID:     "run-oc01-fail",
			State:     verifySettled,
			Outcome:   VerifyFailed,
			Changes:   VerifyChanges{Total: len(oversizedPaths), Paths: oversizedPaths},
			Tests:     &VerifyTests{Candidates: oversizedCandidates},
		}
		raw, err := encodeVerifyRecord(rec, &verifyOwner{PID: 1})
		if err != nil {
			t.Fatalf("encodeVerifyRecord: %v", err)
		}
		var decoded VerifyRecord
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal encoded record: %v", err)
		}
		if decoded.Outcome != VerifyFailed {
			t.Fatalf("outcome = %q, want %q when failed record is shortened", decoded.Outcome, VerifyFailed)
		}
		if len(decoded.Degraded) == 0 {
			t.Fatalf("degraded is empty, want shortening notice")
		}
	})
}

func TestEncodeVerifyRecordDemotesTruncatedPass(t *testing.T) {
	paths := make([]string, 0, 2000)
	for i := range 2000 {
		paths = append(paths, fmt.Sprintf("pkg/subpkg/very_long_directory_name_%04d/file_%04d.go", i, i))
	}
	base := VerifyRecord{
		RequestID: "req-oc01",
		ItemID:    "item-oc01",
		RunID:     "verify-item-oc01-req-oc01",
		State:     verifySettled,
		Outcome:   VerifyPassed,
		Changes: VerifyChanges{
			Total: len(paths),
			Paths: paths,
		},
		Degraded: []string{},
		Criteria: []VerifyCriterion{},
	}

	raw, err := encodeVerifyRecord(base, &verifyOwner{PID: 1})
	if err != nil {
		t.Fatalf("encodeVerifyRecord(VerifyPassed) error: %v", err)
	}
	if len(raw) > maxVerifyRecordBytes {
		t.Fatalf("encoded length = %d, want <= %d", len(raw), maxVerifyRecordBytes)
	}
	decoded, _, err := decodeStoredVerify(raw)
	if err != nil {
		t.Fatalf("decodeStoredVerify error: %v", err)
	}
	if decoded.Outcome != VerifyDegraded {
		t.Fatalf("truncated passing record outcome = %q, want %q", decoded.Outcome, VerifyDegraded)
	}
	if len(decoded.Degraded) == 0 {
		t.Fatalf("truncated passing record degraded = %v, want non-empty", decoded.Degraded)
	}

	failed := base
	failed.Outcome = VerifyFailed
	rawFailed, err := encodeVerifyRecord(failed, &verifyOwner{PID: 1})
	if err != nil {
		t.Fatalf("encodeVerifyRecord(VerifyFailed) error: %v", err)
	}
	decodedFailed, _, err := decodeStoredVerify(rawFailed)
	if err != nil {
		t.Fatalf("decodeStoredVerify(VerifyFailed) error: %v", err)
	}
	if decodedFailed.Outcome != VerifyFailed {
		t.Fatalf("truncated failing record outcome = %q, want %q", decodedFailed.Outcome, VerifyFailed)
	}
	if len(decodedFailed.Degraded) == 0 {
		t.Fatalf("truncated failing record degraded = %v, want non-empty", decodedFailed.Degraded)
	}
}
