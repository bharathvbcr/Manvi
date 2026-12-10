package serve

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/repomap"
)

// Posture decides what a policy denial means when there is no DevCouncil task.
//
// The gates were written for a harness that always has one: EvaluateFileChange
// and EvaluateCommand both reach a `task == nil` rung and deny there, with
// RuleNoTask and RuleCommandNoLease. That is right for DevCouncil, where a
// missing lease is a real error, and wrong for an embedding host — an editor,
// an IDE, a desktop app — which has no task model to be missing. Run unchanged
// in such a host, the gates deny every write and every command, and the host's
// only options are to ignore them entirely or to not use them.
//
// So the taskless case is made explicit rather than left to the caller to work
// around. The split is not invented for this: the ladder already separates the
// rules that protect the repository and its credentials, which run *before*
// the task rung and carry Severity Hard, from the rules that describe a task's
// declared scope, which run after and carry Severity Soft. A host without
// tasks wants exactly the first set.
type Posture string

// hostScopeID names the synthesised task a host's declared scope travels as.
//
// It is a fixed, obviously-not-a-task-id string so that a decision carrying it
// is recognisable as a host scope wherever one surfaces — a log line, an audit,
// a grant ledger — rather than being mistaken for a real DevCouncil task that
// nobody can find.
const hostScopeID = "host-scope"

const (
	// PostureDevCouncil is the harness's own posture: a task is required, and
	// its absence is a denial.
	PostureDevCouncil Posture = "devcouncil"
	// PostureHost is for an embedding host with no task model. Hard rules are
	// enforced unchanged; a Soft denial — which is only ever a statement about
	// a task's scope — is demoted to an allow that records why.
	//
	// The demotion is recorded in Decision.Demoted, so it is not the same
	// value as a clean allow: Decision.Clean() stays false, and a host or an
	// audit that summarises a run cannot mistake "no task model here" for "the
	// rules passed".
	PostureHost Posture = "host"
)

// ResolvePostureTier maps the serve-plane posture (`host` or `devcouncil`),
// operator harness posture (`strict`, `dev`, or `yolo`), and effective hard-rule
// enforcement onto the canonical three-tier enforcement matrix.
//
//   - Hard rules off or harness posture `yolo` -> `yolo`
//   - Harness posture `dev` or serve posture `host` (demotes taskless soft rules) -> `dev`
//   - Otherwise (`devcouncil` with hard rules enforced and `strict` posture) -> `strict`
func ResolvePostureTier(servePosture Posture, harnessPosture string, hardRules bool) string {
	norm := strings.ToLower(strings.TrimSpace(harnessPosture))
	if !hardRules || norm == flags.PostureYolo {
		return flags.PostureYolo
	}
	if norm == flags.PostureDev || servePosture == PostureHost {
		return flags.PostureDev
	}
	return flags.PostureStrict
}

// beyondPosture mirrors tui.beyondPosture: drops the weakened entry for the
// posture currently in force when that posture is relaxed, so the posture
// reason and the weakened-flag count never double-report the same setting.
func beyondPosture(posture string, weak []string) []string {
	if !flags.DescribePosture(posture).Relaxed {
		return weak
	}
	current := flags.HarnessPosture + "=" + posture
	out := make([]string, 0, len(weak))
	for _, w := range weak {
		if w == current || strings.HasPrefix(w, current+" ") {
			continue
		}
		out = append(out, w)
	}
	return out
}

// BuildGovernanceSummary computes the authoritative cross-surface governance
// summary matching tui.Status.StrictSummary verbatim.
func BuildGovernanceSummary(
	postureTier string,
	servePosture Posture,
	weakenedFlags []string,
	degradedChecks []string,
	activeGrantCount int,
) GovernanceSummary {
	reasons := make([]string, 0, 4)
	if effect := flags.DescribePosture(postureTier); effect.Relaxed {
		reasons = append(reasons, effect.Short)
	}
	if weak := beyondPosture(postureTier, weakenedFlags); len(weak) > 0 {
		reasons = append(reasons, fmt.Sprintf("%d safety flag(s) off default", len(weak)))
	}
	if len(degradedChecks) > 0 {
		reasons = append(reasons, fmt.Sprintf("%d check(s) could not run", len(degradedChecks)))
	}
	if activeGrantCount > 0 {
		reasons = append(reasons, fmt.Sprintf("%d override(s) applied", activeGrantCount))
	}

	weakCopy := make([]string, len(weakenedFlags))
	copy(weakCopy, weakenedFlags)
	degradedCopy := make([]string, len(degradedChecks))
	copy(degradedCopy, degradedChecks)

	return GovernanceSummary{
		PostureTier:      postureTier,
		ServePosture:     string(servePosture),
		StrictRun:        len(reasons) == 0,
		NonStrictReasons: reasons,
		WeakenedFlags:    weakCopy,
		DegradedChecks:   degradedCopy,
		ActiveGrantCount: activeGrantCount,
	}
}

// recordDegraded remembers any degraded checks reported on a policy decision so
// governance.status surfaces them persistently across the session.
func (s *Server) recordDegraded(degraded []string) {
	if len(degraded) == 0 {
		return
	}
	s.degradedMu.Lock()
	defer s.degradedMu.Unlock()
	for _, name := range degraded {
		if name == "" || slices.Contains(s.degradedChecks, name) {
			continue
		}
		s.degradedChecks = append(s.degradedChecks, name)
	}
}

// governanceSummary constructs the current read-only GovernanceSummary for the
// server, optionally querying active grants for root.
func (s *Server) governanceSummary(root string) GovernanceSummary {
	s.degradedMu.Lock()
	degraded := make([]string, len(s.degradedChecks))
	copy(degraded, s.degradedChecks)
	s.degradedMu.Unlock()

	grants := s.activeGrantCount
	if root != "" && s.activeGrants != nil {
		grants = s.activeGrants(root)
	}
	return BuildGovernanceSummary(s.postureTier, s.posture, s.weakenedFlags, degraded, grants)
}

// governanceStatus answers the read-only governance.status op.
func (s *Server) governanceStatus(raw json.RawMessage) (any, *Error) {
	var p GovernanceStatusParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, badRequest("governance.status params: %v", err)
		}
	}
	return s.governanceSummary(p.Root), nil
}

// demote resolves a decision under the posture.
//
// Only Soft denials move. A Hard denial is by definition one no task scope
// could authorise — a write to .env, a path outside the root, a force push
// over a protected branch — and those are the rules the host is embedding the
// gate *for*. A Warn already allows and is passed through with its note.
func (p Posture) demote(d policy.Decision, reason string) policy.Decision {
	if p != PostureHost || d.Action != policy.Deny || d.Severity != policy.Soft {
		return d
	}
	demoted := d
	demoted.Action = policy.Allow
	demoted.Demoted = reason
	// Rule and Severity are deliberately preserved. The decision still records
	// which rung fired, so a host that later grows a task model can find every
	// place this posture was carrying it.
	return demoted
}

// commandAllowlistDefault reports how policy.check.command resolves unlisted
// commands when enforce_allowlist is false: PostureHost demotes them while
// PostureDevCouncil enforces them.
func (p Posture) commandAllowlistDefault() string {
	if p == PostureDevCouncil {
		return "enforce"
	}
	return "demote"
}

// FileCheckParams is one file-write evaluation.
type FileCheckParams struct {
	// Root is the project root every path is resolved against. Required: the
	// outside-root rung is meaningless without it, and defaulting it to the
	// process working directory would silently evaluate against whatever
	// directory the host happened to spawn the sidecar from.
	Root string `json:"root"`
	// Path is the file the host is about to write, absolute or root-relative.
	Path string `json:"path"`
	// Op is create, modify, delete, or write. Empty means write — the
	// unspecialised form a tool reports when it does not know which it is.
	Op string `json:"op,omitempty"`
	// Internal exempts the caller from the restricted-path rung and from the
	// prompt-input rung (AGENTS.md, CLAUDE.md, GEMINI.md, mcp.json, plugin
	// manifests, skill roots), for writes a host makes on the harness's behalf.
	// Manvi's own materialisation of instructions does not come through this
	// field; it asks the policy in-process (harness_materialise.go). It
	// is a host-trust assertion, not a property of the path: the host that sets
	// it vouches that neither the flag nor the path came from model output, so
	// a value derived from anything a model produced must never reach it. It
	// does not exempt the secret-path rung, and a command's redirections are
	// always judged with it false. A host should otherwise leave it false; it
	// is not a general escape hatch.
	Internal bool `json:"internal,omitempty"`
	// Scope is the task this write belongs to, as the host declares it.
	//
	// Optional, and absent means exactly what it always meant: no task model,
	// so the ladder stops at task.absent and PostureHost demotes it. A host
	// that has grown a task model sends one, and then the scope rungs —
	// scope.unplanned, scope.read_only, scope.operation,
	// task.forbidden_change — can finally fire against something real.
	Scope *HostScope `json:"scope,omitempty"`
}

// HostScope is the task a host declares a write or command belongs to.
//
// It exists because the scope rules were unreachable from this plane. The gate
// measures a write against a *dc.Task, and this plane had none to give it, so
// every host write stopped at task.absent long before a scope rung could run.
// A host with its own notion of a task — a checked-out DevCouncil task bound to
// a worktree, say — can now hand that notion over and be judged against it.
type HostScope struct {
	// TaskID is the host's identifier for the work in progress. It replaces
	// hostScopeID on the resulting decision, so an audit can trace a verdict
	// back to the task it was measured against rather than to a placeholder.
	TaskID string `json:"task_id"`
	// PlannedFiles is the scope the plan declared, as repo-relative paths.
	//
	// An empty list is a real value and not a missing one: it means the task
	// authorises no file at all, and every write is unplanned. That is the
	// fail-closed reading, and it is the one a host gets if it sends a task id
	// with no files.
	PlannedFiles []string `json:"planned_files,omitempty"`
	// ForbiddenChanges are paths the task must not touch whatever else it
	// authorises.
	ForbiddenChanges []string `json:"forbidden_changes,omitempty"`
	// Worktree is the checkout the host is acting in. Carried for the record
	// rather than for the ladder, which judges paths against Root.
	Worktree string `json:"worktree,omitempty"`
	// AllowedCommands are the commands the task authorises, in fnmatch form.
	// policy.check.command honours them alongside the request's own
	// AllowedCommands; a file check has no use for them.
	//
	// This field was missing while GitPulse sent it, so decoding dropped it and
	// every command a bound task authorised came back command.not_allowed. Like
	// the top-level list it is a statement of intent: the hard rules run before
	// any allowlist, so naming a command here never admits one they refuse.
	AllowedCommands []string `json:"allowed_commands,omitempty"`
}

// task renders the declared scope as the task the gate measures against.
//
// AllowedChange is set to the operation being judged, because this plane's
// scope has no per-file operation model: a host says "these files are in
// scope", not "this file may be modified but not deleted". Claiming a
// narrower permission than the host expressed would refuse writes it meant to
// authorise; claiming a wider one would authorise writes it did not.
func (h *HostScope) task(op dc.Operation) *dc.Task {
	if h == nil {
		return nil
	}
	id := h.TaskID
	if id == "" {
		// A scope with no id is still a scope. Naming it after the placeholder
		// keeps every decision's TaskID non-empty, which the grant ledger and
		// the override seam both rely on.
		id = hostScopeID
	}
	// The unspecialised write is not itself a change a plan can permit: the
	// operation rung accepts OpWrite only against create or modify. Stamping
	// "write" onto the plan refused every redirection into a planned file as
	// scope.operation. Modify is the narrowest change OpWrite satisfies.
	change := dc.AllowedChange(op)
	if op == dc.OpWrite {
		change = dc.ChangeModify
	}
	planned := make([]dc.PlannedFile, 0, len(h.PlannedFiles))
	for _, f := range h.PlannedFiles {
		planned = append(planned, dc.PlannedFile{Path: f, AllowedChange: change})
	}
	return &dc.Task{
		ID:               id,
		Title:            "host-declared scope",
		PlannedFiles:     planned,
		ForbiddenChanges: h.ForbiddenChanges,
	}
}

// CommandCheckParams is one shell-command evaluation.
type CommandCheckParams struct {
	// Command is the command line as it would be run.
	Command string `json:"command"`
	// Root is the project root a redirection target is resolved against.
	//
	// Required only when the command actually redirects, and refused rather
	// than defaulted when it does. A command line writes files through its
	// redirections — `cmd > .env` is a write to .env whatever the allowlist
	// says about cmd — and judging those needs a root, because the secret,
	// restricted and outside-root rungs are all statements about a path's
	// position in a repository.
	//
	// The absence of a root is answered with E_BAD_REQUEST rather than with a
	// decision carrying a "not checked" marker. A marker is only as good as the
	// host's willingness to read it, and a host that ignores it would receive
	// `echo x > /etc/sudoers` as an ordinary allow. Refusing puts the fault
	// where it can be fixed — in the request — and cannot be overlooked.
	//
	// A command with no redirection never consults it, so a host that only
	// checks plain commands keeps sending exactly what it always sent.
	Root string `json:"root,omitempty"`
	// AllowedCommands is the host's own allowlist, in fnmatch form.
	AllowedCommands []string `json:"allowed_commands,omitempty"`
	// Scope is the task this command belongs to, as the host declares it.
	//
	// Carried so that a command line's *redirection targets* are judged against
	// the same scope its files would be. Without it, `echo x > out-of-scope.ts`
	// would be measured against no task while a direct write to the same path
	// was measured against one — the same write, two answers, depending only on
	// which surface asked.
	Scope *HostScope `json:"scope,omitempty"`
	// EnforceAllowlist keeps "not in any allowlist" a denial under
	// PostureHost, instead of demoting it.
	//
	// The allowlist reaches the ladder as a synthesised task, not as
	// CommandGate.GlobalAllowedCommands. That field looks like the right one
	// and is not: the ladder consults it only *after* the `task == nil` rung
	// has already denied, so with no task a global allowlist can never match.
	// That is not an oversight to route around — the parity fixture pins
	// `ALLOW_NOTASK npm install deny` against DevCouncil's own engine with
	// `npm install` as the global allowlist, so the incumbent behaves the same
	// way and manvi is faithful to it. What a host declares here is a scope,
	// which is what a task *is*, so it is passed as one.
	//
	// It defaults to false, and that default is a deliberate statement about
	// what this gate is for in a host. A host that runs shell commands at all
	// already has some model of what it will run; dropping manvi's allowlist
	// on top of it would refuse commands the host's own UI offers, which reads
	// as a broken feature rather than as a safety decision. What the host gains
	// with this off is the *hard* command rules — force push, protected-branch
	// reset, --no-gpg-sign — which nothing in a typical host checks and which
	// destroy the evidence other gates reason about.
	//
	// A host that wants the full ladder sets this true and supplies a real
	// allowlist. That is a tightening, so it is opt-in rather than default.
	EnforceAllowlist bool `json:"enforce_allowlist,omitempty"`
	// SecretGate carries an optional secret-scan outcome reported by a host
	// enforcement gate (such as Waylode's PATH git shim running dc-redact).
	// When present and not "clean", checkCommand returns a Hard denial under
	// policy.RuleSecretPath so desktop and harness policy reporting stay unified.
	SecretGate *SecretGateReport `json:"secret_gate,omitempty"`
	// UserInitiated marks a command triggered directly by a human in the
	// host's UI (e.g. clicking Push in Waylode) rather than an autonomous
	// agent shell. It clears soft command.remote_push denials while keeping
	// command.force_push and all other hard rules enforced.
	UserInitiated bool `json:"user_initiated,omitempty"`
}

// SecretGateReport describes a secret-scan verdict produced by an external
// enforcement gate (such as Waylode's PATH git shim or ODB landing gate) for
// a command evaluated through policy.check.command.
type SecretGateReport struct {
	// Status is "blocked", "error", or "clean". Any value other than "clean"
	// fails closed as a Hard denial.
	Status string `json:"status"`
	// Gate names the guarded write operation ("commit", "push", or "land").
	Gate string `json:"gate,omitempty"`
	// Engine names the scanner that produced the verdict (e.g. "dc-redact").
	Engine string `json:"engine,omitempty"`
	// Reason is a redacted human-readable summary of findings or scan failure.
	Reason string `json:"reason,omitempty"`
	// HitsTotal is the number of redacted credential findings.
	HitsTotal int `json:"hits_total,omitempty"`
	// SkippedTotal is the number of inputs the scanner could not read.
	SkippedTotal int `json:"skipped_total,omitempty"`
}

// errCommandRootMissing is what the redirect rung's write evaluator reports
// when the command redirects and the host named no root. It travels as an error
// rather than as a denial because it is a defect in the request, not a decision
// about the command: a host that gets a deny would reasonably tell its user the
// command is unsafe, when what actually happened is that nobody could tell.
var errCommandRootMissing = errors.New(
	"policy.check.command requires a root when the command redirects to a file; " +
		"without one the outside-root rung cannot run and `> /etc/sudoers` would read as an ordinary write")

// checkFile evaluates one write.
func (s *Server) checkFile(raw json.RawMessage) (any, *Error) {
	var p FileCheckParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badRequest("policy.check.file params: %v", err)
	}
	if p.Root == "" {
		return nil, badRequest("policy.check.file requires a root; without one the outside-root rung cannot run")
	}
	if p.Path == "" {
		return nil, badRequest("policy.check.file requires a path")
	}

	op, err := parseOperation(p.Op)
	if err != nil {
		return nil, badRequest("%v", err)
	}

	return s.evaluateHostWrite(p.Root, p.Path, op, p.Internal, p.Scope), nil
}

// evaluateHostWrite judges one path for a host with no task model.
//
// One function rather than one per call site: policy.check.file and a
// redirection target reached through policy.check.command are the same write,
// and a host that was told a path is refused must not be told the command that
// writes it is fine.
//
// Its gates leave Matcher nil, so fnmatch decides every pattern question:
// the one production matcher (DevCouncil's docs/gusset-candidates.md).
func (s *Server) evaluateHostWrite(
	root, path string,
	op dc.Operation,
	internal bool,
	scope *HostScope,
) policy.Decision {
	effectiveScope := s.mergeActiveBundleForFile(root, scope)
	task := effectiveScope.task(op)
	fileGate := policy.FileGate{
		Root:           root,
		Subsystems:     s.subsystemsFor(root),
		AllowNeighbors: s.allowNeighbors,
		// Mirrors policy.scope.allow_same_dir, exactly as the harness's own
		// gate resolves it. Deriving it from whether a scope was declared
		// would have hardcoded the rung ON for every host that sends one —
		// widening what a task authorises, on a plane whose whole purpose is
		// to report scope faithfully, without any operator asking for it.
		AllowSameDir: s.allowSameDir,
		HardRules:    s.hardRules,
	}
	d := fileGate.EvaluateFileChange(path, task, op, internal)
	s.recordDegraded(d.Degraded)
	if task != nil {
		// The host declared a task model (or an active org policy bundle
		// imposed forbidden_changes), so the demotion's own justification —
		// "no task model in the embedding host" — is no longer true, and
		// applying it anyway is the failure this guard exists to prevent.
		//
		// Before this, a GitPulse write outside planned_files came back
		// action=allow carrying rule=scope.unplanned and that false reason. The
		// rung had run, had refused, and the answer said yes. That is the
		// honesty invariant inverted: not a check that could not run looking
		// like one that passed, but a check that ran and *failed* looking like
		// one that passed.
		//
		// demote() deliberately preserves Rule and Severity so that "a host
		// that later grows a task model can find every place this posture was
		// carrying it". This is that host, and this is that place.
		return d
	}
	return s.posture.demote(d, "serve.posture=host: no task model in the embedding host")
}

// subsystemsFor resolves the subsystem map for root, returning an untyped nil
// when no valid code_graph.json artifact is available so policy.FileGate
// degrades honestly instead of boxing a typed-nil pointer.
func (s *Server) subsystemsFor(root string) policy.SubsystemMap {
	if s.subsystems != nil {
		sub := s.subsystems(root)
		if !nilInterface(sub) {
			return sub
		}
		return nil
	}
	return s.graphCache.load(root)
}

type cachedSubsystemEntry struct {
	path    string
	size    int64
	modTime time.Time
	graph   *repomap.Map
}

// subsystemCache caches loaded *repomap.Map artifacts per repository root keyed
// by file path, size and mtime so policy.check.file evaluates neighbor scope
// without re-parsing code_graph.json on every write check.
type subsystemCache struct {
	mu      sync.Mutex
	entries map[string]cachedSubsystemEntry
}

func (c *subsystemCache) load(root string) policy.SubsystemMap {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	canon := root
	if resolved, err := filepath.EvalSymlinks(root); err == nil && resolved != "" {
		canon = resolved
	}
	graphPath, info := findCodeGraphArtifact(canon)
	if graphPath == "" || info == nil {
		c.mu.Lock()
		delete(c.entries, canon)
		c.mu.Unlock()
		return nil
	}
	c.mu.Lock()
	if prev, ok := c.entries[canon]; ok && prev.path == graphPath && prev.size == info.Size() && prev.modTime.Equal(info.ModTime()) {
		g := prev.graph
		c.mu.Unlock()
		if g == nil {
			return nil
		}
		return g
	}
	c.mu.Unlock()

	m, err := repomap.LoadIfPresent(graphPath)
	if err != nil || m == nil {
		return nil
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]cachedSubsystemEntry)
	}
	// Keep the cache bounded for long-lived multi-repo sidecars.
	if len(c.entries) >= maxWarmDevmapPoolEntries {
		clear(c.entries)
	}
	c.entries[canon] = cachedSubsystemEntry{
		path:    graphPath,
		size:    info.Size(),
		modTime: info.ModTime(),
		graph:   m,
	}
	c.mu.Unlock()
	return m
}

// findCodeGraphArtifact locates a repository's code_graph.json, preferring
// DevMap's canonical .devcouncil/graph/code_graph.json before legacy and
// .devmap/ layouts.
func findCodeGraphArtifact(root string) (string, os.FileInfo) {
	for _, rel := range []string{
		filepath.Join(".devcouncil", "graph", "code_graph.json"),
		filepath.Join(".devcouncil", "code_graph.json"),
		filepath.Join(".devmap", "graph", "code_graph.json"),
		filepath.Join(".devmap", "code_graph.json"),
	} {
		candidate := filepath.Join(root, rel)
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			return candidate, info
		}
	}
	return "", nil
}

// checkCommand evaluates one command.
func (s *Server) checkCommand(raw json.RawMessage) (any, *Error) {
	var p CommandCheckParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badRequest("policy.check.command params: %v", err)
	}

	// Root is optional on the wire; empty keeps the fail-closed behaviour in
	// which no absolute path is treated as this tree's own dev CLI.
	cmdGate := policy.CommandGate{HardRules: s.hardRules, Root: p.Root}

	// Under PostureDevCouncil a missing scope means no task lease, so pass nil
	// to EvaluateCommand and let the ladder deny non-bootstrap commands with
	// RuleCommandNoLease — matching policy.check.file's RuleNoTask behavior.
	// Under PostureHost, carry the host's declared scope as a synthesised task
	// so hosts without a DevCouncil task model can still supply allowlists or
	// opt into enforce_allowlist without hitting RuleCommandNoLease.
	var scope *dc.Task
	var id string
	if p.Scope != nil {
		allowed := append(append([]string(nil), p.AllowedCommands...), p.Scope.AllowedCommands...)
		id = p.Scope.TaskID
		if id == "" {
			id = hostScopeID
		}
		scope = &dc.Task{
			ID:              id,
			Title:           "embedding host scope",
			AllowedCommands: allowed,
		}
	} else if s.posture != PostureDevCouncil {
		id = hostScopeID
		scope = &dc.Task{
			ID:              id,
			Title:           "embedding host scope",
			AllowedCommands: p.AllowedCommands,
		}
	}
	if p.SecretGate != nil {
		if refusal, blocked := secretGateRefusal(p.Command, id, p.SecretGate); blocked {
			return refusal, nil
		}
	}
	d := cmdGate.EvaluateCommand(p.Command, scope)
	s.recordDegraded(d.Degraded)

	// The files this command line redirects into are judged before the
	// demotion below, for the same reason the harness gate judges them before
	// its own: a refusal that is about to be relaxed must not carry an
	// unexamined write through with it. Under PostureHost every Soft denial is
	// demoted, so without this a host asking about `nope > .env` would be told
	// "allowed" — the allowlist refusal demoted, the write to .env never
	// looked at.
	// Explicit human-initiated UI actions (e.g. clicking Push in the desktop
	// client) may clear soft command.remote_push denials, while force pushes
	// and all other hard rules remain strictly enforced.
	if p.UserInitiated && d.Action == policy.Deny && d.Rule == policy.RuleCommandRemotePush && d.Severity == policy.Soft {
		d.Action = policy.Allow
		d.Demoted = "serve.user_initiated: human UI push"
	}
	// An empty command has nothing to run and nothing to grant; it is Hard, so
	// it never reaches this demotion. Stated here because it is the one command
	// outcome a host might expect to be demoted and must not be.
	// command.remote_push is a git-safety soft rule (not an allowlist miss), so
	// enforce_allowlist=false under PostureHost must never demote it.
	if !p.EnforceAllowlist && d.Rule != policy.RuleCommandRemotePush {
		d = s.posture.demote(d, "serve.posture=host: allowlist not enforced (enforce_allowlist=false)")
	}
	// If an active org policy bundle declares allowed_commands, enforce it
	// without relaxing hard rules or widening any stricter caller allowlist.
	if active := s.bundleState.activeSnapshot(); active != nil && len(active.Bundle.AllowedCommands) > 0 && !d.Blocked() {
		orgScope := &dc.Task{
			ID:              "org-bundle:" + strings.TrimSpace(active.Bundle.ID),
			Title:           "org policy bundle",
			AllowedCommands: active.Bundle.AllowedCommands,
		}
		orgDecision := cmdGate.EvaluateCommand(p.Command, orgScope)
		if orgDecision.Blocked() {
			d = orgDecision
		}
	}
	// A hard refusal for an unreadable construct — `cd`, a heredoc, a
	// substitution — says the gate could not read the line, not that it forbids
	// what the line does, and a host may treat it more gently. So, as in
	// gate.Gate, it goes on to the redirect rung and carries
	// policy.unreadable_only only if its redirections pass. Returning here for it
	// left the marker unreachable on this plane, and GitPulse, which softens on
	// that marker alone, refused every `cd` line outright.
	unreadable := d.Blocked() && d.Severity == policy.Hard && policy.IsUnreadableRule(d.Rule)
	if d.Blocked() && !unreadable {
		return d, nil
	}

	// The redirect rung, and specifically the harness's own one rather than a
	// copy of it. This plane built policy.CommandGate directly and therefore
	// never ran the rung at all: `git diff > ~/.ssh/authorized_keys` came back
	// action=allow with an empty rule and an empty Demoted, which is a clean
	// allow — indistinguishable, to an audit, from a command the rules actually
	// passed. It runs after the demotion above for the same reason gate.Gate
	// runs it after settle: the demotion is one of the ways a command that the
	// ladder refused ends up permitted, and a rung placed before it never sees
	// those.
	refusal, err := gate.EvaluateRedirects(p.Command, id, p.Scope != nil, func(target string) (policy.Decision, error) {
		if p.Root == "" {
			return policy.Decision{}, errCommandRootMissing
		}
		return s.evaluateHostWrite(p.Root, target, dc.OpWrite, false, p.Scope), nil
	})
	if err != nil {
		if unreadable {
			// The line was already refused; a redirect that could not be judged
			// (no root) leaves it refused as before, without the marker that
			// would vouch for redirects nobody looked at.
			return d, nil
		}
		return nil, badRequest("%v", err)
	}
	if refusal.Refused {
		return refusal.Decision, nil
	}
	if unreadable {
		d = policy.WithUnreadableOnly(d)
	}
	return d, nil
}

// secretGateRefusal converts a non-clean SecretGateReport into a Hard denial
// under policy.RuleSecretPath. Failing closed on any status other than "clean"
// ensures an unrecognized or error status from a host shim is never reported
// as an allow.
func secretGateRefusal(command, taskID string, report *SecretGateReport) (policy.Decision, bool) {
	status := strings.ToLower(strings.TrimSpace(report.Status))
	if status == "clean" {
		return policy.Decision{}, false
	}
	reason := strings.TrimSpace(report.Reason)
	if reason == "" {
		gateName := strings.TrimSpace(report.Gate)
		if gateName == "" {
			gateName = "git"
		}
		engine := strings.TrimSpace(report.Engine)
		if engine == "" {
			engine = "secret-gate"
		}
		switch status {
		case "blocked":
			reason = fmt.Sprintf(
				"secret gate (%s/%s) blocked %s: %d finding(s), %d skipped",
				engine, gateName, gateName, report.HitsTotal, report.SkippedTotal,
			)
		case "error":
			reason = fmt.Sprintf(
				"secret gate (%s/%s) failed closed: scan did not complete",
				engine, gateName,
			)
		default:
			reason = fmt.Sprintf(
				"secret gate (%s/%s) returned unrecognized status %q; failing closed",
				engine, gateName, report.Status,
			)
		}
	}
	return policy.Decision{
		Action:   policy.Deny,
		Rule:     policy.RuleSecretPath,
		Severity: policy.Hard,
		Reason:   reason,
		Target:   command,
		TaskID:   taskID,
	}, true
}

// parseOperation maps the wire spelling to dc.Operation, refusing anything
// else rather than defaulting.
//
// A silently-defaulted operation is the failure this prevents: "delete"
// misread as "write" evaluates a delete against the create/modify rung and can
// allow it.
func parseOperation(raw string) (dc.Operation, error) {
	switch raw {
	case "", string(dc.OpWrite):
		return dc.OpWrite, nil
	case string(dc.OpCreate):
		return dc.OpCreate, nil
	case string(dc.OpModify):
		return dc.OpModify, nil
	case string(dc.OpDelete):
		return dc.OpDelete, nil
	default:
		return "", fmt.Errorf("unknown file operation %q (want create, modify, delete, or write)", raw)
	}
}

const (
	policyBundleDomainPrefix = "gitpulse-policy-bundle/v1\x00"
	maxPolicyBundleBytes     = 128 * 1024
	maxPolicyBundleListItems = 128
)

// PolicyBundleRemoteControls mirrors the unified v2 PolicyBundleSpec
// remote_controls section shared across Waylode Labs and Waylode Primary.
type PolicyBundleRemoteControls struct {
	RelayURL       string `json:"relay_url,omitempty"`
	RemoteApproval string `json:"remote_approval,omitempty"`
	AllowPTYInput  bool   `json:"allow_pty_input,omitempty"`
}

// PolicyBundleSpec is the unified v2 policy bundle schema enforced by Manvi.
type PolicyBundleSpec struct {
	ID               string                      `json:"id"`
	Name             string                      `json:"name"`
	Version          string                      `json:"version"`
	AllowedCommands  []string                    `json:"allowed_commands,omitempty"`
	ForbiddenChanges []string                    `json:"forbidden_changes,omitempty"`
	SampleCommands   []string                    `json:"sample_commands,omitempty"`
	SamplePaths      []string                    `json:"sample_paths,omitempty"`
	RemoteControls   *PolicyBundleRemoteControls `json:"remote_controls,omitempty"`
}

// PolicyBundleLoadParams is the request payload for policy.bundle.load.
type PolicyBundleLoadParams struct {
	SpaceID            string `json:"space_id"`
	Version            int64  `json:"version"`
	BundleJSON         string `json:"bundle_json"`
	SignatureB64       string `json:"signature_b64"`
	SignerDeviceID     string `json:"signer_device_id"`
	PinnedPublicKeyB64 string `json:"pinned_public_key_b64,omitempty"`
	SHA256             string `json:"sha256,omitempty"`
}

// PolicyBundleStatusResult is returned by policy.bundle.load and
// policy.bundle.status.
type PolicyBundleStatusResult struct {
	Active                bool   `json:"active"`
	SpaceID               string `json:"space_id,omitempty"`
	Version               int64  `json:"version,omitempty"`
	BundleID              string `json:"bundle_id,omitempty"`
	BundleName            string `json:"bundle_name,omitempty"`
	BundleVersion         string `json:"bundle_version,omitempty"`
	SignerDeviceID        string `json:"signer_device_id,omitempty"`
	SignerFingerprint     string `json:"signer_fingerprint_sha256,omitempty"`
	SHA256                string `json:"sha256,omitempty"`
	AllowedCommandsCount  int    `json:"allowed_commands_count"`
	ForbiddenChangesCount int    `json:"forbidden_changes_count"`
	LoadedAt              string `json:"loaded_at,omitempty"`
}

type verifiedBundleRecord struct {
	SpaceID           string
	Version           int64
	SignerDeviceID    string
	SignerFingerprint string
	SHA256            string
	LoadedAt          string
	Bundle            PolicyBundleSpec
}

type bundleVersionWatermark struct {
	version int64
	sha256  string
}

type policyBundleState struct {
	mu         sync.RWMutex
	pinnedKeys map[string]ed25519.PublicKey
	watermarks map[string]bundleVersionWatermark
	active     *verifiedBundleRecord
}

// init fills the bundle state in place. policyBundleState holds a
// sync.RWMutex, so it lives by value inside Server and is never returned or
// copied; a zero Server (as tests build) keeps a usable zero state.
func (b *policyBundleState) init(pinned map[string][]byte) {
	b.pinnedKeys = make(map[string]ed25519.PublicKey, len(pinned))
	b.watermarks = make(map[string]bundleVersionWatermark)
	for spaceID, raw := range pinned {
		if len(raw) == ed25519.PublicKeySize {
			cp := make(ed25519.PublicKey, ed25519.PublicKeySize)
			copy(cp, raw)
			b.pinnedKeys[spaceID] = cp
		}
	}
}

func (b *policyBundleState) activeSnapshot() *verifiedBundleRecord {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.active == nil {
		return nil
	}
	cp := *b.active
	cp.Bundle.AllowedCommands = append([]string(nil), b.active.Bundle.AllowedCommands...)
	cp.Bundle.ForbiddenChanges = append([]string(nil), b.active.Bundle.ForbiddenChanges...)
	return &cp
}

func (s *Server) mergeActiveBundleForFile(root string, scope *HostScope) *HostScope {
	active := s.bundleState.activeSnapshot()
	if active == nil || len(active.Bundle.ForbiddenChanges) == 0 {
		return scope
	}
	if scope == nil {
		return &HostScope{
			TaskID:           "org-bundle:" + strings.TrimSpace(active.Bundle.ID),
			PlannedFiles:     []string{"**"},
			ForbiddenChanges: append([]string(nil), active.Bundle.ForbiddenChanges...),
			Worktree:         root,
		}
	}
	merged := *scope
	merged.ForbiddenChanges = append([]string(nil), scope.ForbiddenChanges...)
	for _, pattern := range active.Bundle.ForbiddenChanges {
		exists := false
		for _, cur := range merged.ForbiddenChanges {
			if cur == pattern {
				exists = true
				break
			}
		}
		if !exists {
			merged.ForbiddenChanges = append(merged.ForbiddenChanges, pattern)
		}
	}
	return &merged
}

func policyBundleSigningMessage(spaceID string, version int64, sha256Hex string) []byte {
	return []byte(fmt.Sprintf("%s%s\x00%d\x00%s", policyBundleDomainPrefix, spaceID, version, sha256Hex))
}

func hasControlRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func validatePolicyBundleSpec(spec *PolicyBundleSpec) error {
	for _, check := range []struct {
		name   string
		val    string
		maxLen int
	}{
		{"id", spec.ID, 80},
		{"name", spec.Name, 120},
		{"version", spec.Version, 40},
	} {
		trimmed := strings.TrimSpace(check.val)
		if trimmed == "" || len(trimmed) > check.maxLen || hasControlRune(trimmed) {
			return fmt.Errorf("policy bundle %s is invalid", check.name)
		}
	}
	for _, list := range []struct {
		name  string
		items []string
	}{
		{"allowed_commands", spec.AllowedCommands},
		{"forbidden_changes", spec.ForbiddenChanges},
		{"sample_commands", spec.SampleCommands},
		{"sample_paths", spec.SamplePaths},
	} {
		if len(list.items) > maxPolicyBundleListItems {
			return fmt.Errorf("policy bundle %s exceeds maximum length", list.name)
		}
		for _, item := range list.items {
			if len(item) > 512 || hasControlRune(item) {
				return fmt.Errorf("policy bundle %s contains an invalid entry", list.name)
			}
		}
	}
	return nil
}

func (s *Server) loadPolicyBundle(raw json.RawMessage) (any, *Error) {
	var p PolicyBundleLoadParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badRequest("policy.bundle.load params: %v", err)
	}
	spaceID := strings.TrimSpace(p.SpaceID)
	if spaceID == "" || len(spaceID) > 128 || hasControlRune(spaceID) {
		return nil, badRequest("policy.bundle.load requires a valid space_id")
	}
	signerDeviceID := strings.TrimSpace(p.SignerDeviceID)
	if signerDeviceID == "" || len(signerDeviceID) > 128 || hasControlRune(signerDeviceID) {
		return nil, badRequest("policy.bundle.load requires a valid signer_device_id")
	}
	if p.Version <= 0 {
		return nil, badRequest("policy.bundle.load requires a positive version")
	}
	if len(p.BundleJSON) == 0 || len(p.BundleJSON) > maxPolicyBundleBytes {
		return nil, badRequest("policy.bundle.load bundle_json is empty or exceeds size limit")
	}

	var suppliedKey ed25519.PublicKey
	if trimmedKey := strings.TrimSpace(p.PinnedPublicKeyB64); trimmedKey != "" {
		decoded, err := base64.StdEncoding.DecodeString(trimmedKey)
		if err != nil || len(decoded) != ed25519.PublicKeySize {
			return nil, badRequest("policy.bundle.load pinned_public_key_b64 must be a base64-encoded 32-byte Ed25519 public key")
		}
		suppliedKey = ed25519.PublicKey(decoded)
	}

	s.bundleState.mu.Lock()
	defer s.bundleState.mu.Unlock()

	var verifyKey ed25519.PublicKey
	if serverPinned, ok := s.bundleState.pinnedKeys[spaceID]; ok {
		if len(suppliedKey) > 0 && !bytes.Equal(serverPinned, suppliedKey) {
			return nil, badRequest("policy.bundle.load pinned_public_key_b64 does not match server-pinned org verifying key")
		}
		verifyKey = serverPinned
	} else {
		if len(suppliedKey) == 0 {
			return nil, badRequest("policy.bundle.load requires a host-pinned Ed25519 verifying key")
		}
		verifyKey = suppliedKey
	}

	digest := sha256.Sum256([]byte(p.BundleJSON))
	computedSHA := hex.EncodeToString(digest[:])
	if wantSHA := strings.TrimSpace(p.SHA256); wantSHA != "" && !strings.EqualFold(wantSHA, computedSHA) {
		return nil, badRequest("policy.bundle.load sha256 digest does not match bundle_json")
	}

	sigRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(p.SignatureB64))
	if err != nil || len(sigRaw) != ed25519.SignatureSize {
		return nil, badRequest("policy.bundle.load signature_b64 must be a base64-encoded 64-byte Ed25519 signature")
	}
	msg := policyBundleSigningMessage(spaceID, p.Version, computedSHA)
	if !ed25519.Verify(verifyKey, msg, sigRaw) {
		return nil, badRequest("policy.bundle.load Ed25519 signature verification failed")
	}

	var spec PolicyBundleSpec
	if err := json.Unmarshal([]byte(p.BundleJSON), &spec); err != nil {
		return nil, badRequest("policy.bundle.load bundle_json is malformed: %v", err)
	}
	if err := validatePolicyBundleSpec(&spec); err != nil {
		return nil, badRequest("policy.bundle.load: %v", err)
	}

	if prev, ok := s.bundleState.watermarks[spaceID]; ok {
		if p.Version < prev.version {
			return nil, badRequest("policy.bundle.load version rollback refused: received v%d < last verified v%d", p.Version, prev.version)
		}
		if p.Version == prev.version && computedSHA != prev.sha256 {
			return nil, badRequest("policy.bundle.load equivocation refused: v%d digest does not match previously verified bundle", p.Version)
		}
	}

	keyFP := sha256.Sum256(verifyKey)
	rec := &verifiedBundleRecord{
		SpaceID:           spaceID,
		Version:           p.Version,
		SignerDeviceID:    signerDeviceID,
		SignerFingerprint: hex.EncodeToString(keyFP[:]),
		SHA256:            computedSHA,
		LoadedAt:          time.Now().UTC().Format(time.RFC3339),
		Bundle:            spec,
	}
	s.bundleState.watermarks[spaceID] = bundleVersionWatermark{
		version: p.Version,
		sha256:  computedSHA,
	}
	s.bundleState.active = rec

	return rec.statusResult(), nil
}

func (s *Server) policyBundleStatus(_ json.RawMessage) (any, *Error) {
	active := s.bundleState.activeSnapshot()
	if active == nil {
		return PolicyBundleStatusResult{Active: false}, nil
	}
	return active.statusResult(), nil
}

func (r *verifiedBundleRecord) statusResult() PolicyBundleStatusResult {
	return PolicyBundleStatusResult{
		Active:                true,
		SpaceID:               r.SpaceID,
		Version:               r.Version,
		BundleID:              r.Bundle.ID,
		BundleName:            r.Bundle.Name,
		BundleVersion:         r.Bundle.Version,
		SignerDeviceID:        r.SignerDeviceID,
		SignerFingerprint:     r.SignerFingerprint,
		SHA256:                r.SHA256,
		AllowedCommandsCount:  len(r.Bundle.AllowedCommands),
		ForbiddenChangesCount: len(r.Bundle.ForbiddenChanges),
		LoadedAt:              r.LoadedAt,
	}
}
