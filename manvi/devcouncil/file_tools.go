package devcouncil

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/fnmatch"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/safefile"
	"github.com/bharathvbcr/Manvi/manvi/internal/rootedpath"
	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// resolvePath turns a tool argument into a filesystem path, and decides whether
// an escaping one may be used.
//
// It owns that decision rather than reading the gate's verdict: a tool that
// touches the filesystem must not depend on another component having run. What
// it does share with the gate is the setting, so an operator has one switch to
// reason about instead of two that can disagree — and the containment it used
// to enforce unconditionally is now exactly as strong as the hard rules are.
//
// With the hard rules on, which is every posture but yolo, nothing resolves
// outside the repository root. With them off, an escaping path resolves to what
// it names and the write lands there. That is a deliberate retirement of an
// invariant, requested explicitly: yolo means the harness is not containing the
// agent, and a containment that survived it would have made the posture a
// half-truth. Two refusals survive regardless, because neither is containment:
// a path whose text and whose meaning to the kernel differ (NUL, control
// characters) and the repository root itself, both of which normalize to no
// usable target at all.
func (r *Registry) resolvePath(path string) (string, error) {
	if rel, ok := r.containedRel(path); ok {
		return filepath.Join(r.deps.Root, filepath.FromSlash(rel)), nil
	}

	normalized, _, safe := normalizeRepoPathGuarded(r.deps.Root, path)
	hardRules, _, err := flags.EffectiveHardRules(r.deps.Gate.Flags)
	if err != nil {
		// An unreadable setting is not permission. The containment stands.
		return "", fmt.Errorf("path %q is outside the repository, and the hard-rules setting could not be read: %w", path, err)
	}
	if hardRules {
		return "", fmt.Errorf("path %q is outside the repository", path)
	}
	if !safe {
		return "", fmt.Errorf("path %q does not name a usable location", path)
	}
	// NormalizeRepoPath reports an escaping path as its resolved absolute form.
	// Anything else it calls uncontained — a malformed path, or the root itself
	// — carries no target to write to, and is refused whatever the setting says.
	target := filepath.FromSlash(normalized)
	if !filepath.IsAbs(target) {
		return "", fmt.Errorf("path %q does not name a usable location", path)
	}
	return target, nil
}

// normalizeRepoPathGuarded is the sole DevCouncil wrapper around
// policy.NormalizeRepoPath. It enforces cross-platform Windows path-aliasing
// and malformed-segment checks before any caller can inspect or use the
// normalized result.
func normalizeRepoPathGuarded(root, raw string) (normalized string, contained bool, safe bool) {
	if rootedpath.NotAbsolute(raw) || winpath.HasUnsafePath(raw) {
		return "", false, false
	}
	norm, outside := policy.NormalizeRepoPath(root, raw)
	slash := filepath.ToSlash(norm)
	if hasMalformedPathSegment(raw, slash) {
		return "", false, false
	}
	if outside {
		return slash, false, true
	}
	return slash, true, true
}

// normalizeContainedRepoPath returns the clean, slash-separated
// repository-relative path for raw when raw is safe and contained within root.
func normalizeContainedRepoPath(root, raw string) (string, bool) {
	norm, contained, safe := normalizeRepoPathGuarded(root, raw)
	if !safe || !contained {
		return "", false
	}
	return norm, true
}

// containedRel answers the one question every path-taking tool has to ask
// before it touches the filesystem: which repository-relative path does this
// string name, and does it name one at all?
//
// It is the single owner of that answer. resolvePath is built on it, and so is
// readContained — which is the point: read_file refused a symlink pointing out
// of the repository while grep read the very same link through os.ReadFile and
// reported the contents under the in-repo name, because the two had separate
// opinions about containment and only one of them was enforcing.
//
// NormalizeRepoPath resolves symlinks before judging, so a link whose target
// escapes is reported uncontained here rather than followed later.
func (r *Registry) containedRel(p string) (string, bool) {
	return normalizeContainedRepoPath(r.deps.Root, p)
}

// containedRelOf is containedRel's form for a path the tool already holds as an
// absolute location — a walk hit, say — where no normalization is wanted, only
// the containment verdict and the relative name.
func containedRelOf(root, abs string) (string, bool) {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return "", false
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	// "." is the root itself: a legitimate search root, and never a file the
	// walk can hand to the reader — pinWriteTarget refuses it, so the read side
	// fails closed even if one ever arrived.
	return rel, true
}

// maxToolReadBytes bounds every file the ungated read tools will pull into
// memory. One number, because read_file and grep face the same repository and
// two different ceilings would only mean one of them was wrong.
const maxToolReadBytes = 2 * 1024 * 1024

// readContained is the canonical reader for the ungated read tools.
//
// It delegates to the pinned reader in safefs.go, which is the only code here
// that gets containment right: it opens with O_NOFOLLOW so a symlink cannot
// redirect the read, checks the opened descriptor is a regular file so a FIFO
// or a device node cannot block forever or stream without end, re-verifies
// every directory identity captured at pin time, and measures the size with
// fstat on the descriptor rather than an lstat on the name — an lstat measures
// the link, so a 182-byte symlink to a 5 MiB file passed a 2 MiB guard.
//
// The read runs on its own goroutine so ctx actually bounds it. It used to be
// accepted and ignored; a FIFO planted in the repository then held the tool
// open seconds past its own deadline, wedging the turn. The channel is
// buffered, so the goroutine finishes and exits even when nobody is left to
// receive.
func readContained(ctx context.Context, root, rel string, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("reading %s: %w", rel, err)
	}
	type outcome struct {
		data []byte
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		data, err := ReadPinned(root, rel, limit)
		done <- outcome{data: data, err: err}
	}()
	select {
	case res := <-done:
		return res.data, res.err
	case <-ctx.Done():
		return nil, fmt.Errorf("reading %s: %w", rel, ctx.Err())
	}
}

func (r *Registry) resolveDirPath(path string) (string, error) {
	if path == "" || path == "." || path == "./" {
		return r.deps.Root, nil
	}
	return r.resolvePath(path)
}

// ungatedReadTools are the tools that reach the repository without consulting
// task scope at all. They are listed on a command refusal because a blocked
// command is usually an attempt to look at something, and looking has never
// needed permission here — only writing and executing do.
var ungatedReadTools = []string{
	"devcouncil_read_file", "devcouncil_grep",
	"devcouncil_list_dir", "devcouncil_find_files",
}

const ungatedToolSentence = "devcouncil_read_file, devcouncil_grep, " +
	"devcouncil_list_dir and devcouncil_find_files are not gated by task scope."

func (r *Registry) readFile(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Path string `json:"path"`
		// Offset and Limit select a line range: Offset is the 1-based first
		// line, Limit the number of lines. Both zero is the whole file.
		Offset int `json:"offset"`
		Limit  int `json:"limit"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return tools.Errorf("path is required")
	}
	if args.Offset < 0 || args.Limit < 0 {
		return tools.Errorf("offset and limit must not be negative")
	}
	rel, contained := r.containedRel(args.Path)
	if !contained {
		return tools.Errorf("path %q is outside the repository", args.Path)
	}
	// Reads go through the gate, exactly as writes do. Containment answers
	// "is this file in the repository", which is a different question from
	// "may this agent see it": .env is inside the repository. Without this the
	// write gate refused .env as path.secret while this handler returned its
	// contents, and the credential scrubber downstream only replaces values
	// this process was handed — it has never seen the repository's own.
	// Deliberately not authorisingTask: a read does not require a lease, and
	// the rung does not consult the task for anything but the ID it records.
	// A session holding none still has its reads judged.
	task, _ := r.currentTask(ctx)
	//
	// Judged by rel, the normalized repository-relative path returned by
	// containedRel that the read will actually open, rather than the raw
	// argument string.
	decision, err := r.deps.Gate.EvaluateRead(rel, task)
	if err != nil {
		return unavailable("read policy decision", err)
	}
	if decision.Blocked() {
		return r.refusal(decision)
	}
	if isGitConfigPath(rel) {
		return r.refusal(policy.Decision{
			Action:   policy.Deny,
			Rule:     policy.RuleSecretRead,
			Severity: policy.Hard,
			Reason:   fmt.Sprintf("path %q is a git configuration file that may contain embedded credentials", rel),
			Target:   rel,
		})
	}
	data, err := readContained(ctx, r.deps.Root, rel, maxToolReadBytes)
	if err != nil {
		return tools.Errorf("reading %s: %v", args.Path, err)
	}
	// Recorded only for a whole file the model will actually see: a refused or
	// failed read is not an inspection, and neither is a range or a batch view
	// that cuts the answer — the overwrite guard (inspect.go) reads this, and
	// "read one line of it" is not "read it". What is recorded is the digest of
	// these bytes, so the mark lapses when the file changes.
	//
	// Under a View this handler cannot tell whether its answer will survive the
	// cut (the bytes left in a batch depend on the calls before it), so the
	// mark is returned on the result and the agent loop commits it once it has
	// shown the answer whole. See tools.Result.OnShown.
	if args.Offset == 0 && args.Limit == 0 {
		result := annotate(tools.Result{Text: string(data)}, decision)
		// What the model sees is the scrubbed text (tools.Registry.Run scrubs
		// every result), so a digest of the raw bytes would claim a read of
		// bytes the model never saw: a rewrite from the placeholder text would
		// then replace the credential with the placeholder. A file the
		// scrubber changes is therefore not recorded as read in full; the
		// overwrite guard refuses it and patching is the way to change it.
		if r.shownRedacted(ctx, string(data)) {
			// A mark from an earlier read stays good only while the file does,
			// and the scrubber's watched set grows mid-session: a file read in
			// full before its credential was watched must not keep its mark
			// once the same bytes are shown redacted, or the placeholder
			// written back would match the old digest and replace the credential.
			r.inspected.forget(rel)
			result.Text += "\n\n[This file contained text that was redacted in the view above, so it is not counted as read in full: " +
				"devcouncil_write_file will refuse to overwrite it. Change it with devcouncil_patch_file.]"
			return result
		}
		sum := sha256.Sum256(data)
		if _, inView := tools.ViewFrom(ctx); inView || tools.DeferredShown(ctx) {
			result.OnShown = func() { r.inspected.mark(rel, sum) }
		} else {
			r.inspected.mark(rel, sum)
		}
		return result
	}
	text, err := lineRange(string(data), args.Offset, args.Limit)
	if err != nil {
		return tools.Errorf("reading %s: %v", args.Path, err)
	}
	return annotate(tools.Result{Text: text}, decision)
}

// overwriteRefusal is the audit-first rule for write_file over an existing
// file: the agent must have read it in full, and what it read must still be what
// is on disk, and it must not show redacted to the agent now. nil means the overwrite may go ahead. A file that cannot be read
// back to compare is refused, not waved through: a check that could not run is
// not a check that passed.
func (r *Registry) overwriteRefusal(ctx context.Context, path, normalized string) *tools.Result {
	seen, ok := r.inspected.digest(normalized)
	if !ok {
		res := tools.Errorf("%s exists and has not been read in full in this session, so it was "+
			"not overwritten: write_file replaces every byte. Read the whole file with "+
			"devcouncil_read_file first (no offset or limit), or change part of it with "+
			"devcouncil_patch_file", path)
		return &res
	}
	current, err := readContained(ctx, r.deps.Root, normalized, maxToolReadBytes)
	if err != nil {
		res := tools.Errorf("%s was not overwritten: it could not be read back to check it is unchanged "+
			"since you read it (%v). Read it again with devcouncil_read_file, or change part of it with "+
			"devcouncil_patch_file", path, err)
		return &res
	}
	if sha256.Sum256(current) != seen {
		res := tools.Errorf("%s", changedSinceReadMessage(path))
		return &res
	}
	// Checked at write time, whatever showed the file since: the scrubber's
	// watched set grows mid-session, and a range read, a grep, a batch view or a
	// command can show this file redacted after a read in full. Text written
	// back from that view would replace the credential with the placeholder.
	if r.shownRedacted(ctx, string(current)) {
		res := tools.Errorf("%s shows redacted to you (a credential in it is scrubbed from what you see), so "+
			"it was not overwritten: write_file would replace the credential with the placeholder. "+
			"Change it with devcouncil_patch_file", path)
		return &res
	}
	return nil
}

// lineRange returns lines [offset, offset+limit) of text, 1-based, under a
// header that says which lines they are and how many the file has. A range
// that starts past the end is an error rather than an empty answer: an empty
// slice reads as an empty file.
func lineRange(text string, offset, limit int) (string, error) {
	lines := strings.SplitAfter(text, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	total := len(lines)
	if offset == 0 {
		offset = 1
	}
	if offset > total {
		return "", fmt.Errorf("offset %d is past the end: the file has %d lines", offset, total)
	}
	end := total
	if limit > 0 && offset-1+limit < total {
		end = offset - 1 + limit
	}
	return fmt.Sprintf("[lines %d-%d of %d]\n", offset, end, total) +
		strings.Join(lines[offset-1:end], ""), nil
}

// afterCreatedCheck runs between the existence question writeFile asks for the
// reuse note and the pin that decides what the write really replaces: the window
// a file can appear in. A test creates the file here instead of racing a sleep.
var afterCreatedCheck = func() {}

func (r *Registry) writeFile(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return tools.Errorf("path is required")
	}
	if args.Content == nil {
		return tools.Errorf("content is required")
	}
	content := *args.Content

	// The lease is checked against the store on every write, not once at
	// checkout. A lease can expire mid-turn, and a write authorised by a lease
	// that has since lapsed is a write two agents could both believe they own.
	task, refusal := r.authorisingTask(ctx, "writing")
	if refusal != nil {
		return *refusal
	}
	// Asked before the write, because afterwards every path exists. See
	// reuse.go: this is what turns "extend existing seams rather than
	// duplicating" from a line in the system prompt into something that
	// actually looks.
	reusePath, creating := r.createdPath(args.Path)
	afterCreatedCheck()
	// The target is pinned BEFORE the ladder runs and before any approval
	// prompt: the identity snapshot has to predate human-scale delays, or a
	// concurrent actor could swap a directory for a symlink while the prompt
	// sat open and the kernel would follow it at open time. See safefs.go.
	normalized, inside, safe := normalizeRepoPathGuarded(r.deps.Root, args.Path)
	if !safe {
		return tools.Errorf("path %q is outside the repository", args.Path)
	}
	var pinned *pinnedTarget
	if inside {
		var err error
		pinned, err = pinWriteTarget(r.deps.Root, normalized)
		if err != nil {
			return tools.Errorf("%v", err)
		}
		// What the write replaces is what the pin saw, and the pin fails closed
		// on a stat error. The earlier createdPath answer folds an unreadable
		// path into "new", so it cannot decide the guard below.
		creating = !pinned.targetExisted
	}
	decision, err := r.deps.Gate.EvaluateWrite(args.Path, task, dc.OpWrite)
	if err != nil {
		return unavailable("policy decision", err)
	}
	if decision.Blocked() {
		var preview string
		if r.deps.Approver != nil && decision.Overridable() {
			preview = writeDiffPreview(decision.Target, pinned, creating, content)
		}
		escalated, ok := r.escalate(ctx, decision, decision.Target, preview)
		if !ok {
			return r.refusal(decision)
		}
		decision = escalated
	}
	// The guard runs for every in-root target the pin found: creating is now the
	// pin's answer, not the earlier existence check's.
	// Audit before overwrite, asked after the gate so a write the policy
	// refuses is reported as the policy's refusal — the evidence trail records
	// what the gate decided, and this rule must not hide it. A plain error and
	// no Rule, because the gate did not make this decision. Only inside the
	// repository: an outside path is reachable only with the hard rules off,
	// and devcouncil_read_file cannot read one, so the rule could never be
	// satisfied there. See inspect.go.
	if inside && !creating {
		if refusal := r.overwriteRefusal(ctx, args.Path, normalized); refusal != nil {
			return *refusal
		}
		// The check above and the replace below are two steps; the replace
		// repeats the comparison against these bytes just before it renames.
		if seen, ok := r.inspected.digest(normalized); ok && pinned != nil {
			pinned.requireContent(seen, args.Path)
		}
	}

	full, err := r.resolvePath(args.Path)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	if pinned != nil {
		if err := pinned.Write([]byte(content), 0o644); err != nil {
			return writeFailure(decision.Target, "writing "+args.Path, err)
		}
	} else {
		// Outside-root targets are reachable only with hard rules off — an
		// explicit operator decision. They are replaced the same way, so a
		// failure part-way keeps the original there too.
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return tools.Errorf("creating directory for %s: %v", args.Path, err)
		}
		if err := writeUnpinned(full, []byte(content)); err != nil {
			return writeFailure(decision.Target, "writing "+args.Path, err)
		}
	}

	// The path is claimed only here, after the bytes have landed. A refusal, a
	// failed open or a pin that could not be taken all return above without it,
	// because none of them changed a file and a checker handed a path that was
	// never written would report on the wrong thing — or, worse, report a pass
	// for a write the gate refused.
	r.inspected.mark(normalized, sha256.Sum256([]byte(content)))
	result := annotate(
		tools.Result{
			Text:  fmt.Sprintf("wrote %s (%d bytes)", decision.Target, len(content)),
			Wrote: []string{decision.Target},
		},
		decision)
	if creating {
		result = annotateReuse(result, r.checkReuse(ctx, reusePath))
	}
	return r.noteWriteImpact(ctx, result, decision.Target)
}

// writeFailure is the result of a write that did not complete. When the failure
// came after the target's bytes may have changed, the path is still claimed:
// the checkpoint verifies what the turn touched, and a path withheld because
// the call returned an error would leave the changed file unexamined.
func writeFailure(target, what string, err error) tools.Result {
	result := tools.Errorf("%s: %v", what, err)
	if WriteMayHaveChanged(err) {
		result.Wrote = []string{target}
	}
	return result
}

// writeUnpinned replaces a file the pin does not cover (outside the root, or no
// pin taken) without ever truncating it in place. A symbolic link is followed
// as os.WriteFile did, and the permission bits of an existing file are kept.
func writeUnpinned(full string, data []byte) error {
	mode := fs.FileMode(0o644)
	if resolved, err := filepath.EvalSymlinks(full); err == nil {
		full = resolved
		if info, err := os.Stat(full); err == nil {
			mode = info.Mode().Perm()
		}
	}
	return safefile.WriteAtomic(full, data, mode)
}

func (r *Registry) deleteFile(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Path string `json:"path"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return tools.Errorf("path is required")
	}

	task, refusal := r.authorisingTask(ctx, "deleting")
	if refusal != nil {
		return *refusal
	}
	// Delete is pinned BEFORE policy evaluation and before any approval prompt,
	// matching writeFile and patchFile: a directory or leaf swapped while the
	// prompt sits open must void the removal rather than unlinking whatever the
	// swapped path now resolves to.
	normalizedDelete, inside, safe := normalizeRepoPathGuarded(r.deps.Root, args.Path)
	if !safe {
		return tools.Errorf("path %q is outside the repository", args.Path)
	}
	var pinned *pinnedTarget
	if inside {
		var err error
		pinned, err = pinForOp(r.deps.Root, normalizedDelete, "remove")
		if err != nil {
			return tools.Errorf("%v", err)
		}
	}
	decision, err := r.deps.Gate.EvaluateWrite(args.Path, task, dc.OpDelete)
	if err != nil {
		return unavailable("policy decision", err)
	}
	if decision.Blocked() {
		var preview string
		if r.deps.Approver != nil && decision.Overridable() {
			preview = deleteDiffPreview(decision.Target, pinned)
		}
		escalated, ok := r.escalate(ctx, decision, decision.Target, preview)
		if !ok {
			return r.refusal(decision)
		}
		decision = escalated
	}

	if pinned != nil {
		if err := pinned.Remove(); err != nil {
			return tools.Errorf("%v", err)
		}
		// A path that comes back is a new file the agent has not read, and the
		// index still holds the file that is gone.
		r.inspected.forget(normalizedDelete)
		return r.noteWriteImpact(ctx, annotate(
			tools.Result{
				Text:  fmt.Sprintf("deleted %s", decision.Target),
				Wrote: []string{decision.Target},
			},
			decision), decision.Target)
	}

	full, err := r.resolvePath(args.Path)
	if err != nil {
		return tools.Errorf("%v", err)
	}

	if _, statErr := os.Stat(full); os.IsNotExist(statErr) {
		return tools.Errorf("file %s does not exist", args.Path)
	}

	if err := os.Remove(full); err != nil {
		return tools.Errorf("deleting %s: %v", args.Path, err)
	}

	return annotate(
		tools.Result{
			Text:  fmt.Sprintf("deleted %s", decision.Target),
			Wrote: []string{decision.Target},
		},
		decision)
}

func (r *Registry) listDir(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
		// IncludeIgnored applies to the recursive branch, which enumerates the
		// repository. The flat branch always reports the literal directory.
		IncludeIgnored bool `json:"include_ignored"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	targetPath := args.Path
	if targetPath == "" {
		targetPath = "."
	}
	full, err := r.resolveDirPath(targetPath)
	if err != nil {
		return tools.Errorf("%v", err)
	}

	type entry struct {
		Name  string `json:"name"`
		IsDir bool   `json:"is_dir"`
		Size  int64  `json:"size_bytes,omitempty"`
	}
	var entries []entry

	// One ceiling for both branches. The recursive walk capped at 500 and said
	// so; the flat listing had no cap at all, so a directory with a hundred
	// thousand entries was rendered whole into one tool result.
	const maxEntries = 500

	if !args.Recursive {
		dirEntries, err := os.ReadDir(full)
		if err != nil {
			return tools.Errorf("reading directory %s: %v", targetPath, err)
		}
		truncated := len(dirEntries) > maxEntries
		if truncated {
			dirEntries = dirEntries[:maxEntries]
		}
		for _, de := range dirEntries {
			var size int64
			if info, err := de.Info(); err == nil && !de.IsDir() {
				size = info.Size()
			}
			entries = append(entries, entry{
				Name:  de.Name(),
				IsDir: de.IsDir(),
				Size:  size,
			})
		}
		payload := map[string]any{
			"path":    targetPath,
			"count":   len(entries),
			"entries": entries,
		}
		// A capped sample is never handed back looking like the whole
		// directory: a caller that concluded "the file is not here" from a
		// silently trimmed listing would be concluding it from nothing.
		if truncated {
			payload["truncated"] = true
			payload["limit"] = maxEntries
		}
		return ok(payload)
	}

	// The recursive branch enumerates the repository under a path, which is the
	// same question devcouncil_find_files and devcouncil_grep answer, so it
	// goes through the same walk. It used to be a third filepath.WalkDir with a
	// four-name skip list of its own, and once grep moved onto ripgrep's ignore
	// rules that walk described a different repository than either of them.
	//
	// The flat branch above is deliberately not routed here. "What is literally
	// in this directory" is a different question from "what files does this
	// repository have", and an operator checking whether a build output
	// directory exists is asking the first one.
	if r.deps.Grep == nil {
		return tools.Errorf("no searcher is configured, so no listing ran — this is not an " +
			"empty directory. Build the analysis plane with `cargo build --release " +
			"--manifest-path crates/Cargo.toml`, or set " + dcgrep.BinaryEnv + " to a dcgrep binary")
	}
	rel, contained := containedRelOf(r.deps.Root, full)
	if !contained {
		return tools.Errorf("path %q is outside the repository and this tool reads only inside it — "+
			"this is not an empty result, no listing ran", targetPath)
	}
	listing, listErr := r.deps.Grep.List(ctx, dcgrep.ListRequest{
		Path:           rel,
		MaxResults:     maxEntries,
		IncludeIgnored: args.IncludeIgnored,
	})
	if listErr != nil {
		return tools.Errorf("%v — this is not an empty result, no listing ran", listErr)
	}

	// Directories are reconstructed from the paths rather than reported by the
	// walk. The set that results is every directory holding at least one
	// visible file, which is the set a caller can act on: a directory whose
	// entire contents are excluded is not somewhere a search will look, and
	// listing it as present invites exactly the "but I can see it there"
	// confusion this change exists to remove.
	seenDir := map[string]bool{}
	for _, path := range listing.Paths {
		var size int64
		if info, statErr := os.Lstat(filepath.Join(r.deps.Root, filepath.FromSlash(path))); statErr == nil {
			size = info.Size()
		}
		entries = append(entries, entry{Name: path, IsDir: false, Size: size})
		// Every prefix ending at a separator is an ancestor directory.
		//
		// Written as a forward scan rather than as a loop that advances an
		// index by a search result. The first attempt did the latter — and
		// `strings.Index` returns -1 when there is no further separator, so
		// `idx = -1 + idx + 1` left the index exactly where it was and the loop
		// never terminated. `src/a.go` was enough to hang it. A tool handler is
		// pure computation between the gate and the reply, so nothing in the
		// harness bounds it: the turn simply stops.
		for idx := range len(path) {
			if path[idx] != '/' {
				continue
			}
			parent := path[:idx]
			if parent != "" && !seenDir[parent] {
				seenDir[parent] = true
				entries = append(entries, entry{Name: parent, IsDir: true})
			}
		}
	}
	payload := map[string]any{
		"path":                 targetPath,
		"count":                len(entries),
		"entries":              entries,
		"ignore_rules_applied": listing.IgnoreRulesApplied,
	}
	// A capped sample is never handed back looking like the whole tree: a
	// caller that concluded "the file is not here" from a silently trimmed
	// listing would be concluding it from nothing. The cap is on files, so the
	// reconstructed directories can push the entry count past it — the limit
	// reported is the one that actually applied.
	if listing.Truncated {
		payload["truncated"] = true
		payload["limit"] = listing.Limit
		payload["files_listed"] = len(listing.Paths)
	}
	if len(listing.Paths) == 0 {
		payload["searched_nothing"] = true
		payload["note"] = "no file was listed, so this result is not evidence about the " +
			"repository's contents — the path may be empty, or every file under it may be " +
			"excluded by ignore rules. Re-run with include_ignored to find out which."
	}
	return ok(payload)
}

// grepSearch answers "where in this repository does this appear".
//
// The search itself runs in the analysis plane, on ripgrep's engine — see
// manvi/dc/dcgrep and crates/dc-grep. What stays here is the contract this
// tool has always had with the model, and every clause of it is a lesson:
//
//   - An unparseable pattern is an error naming the fault, never an empty match
//     set. It used to be a substring search, and that is not a smaller feature,
//     it is a wrong answer: the alternation `sys|time` matched nothing and came
//     back as {"count":0}, which is exactly the shape of "this file does not use
//     sys or time". A model asked to remove unused imports read that as proof,
//     then read `subprocess|re|os` as proof of the same thing about imports the
//     file plainly used, and spent its entire step budget trying to reconcile
//     two contradictory facts it had been handed. Nothing in the result said
//     the pattern had not been understood.
//
//   - An uncontained search root is refused outright rather than walked to an
//     empty result, for the same reason.
//
//   - A searcher that could not be reached is an error naming what to build.
//     This is the cost of putting the engine behind the process boundary, and
//     paying it in an error beats paying it in a zero.
//
// What is new is that ignore rules now apply. `.gitignore`, `.ignore`,
// `.git/info/exclude` and hidden files are honoured, so a search of a
// repository with a build tree in it no longer spends its match budget inside
// target/ before reaching the source. That is a real change in what comes back,
// so the tool says which mode it ran in on every reply, and include_ignored
// turns the rules off for the case where the build output is the question.
func (r *Registry) grepSearch(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Pattern         string `json:"pattern"`
		Path            string `json:"path"`
		MaxResults      int    `json:"max_results"`
		IncludeIgnored  bool   `json:"include_ignored"`
		CaseInsensitive bool   `json:"case_insensitive"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.Pattern) == "" {
		return tools.Errorf("pattern is required")
	}
	if r.deps.Grep == nil {
		return tools.Errorf("no searcher is configured, so no search ran — this is not a " +
			"negative result. Build the analysis plane with `cargo build --release " +
			"--manifest-path crates/Cargo.toml`, or set " + dcgrep.BinaryEnv + " to a dcgrep binary")
	}

	// Containment is checked here as well as in the searcher. The searcher
	// enforces it because it is the process doing the reading; this check
	// exists so the refusal names the path the model actually typed, before a
	// child is spawned to reject it.
	targetPath := args.Path
	if targetPath == "" {
		targetPath = "."
	}
	full, resolveErr := r.resolveDirPath(targetPath)
	if resolveErr != nil {
		return tools.Errorf("%v", resolveErr)
	}
	rel, contained := containedRelOf(r.deps.Root, full)
	if !contained {
		return tools.Errorf("path %q is outside the repository and grep reads only inside it — "+
			"this is not a negative result, no search ran", targetPath)
	}

	req := dcgrep.Request{
		Pattern:         args.Pattern,
		Path:            rel,
		MaxResults:      args.MaxResults,
		IncludeIgnored:  args.IncludeIgnored,
		CaseInsensitive: args.CaseInsensitive,
	}
	result, refused, err := r.searchUnrefused(ctx, req)
	if err != nil {
		// Every failure the searcher reports is a fault it named — a bad
		// pattern, an unreadable root, a child that died. None of them may
		// reach the model shaped like a result.
		return tools.Errorf("%v — this is not a negative result, no search ran", err)
	}

	matches := result.matches
	if matches == nil {
		// A nil slice renders as JSON null, and null is not the same statement
		// as "no matches" to anything reading this.
		matches = []dcgrep.Match{}
	}
	payload := map[string]any{
		"pattern":              args.Pattern,
		"count":                len(matches),
		"matches":              matches,
		"files_searched":       result.filesSearched,
		"ignore_rules_applied": result.ignoreRules,
	}
	if result.truncated {
		payload["truncated"] = true
		payload["limit"] = result.limit
	}
	// What the read gate withheld is reported from the files the search was
	// kept away from, never from what matched inside them. A count of withheld
	// matches, or a list of the refused files that matched, answers "does this
	// pattern match inside .env" — and a character class bisected against that
	// answer recovers the value one bit per call.
	if len(refused) > 0 {
		names := make([]string, 0, len(refused))
		for name := range refused {
			names = append(names, name)
		}
		sort.Strings(names)
		payload["withheld"] = map[string]any{
			"files": names,
			// The rule per file, because a path withheld for being
			// hard-linked is not a credential file by name and the model
			// should not be told it is.
			"rules": refused,
			"note": fmt.Sprintf("%d file(s) under the searched path are withheld by the read "+
				"gate and were not searched, so this result does not cover them", len(names)),
		}
	}
	// Reported only when there is something to report, but never inferred from
	// silence: a search that skipped nothing carries no note, and one that
	// skipped something says exactly what and why. A capped sample must not be
	// presented as complete coverage.
	if skipped := result.skipped; skipped.Total() > 0 {
		payload["skipped"] = map[string]any{
			"too_large":            skipped.TooLarge,
			"binary":               skipped.Binary,
			"unreadable":           skipped.Unreadable,
			"unrepresentable_name": skipped.UnrepresentableName,
			"note": fmt.Sprintf("%d file(s) were not searched, so this result does not cover them",
				skipped.Total()),
		}
	}
	// A search that opened no files is the one zero that says nothing about the
	// repository, and it is otherwise byte-identical to the zero that says a
	// great deal. It is reachable without anything being broken: a `.gitignore`
	// containing `*`, a path naming an empty directory, a tree whose every file
	// is hidden. Left unmarked, a model reads "not present here" from a search
	// that never looked at a single line.
	if result.filesSearched == 0 {
		payload["searched_nothing"] = true
		payload["note"] = "no file was opened, so this result is not evidence about the " +
			"repository's contents — the path may be empty, or every file under it may be " +
			"excluded by ignore rules. Re-run with include_ignored to find out which."
	}
	return ok(payload)
}

// The engine's own bounds, mirrored because a search that is merged here has to
// know the limit it asked for. They are rust/dc-grep's DEFAULT_MAX_RESULTS,
// MAX_MAX_RESULTS and MAX_LIST_RESULTS; the engine clamps whatever it is sent,
// so a stale copy can only make the merge disagree with the engine, never widen
// what is read.
const (
	grepDefaultLimit = 50
	grepMaxLimit     = 5000
	grepListCeiling  = 200_000
	// grepMaxSubsearches bounds the fan-out of a search partitioned around
	// refused files. Past it the search is refused rather than run as a sample.
	grepMaxSubsearches = 512
	// grepRefusalWorkers bounds the pool that judges candidate files.
	grepRefusalWorkers = 8
	// grepSubsearchWorkers bounds how many partitioned dcgrep child processes
	// one search runs at once. Even with batchConcurrency = 4 concurrent
	// devcouncil_grep calls, peak child processes stay bounded at 32.
	grepSubsearchWorkers = 8
)

// grepOutcome is a search's answer once every part of the tree the read gate
// refuses has been kept out of it.
type grepOutcome struct {
	matches       []dcgrep.Match
	truncated     bool
	limit         int
	filesSearched int
	filesPruned   int
	skipped       dcgrep.Skipped
	// ignoreRules is the engine's own report of whether ignore rules applied;
	// a partitioned search reports true only if every sub-search did.
	ignoreRules bool
}

// grepRaceAttempts bounds how often a search is run again from scratch because
// the tree changed under it.
const grepRaceAttempts = 3

// searchUnrefused runs a search that never reads a file the read gate refuses,
// and returns those files alongside it.
//
// The listing and the search are two walks, so a file can become refused
// between them (a hard link made in the gap). Whether the reply may still stand
// is therefore decided after every search: the tree is listed again and every
// name in it judged again, with the same judgement the listing used
// (candidateRefusals: name and inode, no content), and the pass is accepted only
// if that gives the same names and exactly the refusals the listing did.
// Otherwise the whole of listing, partitioning and search runs again, up to
// grepRaceAttempts times. A tree that keeps changing fails with one error. That
// decision reads the two listings and the matched files' refusal state
// (revalidateMatches, below), never the matches' content.
//
// What is closed. A name that existed only while the engine walked (a hard link
// to a withheld file made just before the search and removed just after) is in
// neither listing. Its match is dropped from the reply by path (listedFilter),
// and the attempt is run again because the engine walked it (see below), so the
// isError-versus-withheld split that told a matching pattern from a non-matching
// one under such a writer is gone: both end in the same retry and the same
// error. The same drop covers a name the listing held as refused that the engine
// read anyway (the search target directory renamed and a symlink put in its
// place, which the engine canonicalises, so it walks a withheld directory and
// reads a withheld file under its own listed name): its match content never
// reaches the reply. A symlink alias on its own never leaked, because the engine
// does not follow links, skips non-regular files and opens without following.
//
// A partial narrowing, by counting (searchAttempt). The engine accounts for every
// regular file it walks, so when the net number of files walked exceeds what the
// listing held (less the refused ones), the attempt is run again and, if that
// keeps happening, ends in the one error. That closes the shapes that raise the
// net count: an unlisted hard link to a withheld file that is simply added while
// the engine walks. Its effect on the engine's cut at its limit, and on the
// aggregate counters (files_searched, files_pruned, skipped), no longer reaches
// the reply. The count is an upper bound: a file the engine fails to count (an
// index-filtered one) or one gone by the time it walks cannot trip it.
//
// It does not decide from the listing alone, and the engine-side fix (the engine
// searching only the listed set, and checking the identity of each file it
// opens; dcgrep.Request carries neither) is what would. Still open:
//   - a listed name swapped for a hard link to a withheld file only while the
//     engine reads it, and restored before either listing: the count is the
//     same, its match line is the withheld file's content, and it stands as a
//     listed, unrefused match;
//   - slack: the listing's skipped total is allowed for in the bound, because a
//     too-large, unreadable or unrepresentable file inside a searched directory
//     is walked but is not in the listing's paths, so without it a quiet tree
//     would retry. The cost is that an unreached such file elsewhere (in a
//     directory the search skips because it holds a refused file) absorbs one
//     transient alias, which then leaks the cap-slot and content-class bits as
//     before;
//   - count-preserving shapes: a listed file moved out of the tree while an
//     unlisted alias is linked in under a new name leaves the net count unchanged.
//
// Accepted cost: a transient unlisted name now ends in retry-then-error where the
// previous code dropped its match silently, so benign churn during a grep (an
// editor's atomic save, a temp file) can make it fail with the retry error after
// grepRaceAttempts attempts.
func (r *Registry) searchUnrefused(ctx context.Context, req dcgrep.Request) (*grepOutcome, map[string]string, error) {
	for range grepRaceAttempts {
		out, refused, tree, err := r.searchAttempt(ctx, req)
		if errors.Is(err, errTreeMovedDuringSearch) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		unchanged, checkErr := r.treeUnchanged(ctx, req, tree, refused, out.matches)
		if checkErr != nil {
			return nil, nil, checkErr
		}
		if unchanged {
			return out, refused, nil
		}
	}
	return nil, nil, errors.New("the tree changed under the search repeatedly; retry")
}

// listedTree is what one attempt's listing recorded: the names, and the stamps
// treeUnchanged compares after the search (nil if none could be taken).
type listedTree struct {
	paths []string
	snap  *listingStamps
}

// treeUnchanged reports whether the listing's verdicts still hold after a
// search, without looking at the pattern or at what any file holds.
//
// Fast path. The listing recorded, for every listed file, its (device, inode,
// link count, mode, ctime) and, for every directory above those files up to the
// root, its (device, inode, mode, mtime, ctime). After the search those same
// entries are read again, and if every one reads back identical and no recorded
// time lay within grepStampSlack of the start of the search, the relist and the
// rejudging are skipped. That is sound only because what the judgement
// (candidateRefusals, and readRefusal for the names it cannot shortcut) reads is
// all inside those stamps, case by case:
//
//   - A new name in a listed directory (a file, a hard link, a symlink, a
//     directory) changes that directory's mtime, so the directory differs.
//   - A rename removes a name from one directory and adds it to another, so both
//     directories' mtimes change; the moved file's own ctime changes too. A
//     renamed directory changes its parent's mtime and, unless renamed within the
//     same parent, the new parent's.
//   - A hard link to a listed file, including one made from outside the root,
//     changes that inode's link count and its ctime, so the file's stamp differs
//     and the file is judged aliased on the full path. No directory in the root
//     moves in that case, which is why files carry nlink and ctime.
//   - A symlink swapped in for a listed file or for a directory on the way
//     (plainDirs and readRefusal both look for exactly this) changes the parent's
//     mtime, and the swapped entry reads back with another inode and mode.
//   - A chmod, chown, or any inode metadata change moves that inode's ctime; a
//     file replaced under the same name has another inode.
//   - A listed entry that is gone fails its lstat and counts as changed.
//
// What the judgement reads that the stamps do not cover: nothing about a listed
// file (the credential-name rule reads the name, which is the key of the stamp;
// the alias rule reads the link count, which is in it; the on-disk spelling is
// directory membership, covered by the parents). A directory the listing holds
// no file in (an empty one, or one whose files were all ignored) would be
// invisible to that, so stampSearchTree adds every directory under the search
// path to the snapshot: a name created in any of them moves its directory's
// mtime. What no stamp can see is a name created and removed again before the
// check, or an entry under a directory beyond grepMaxWalkedDirs (no snapshot is
// kept then, and the full path runs). A stamp is also only as exact as the
// filesystem's clock, so a time within grepStampSlack of the search start, or
// ahead of it, marks the snapshot fresh and sends the call down the full path,
// which handles a change in the same tick as the recording. Without stamps on
// this platform the full path always runs.
//
// Full path. The tree is listed again, through the same walk, and every name in
// that second listing is judged with candidateRefusals, the first listing's own
// judgement. It is false if the set of names differs (a new name for an inode,
// even one for a file that was already withheld, is a new file the search may
// have read), or if any verdict differs. Judging only the first listing's names
// would miss a new link to a file that was refused already: no listed verdict moves, yet the
// search read it, and a retry's withheld report names it where the reply of a
// pattern that did not match it would not.
//
// revalidateMatches stays as a further gate on the matched files only on both
// paths, and a disagreement there takes the same route (another attempt, then
// the same error). It is a gate on listed, unrefused names only (the caller has
// dropped the rest), and for those it can add nothing while the listing holds:
// the listing guarantees a regular file reached without a symlink inside the
// root, which is everything candidateRefusal shortcuts, and every name it cannot
// show that for it judges with readRefusal itself. It can disagree only if a
// listed file changes after the second look and before this one. That is not
// only a fact about a file the search was allowed to read: under the hard-link
// swap described on searchUnrefused a listed name's matches can be a withheld
// file's content, so a disagreement here can depend on what matched. It is not a
// closed channel; it is the part of the swap residue that fails closed.
//
// A name created during the search and removed again before either check is not
// seen by either; no check outside the engine can see it.
func (r *Registry) treeUnchanged(ctx context.Context, req dcgrep.Request, tree *listedTree, refused map[string]string, matches []dcgrep.Match) (bool, error) {
	if tree.snap.holds(r, tree.paths) {
		return r.revalidateMatches(matches) == nil, nil
	}
	if grepFullRecheck != nil {
		grepFullRecheck()
	}
	again, err := r.deps.Grep.List(ctx, dcgrep.ListRequest{
		Path:           req.Path,
		MaxResults:     grepListCeiling,
		IncludeIgnored: req.IncludeIgnored,
	})
	if err != nil {
		return false, err
	}
	if again.Truncated || len(again.Paths) != len(tree.paths) {
		return false, nil
	}
	known := make(map[string]struct{}, len(tree.paths))
	for _, name := range tree.paths {
		known[name] = struct{}{}
	}
	for _, name := range again.Paths {
		if _, ok := known[name]; !ok {
			return false, nil
		}
	}
	now := r.candidateRefusals(again.Paths)
	if len(now) != len(refused) {
		return false, nil
	}
	for name, rule := range now {
		if refused[name] != rule {
			return false, nil
		}
	}
	return r.revalidateMatches(matches) == nil, nil
}

// listedFilter drops the matches that lie in a name the listing did not hold, or
// held as refused. It looks at paths only and keeps the engine's order. It is
// applied to each search's result before the results are merged and cut to the
// limit, so a dropped match never takes one of Manvi's own slots. The set of
// names that may match is built on the first result that has a match, so a
// search that matched nothing costs nothing.
type listedFilter struct {
	listed  []string
	refused map[string]string
	allowed map[string]struct{}
}

func (f *listedFilter) keep(matches []dcgrep.Match) []dcgrep.Match {
	if len(matches) == 0 {
		return matches
	}
	if f.allowed == nil {
		f.allowed = make(map[string]struct{}, len(f.listed))
		for _, name := range f.listed {
			if _, withheld := f.refused[name]; !withheld {
				f.allowed[name] = struct{}{}
			}
		}
	}
	kept := matches[:0:0]
	for _, m := range matches {
		if _, ok := f.allowed[m.Path]; ok {
			kept = append(kept, m)
		}
	}
	return kept
}

// searchAttempt is one pass of searchUnrefused: a search that never reads a file the read gate refuses,
// and returns those files alongside it, computed from the candidate set.
//
// Searching everything and dropping refused matches afterwards would make every
// other field of the reply depend on them: the cap is spent on matches nobody
// sees, so `count`, `truncated`, `limit`, `files_searched` and the withheld
// report all move with the pattern. So the candidate files are listed first —
// through the same walk, so the same set the search would open — and the
// refused ones are identified by name and inode alone. When the configured
// dcgrep binary advertises `exclude_paths`, a single search is issued with the
// sorted refused paths in `Request.ExcludePaths` so the engine skips them before
// opening or counting. Against older dcgrep binaries without `exclude_paths`,
// the legacy fallback partitions the tree into clean subtrees and single files
// via `searchTargets` and `runPartitionedSubsearches`. Either way, the reply
// cannot depend on what is inside a file that was never opened.
//
// The listing and one unpartitioned search start together, two goroutines under
// one cancellable context, so the common case, where nothing is refused, costs
// the slower of the two rather than their sum. If the listing shows anything
// refused, that speculative search is discarded without being read: it did open
// the refused files, but nothing of its result, not a count, not an error,
// reaches the reply, and the excluded (or legacy partitioned) path below runs
// instead.
func (r *Registry) searchAttempt(ctx context.Context, req dcgrep.Request) (*grepOutcome, map[string]string, *listedTree, error) {
	if req.MaxResults < 0 {
		return nil, nil, nil, fmt.Errorf("max_results must not be negative, got %d", req.MaxResults)
	}
	type speculative struct {
		res *dcgrep.Result
		err error
	}
	started := grepNow()
	specCtx, cancelSpec := context.WithCancel(ctx)
	defer cancelSpec()
	spec := make(chan speculative, 1)
	go func() {
		res, searchErr := r.deps.Grep.Search(specCtx, req)
		spec <- speculative{res, searchErr}
	}()
	// discard stops the speculative search and waits for it, so no goroutine
	// outlives the call, and returns nothing of what it found.
	discard := func() {
		cancelSpec()
		<-spec
	}

	listing, err := r.deps.Grep.List(ctx, dcgrep.ListRequest{
		Path:           req.Path,
		MaxResults:     grepListCeiling,
		IncludeIgnored: req.IncludeIgnored,
	})
	if err != nil {
		discard()
		return nil, nil, nil, err
	}
	if listing.Truncated {
		discard()
		// Not a sample to search: a search over a tree whose refused files
		// cannot all be named would have to guess which of them it may touch.
		return nil, nil, nil, fmt.Errorf("the path holds more than %d files, so the files the read gate "+
			"withholds cannot all be identified; search a narrower path", grepListCeiling)
	}
	refused, stamps, dirStamps := r.judgeListing(listing.Paths)
	tree := &listedTree{paths: listing.Paths, snap: r.snapshotTree(listing.Paths, stamps, dirStamps, started)}
	tree.snap = r.stampSearchTree(tree.snap, req.Path, started)
	keep := &listedFilter{listed: listing.Paths, refused: refused}
	if len(refused) > 0 {
		discard()
	}

	out := &grepOutcome{}
	if len(refused) == 0 {
		s := <-spec
		if s.err != nil {
			return nil, nil, nil, s.err
		}
		res := s.res
		out.matches, out.truncated, out.limit = keep.keep(res.Matches), res.Truncated, res.Limit
		out.filesPruned = res.FilesPruned
		out.filesSearched, out.skipped, out.ignoreRules = res.FilesSearched, res.Skipped, res.IgnoreRulesApplied
	} else if res, excluded, searchErr := r.searchExcluding(ctx, req, refused); searchErr != nil {
		return nil, nil, nil, searchErr
	} else if excluded {
		out.matches, out.truncated, out.limit = keep.keep(res.Matches), res.Truncated, res.Limit
		out.filesPruned = res.FilesPruned
		out.filesSearched, out.skipped, out.ignoreRules = res.FilesSearched, res.Skipped, res.IgnoreRulesApplied
	} else {
		limit := req.MaxResults
		switch {
		case limit == 0:
			limit = grepDefaultLimit
		case limit > grepMaxLimit:
			limit = grepMaxLimit
		}
		targets := searchTargets(req.Path, listing.Paths, refused)
		if len(targets) > grepMaxSubsearches {
			return nil, nil, nil, fmt.Errorf("working around %d withheld file(s) would take %d separate "+
				"searches, over the limit of %d; search a narrower path",
				len(refused), len(targets), grepMaxSubsearches)
		}
		// Every sub-search echoes the same rule setting, but the engine's
		// report is kept rather than recomputed: true only if all agree.
		out.ignoreRules = listing.IgnoreRulesApplied
		results, searchErr := r.runPartitionedSubsearches(ctx, req, targets, limit)
		if searchErr != nil {
			return nil, nil, nil, searchErr
		}
		for _, res := range results {
			if res == nil {
				continue
			}
			out.matches = append(out.matches, keep.keep(res.Matches)...)
			out.truncated = out.truncated || res.Truncated
			out.filesSearched += res.FilesSearched
			out.filesPruned += res.FilesPruned
			out.ignoreRules = out.ignoreRules && res.IgnoreRulesApplied
			addSkipped(&out.skipped, res.Skipped)
		}
		// The engine's answer is the smallest keys, so the merge keeps that
		// order and that cut.
		sort.Slice(out.matches, func(i, j int) bool {
			if out.matches[i].Path != out.matches[j].Path {
				return out.matches[i].Path < out.matches[j].Path
			}
			return out.matches[i].LineNumber < out.matches[j].LineNumber
		})
		if len(out.matches) > limit {
			out.matches, out.truncated = out.matches[:limit], true
		}
		out.limit = limit
	}

	// The engine accounts for every regular file it walks in exactly one of
	// files_searched, files_pruned or a skipped count, whatever the limit, and
	// the listing counted the same walk. More files walked than the listing held
	// (less the refused ones, which no search was pointed at) means a name
	// existed during the search that the listing did not hold, and the whole
	// answer, its cut and its counters included, may have been shaped by it. The
	// verdict reads only that total, which is the same whatever the extra file
	// holds, never what matched or what class of file it is.
	if walked := out.filesSearched + out.filesPruned + out.skipped.Total(); walked > len(listing.Paths)-len(refused)+listing.Skipped.Total() {
		return nil, nil, nil, errTreeMovedDuringSearch
	}
	return out, refused, tree, nil
}

// grepExcludeProbe reports whether a search may hand the engine the refused
// names in Request.ExcludePaths: the client's advertised capability. Tests
// replace it to drive the partitioned path, or to model a probe that the search
// itself then contradicts.
var grepExcludeProbe = func(ctx context.Context, c *dcgrep.Client) bool {
	return c.SupportsExcludePaths(ctx)
}

// searchExcluding runs the single post-listing search with the refused names,
// sorted, in Request.ExcludePaths. It reports false with no error when the
// engine takes no exclude list, whether the probe said so or the search refused
// with dcgrep.ErrExcludePathsUnsupported after the probe said otherwise; the
// caller then takes the partitioned path. The client makes that refusal before
// any process starts, so nothing of the refused attempt can reach the reply.
func (r *Registry) searchExcluding(ctx context.Context, req dcgrep.Request, refused map[string]string) (*dcgrep.Result, bool, error) {
	if !grepExcludeProbe(ctx, r.deps.Grep) {
		return nil, false, nil
	}
	exclude := make([]string, 0, len(refused))
	for name := range refused {
		exclude = append(exclude, name)
	}
	sort.Strings(exclude)
	sub := req
	sub.ExcludePaths = exclude
	res, err := r.deps.Grep.Search(ctx, sub)
	switch {
	case errors.Is(err, dcgrep.ErrExcludePathsUnsupported):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return res, true, nil
}

// errTreeMovedDuringSearch is searchAttempt's report that the engine walked
// more files than the listing held; searchUnrefused runs the attempt again.
var errTreeMovedDuringSearch = errors.New("the engine walked a file the listing did not hold")

// runPartitionedSubsearches executes independent dcgrep subsearches across
// targets using a bounded worker pool. Each worker writes only its own result
// slot so callers can fold results deterministically in target order. The first
// error (or parent context cancellation) cancels all queued and in-flight
// subsearches, and the call waits for every worker and child process to exit
// before returning. Remaining targets are never short-circuited when matches
// reach limit because the walked-file check requires complete counts across
// every target.
func (r *Registry) runPartitionedSubsearches(
	ctx context.Context,
	req dcgrep.Request,
	targets []string,
	limit int,
) ([]*dcgrep.Result, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	subCtx, cancelSub := context.WithCancel(ctx)
	defer cancelSub()

	results := make([]*dcgrep.Result, len(targets))
	next := make(chan int)
	var errOnce sync.Once
	var firstErr error
	var wg sync.WaitGroup

	workers := min(grepSubsearchWorkers, len(targets))
	for range workers {
		wg.Go(func() {
			for i := range next {
				if subCtx.Err() != nil {
					return
				}
				sub := req
				sub.Path, sub.MaxResults = targets[i], limit
				res, searchErr := r.deps.Grep.Search(subCtx, sub)
				if searchErr != nil {
					errOnce.Do(func() {
						firstErr = searchErr
						cancelSub()
					})
					return
				}
				results[i] = res
			}
		})
	}

feed:
	for i := range targets {
		if subCtx.Err() != nil {
			break feed
		}
		select {
		case next <- i:
		case <-subCtx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func addSkipped(dst *dcgrep.Skipped, add dcgrep.Skipped) {
	dst.TooLarge += add.TooLarge
	dst.Binary += add.Binary
	dst.Unreadable += add.Unreadable
	dst.UnrepresentableName += add.UnrepresentableName
}

// revalidateMatches judges the files a finished search matched in with the full
// readRefusal, once per file, and fails if any is refused now. It is the second
// gate of treeUnchanged, whose caller turns a failure into another attempt and
// then one error (see treeUnchanged for what that does and does not close). Up
// to grepMaxLimit matches can share a few files, and the full judgement is far
// dearer than the search it gates, so each file is judged once, after the search has finished and never from an earlier verdict.
func (r *Registry) revalidateMatches(matches []dcgrep.Match) error {
	judged := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		if _, done := judged[m.Path]; done {
			continue
		}
		judged[m.Path] = struct{}{}
		if r.readRefusal(m.Path) != "" {
			return errors.New("a file the search matched is refused now")
		}
	}
	return nil
}

// candidateRefusals is readRefusal for names the walk itself produced, which is
// what makes it cheap enough to ask of every file in a repository. A listed
// path is a regular file reached without following a symlink, inside the root,
// spelled as it is on disk, so the three things readRefusal pays for per path
// (containment, resolving links on the way, reading back the on-disk spelling)
// have nothing left to find, and the verdict reduces to the credential-name
// rule and the link count. Measured on 3,000 files, the full judgement per path
// was 15x the cost of the search it gated. A test holds the two equal on a
// mixed tree.
func (r *Registry) candidateRefusals(names []string) map[string]string {
	refused, _, _ := r.judgeListing(names)
	return refused
}

// judgeListing is candidateRefusals that also hands back, for each name, the
// stamp read from the very lstat the verdict was made on, and the directory
// stamps recorded by plainDirs, so recording a snapshot of the listing costs no
// further syscall for the names and directories the shortcut handles. A name
// judged the long way, or whose lstat failed, has no stamp here (ok false) and
// snapshotTree reads it itself.
func (r *Registry) judgeListing(names []string) (map[string]string, []stampedName, map[string]fsStamp) {
	// Each verdict is a few filesystem calls and they are independent, so they
	// run on a bounded pool: profiled at 3,000 files, the time was all in those
	// calls.
	rules := make([]string, len(names))
	stamps := make([]stampedName, len(names))
	dirs := &plainDirs{root: r.deps.Root, known: map[string]dirVerdict{}}
	workers := min(grepRefusalWorkers, len(names))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= len(names) {
					return
				}
				rules[i], stamps[i] = r.candidateRefusal(names[i], dirs)
			}
		}()
	}
	wg.Wait()
	refused := map[string]string{}
	for i, name := range names {
		if rules[i] != "" {
			refused[name] = rules[i]
		}
	}
	dirStamps := make(map[string]fsStamp, len(dirs.known))
	for dir, v := range dirs.known {
		if v.stamp.ok {
			dirStamps[dir] = v.stamp.st
		}
	}
	return refused, stamps, dirStamps
}

// candidateRefusal is the verdict for one listed name. The shortcut is used
// only where every branch of readRefusal other than the credential-name rule
// and the link count provably cannot fire:
//
//   - normalisation and containment (NUL, ".." and "." parts, empty parts,
//     backslashes, a trailing dot or space that the platform may strip, a
//     spelling that converges differently) cannot fire on a cleanName, which is
//     plain ASCII with none of those;
//   - symlink resolution cannot fire when every directory on the way is a real
//     directory, checked once per directory by plainDirs, and the leaf is a
//     regular file by lstat;
//   - the on-disk-spelling rule cannot differ for an ASCII name that exists
//     under that exact spelling, and the credential-name rule is run on it.
//
// Every other name, and any name whose file is not what the walk reported,
// gets the full readRefusal. Conservative by construction: the fallback is the
// definition, so the shortcut may only ever agree with it.
func (r *Registry) candidateRefusal(name string, dirs *plainDirs) (string, stampedName) {
	if !cleanName(name) || !dirs.plain(path.Dir(name)) {
		return r.readRefusal(name), stampedName{}
	}
	if isSecretReadSpelling(name) {
		return string(policy.RuleSecretRead), stampedName{}
	}
	full := filepath.Join(r.deps.Root, filepath.FromSlash(name))
	if st, ok := lstatStamp(full); ok {
		if !st.isRegular() {
			return r.readRefusal(name), stampedName{}
		}
		if st.nlink != 1 {
			return ruleAliasedRead, stampedName{st, true}
		}
		return "", stampedName{st, true}
	}
	fi, err := safefile.Lstat(full)
	if err != nil || !fi.Mode().IsRegular() {
		return r.readRefusal(name), stampedName{}
	}
	st, ok := stampOfInfo(fi)
	if !singleNameFile(full, fi) {
		return ruleAliasedRead, stampedName{st, ok}
	}
	return "", stampedName{st, ok}
}

// cleanName reports whether a slash-separated name is made only of plain ASCII
// components: letters, digits, and "_", "-", "." with no component empty, "."
// or "..", none ending in a dot, and none a name Windows reserves. Case folds,
// Unicode normalisation, separators and trailing characters the platform may
// alter are all outside it, so none of them can make the shortcut diverge.
func cleanName(name string) bool {
	if name == "" {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." || strings.HasSuffix(part, ".") {
			return false
		}
		for i := range len(part) {
			c := part[i]
			plain := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
				c == '_' || c == '-' || c == '.'
			if !plain {
				return false
			}
		}
		stem, _, _ := strings.Cut(strings.ToUpper(part), ".")
		switch stem {
		case "CON", "PRN", "AUX", "NUL":
			return false
		}
		if len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) &&
			stem[3] >= '0' && stem[3] <= '9' {
			return false
		}
	}
	return true
}

// dirVerdict holds a plainDirs verdict together with the lstat stamp read while
// checking that directory, so snapshotTree does not re-stat it.
type dirVerdict struct {
	plain bool
	stamp stampedName
}

// plainDirs answers, once per directory, whether every component of a
// repository-relative directory is a real directory rather than a symlink.
type plainDirs struct {
	root  string
	mu    sync.Mutex
	known map[string]dirVerdict
}

func (p *plainDirs) plain(dir string) bool {
	if dir == "." || dir == "" {
		return true
	}
	p.mu.Lock()
	v, seen := p.known[dir]
	p.mu.Unlock()
	if seen {
		return v.plain
	}
	full := filepath.Join(p.root, filepath.FromSlash(dir))
	var isDir bool
	var stamp stampedName
	if st, ok := lstatStamp(full); ok {
		isDir = st.isDir()
		stamp = stampedName{st: st, ok: true}
	} else if fi, err := safefile.Lstat(full); err == nil && fi != nil {
		isDir = fi.IsDir() && fi.Mode()&fs.ModeSymlink == 0
		if st, ok := stampOfInfo(fi); ok {
			stamp = stampedName{st: st, ok: true}
		}
	}
	verdict := isDir && p.plain(path.Dir(dir))
	p.mu.Lock()
	p.known[dir] = dirVerdict{plain: verdict, stamp: stamp}
	p.mu.Unlock()
	return verdict
}

// searchTargets covers every unrefused file in files with the fewest search
// paths: the topmost directory under scope that holds no refused file, or the
// file itself where its directory does. Directories on the way to a refused
// file are never searched as a whole.
func searchTargets(scope string, files []string, refused map[string]string) []string {
	scope = strings.Trim(strings.TrimPrefix(scope, "./"), "/")
	if scope == "." {
		scope = ""
	}
	dirOf := func(p string) string {
		if i := strings.LastIndexByte(p, '/'); i >= 0 {
			return p[:i]
		}
		return ""
	}
	tainted := map[string]bool{}
	for name := range refused {
		for d := dirOf(name); ; d = dirOf(d) {
			tainted[d] = true
			if d == "" {
				break
			}
		}
	}
	chosen := map[string]bool{}
	for _, name := range files {
		if _, bad := refused[name]; bad {
			continue
		}
		target := name
		// Outermost first: the first clean directory is the widest one.
		for i := -1; i < len(name); i++ {
			if i >= 0 && name[i] != '/' {
				continue
			}
			d := ""
			if i >= 0 {
				d = name[:i]
			}
			inScope := scope == "" || d == scope || strings.HasPrefix(d, scope+"/")
			if inScope && !tainted[d] {
				target = d
				break
			}
		}
		chosen[target] = true
	}
	targets := make([]string, 0, len(chosen))
	for target := range chosen {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	return targets
}

func (r *Registry) patchFile(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Path               string  `json:"path"`
		TargetContent      string  `json:"target_content"`
		ReplacementContent *string `json:"replacement_content"`
		StartLine          int     `json:"start_line,omitempty"`
		EndLine            int     `json:"end_line,omitempty"`
		AllowMultiple      bool    `json:"allow_multiple,omitempty"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return tools.Errorf("path is required")
	}
	if args.TargetContent == "" {
		return tools.Errorf("target_content is required")
	}
	if args.ReplacementContent == nil {
		return tools.Errorf("replacement_content is required")
	}
	replacementContent := *args.ReplacementContent

	task, refusal := r.authorisingTask(ctx, "patching")
	if refusal != nil {
		return *refusal
	}
	// Pinned before evaluation and before any approval prompt: patch is
	// read-modify-write, so both halves must address the same verified file,
	// and a directory swapped mid-deliberation must void the whole operation.
	normalizedPatch, inside, safe := normalizeRepoPathGuarded(r.deps.Root, args.Path)
	if !safe {
		return tools.Errorf("path %q is outside the repository", args.Path)
	}
	var pinned *pinnedTarget
	if inside {
		var err error
		pinned, err = pinWriteTarget(r.deps.Root, normalizedPatch)
		if err != nil {
			return tools.Errorf("%v", err)
		}
	}
	decision, err := r.deps.Gate.EvaluateWrite(args.Path, task, dc.OpModify)
	if err != nil {
		return unavailable("policy decision", err)
	}
	if decision.Blocked() {
		var preview string
		if r.deps.Approver != nil && decision.Overridable() {
			preview = patchDiffPreview(decision.Target, pinned, args.Path, args.TargetContent, replacementContent, args.StartLine, args.EndLine, args.AllowMultiple)
		}
		escalated, ok := r.escalate(ctx, decision, decision.Target, preview)
		if !ok {
			return r.refusal(decision)
		}
		decision = escalated
	}

	full, err := r.resolvePath(args.Path)
	if err != nil {
		return tools.Errorf("%v", err)
	}

	var content string
	if pinned != nil {
		data, err := pinned.Read(maxPatchReadBytes)
		if err != nil {
			return tools.Errorf("%v", err)
		}
		content = string(data)
	} else {
		data, err := os.ReadFile(full)
		if err != nil {
			if os.IsNotExist(err) {
				return tools.Errorf("file %s does not exist; use devcouncil_write_file to create new files", args.Path)
			}
			return tools.Errorf("reading %s: %v", args.Path, err)
		}
		content = string(data)
	}
	// Whether the agent had this exact file in full before the patch: then it
	// also knows the whole patched result, and the overwrite guard follows it.
	// A patch on a file it never read in full, or one changed since, records
	// nothing — an anchor match is not a read.
	seen, wasRead := r.inspected.digest(decision.Target)
	readBefore := wasRead && seen == sha256.Sum256([]byte(content))

	var patchErr error
	content, patchErr = applyPatchContent(content, args.Path, args.TargetContent, replacementContent, args.StartLine, args.EndLine, args.AllowMultiple)
	if patchErr != nil {
		return tools.Errorf("%v", patchErr)
	}

	if pinned != nil {
		if err := pinned.Write([]byte(content), 0o644); err != nil {
			return writeFailure(decision.Target, "writing patched "+args.Path, err)
		}
	} else {
		if err := writeUnpinned(full, []byte(content)); err != nil {
			return writeFailure(decision.Target, "writing patched "+args.Path, err)
		}
	}
	if readBefore {
		r.inspected.mark(decision.Target, sha256.Sum256([]byte(content)))
	}

	return r.noteWriteImpact(ctx, annotate(
		tools.Result{
			Text:  fmt.Sprintf("patched %s (%d bytes)", decision.Target, len(content)),
			Wrote: []string{decision.Target},
		},
		decision), decision.Target)
}

// matchCandidates keeps the paths that match pattern, either whole or by their
// last component, stopping once limit have matched.
//
// A path matches when fnmatch.Match accepts the path or its base name. That
// rule is unchanged; what this skips is a second call whose answer is already
// known. For a path pattern that is every base-name call, about a third of the
// loop over a full 200,000-path listing; for a base-name pattern such as
// "*.go" it is only the files at the top of the listed directory:
//
//   - A path with no '/' is its own base name, so the second call would repeat
//     the first with the same arguments.
//   - A pattern with a '/' before its first '[' can never match a base name.
//     Every unit before the first '[' is a '*', a '?' or a literal — no
//     bracket expression can have begun yet to swallow the '/' — so that '/'
//     is a literal the matcher must consume against a '/' in the name, and a
//     base name has none. A '/' after a '[' may sit inside a class, where a
//     negated set matches non-'/' characters too, so that case is left to the
//     matcher rather than reasoned about here. Note that "no '/' in the
//     pattern" proves nothing the other way: in Python's fnmatch '*' crosses
//     a separator.
//
// TestMatchCandidatesSkipsOnlyWhatCannotMatch pins this against the unskipped
// rule over generated patterns, brackets and all.
func matchCandidates(pattern string, paths []string, limit int) ([]string, bool) {
	baseCanMatch := !slashBeforeFirstBracket(pattern)
	matches := []string{}
	for _, path := range paths {
		if len(matches) >= limit {
			return matches, true
		}
		if fnmatch.Match(pattern, path) {
			matches = append(matches, path)
			continue
		}
		if !baseCanMatch {
			continue
		}
		if idx := strings.LastIndex(path, "/"); idx >= 0 && fnmatch.Match(pattern, path[idx+1:]) {
			matches = append(matches, path)
		}
	}
	return matches, false
}

// slashBeforeFirstBracket reports a literal '/' that no bracket expression can
// contain: one that comes before any '[' at all. Bytes suffice — neither '/'
// nor '[' can occur inside a multi-byte UTF-8 sequence.
func slashBeforeFirstBracket(pattern string) bool {
	head := pattern
	if i := strings.IndexByte(pattern, '['); i >= 0 {
		head = pattern[:i]
	}
	return strings.IndexByte(head, '/') >= 0
}

func (r *Registry) findFiles(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Pattern        string `json:"pattern"`
		Path           string `json:"path,omitempty"`
		MaxResults     int    `json:"max_results,omitempty"`
		IncludeIgnored bool   `json:"include_ignored,omitempty"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.Pattern) == "" {
		return tools.Errorf("pattern is required")
	}
	if args.MaxResults <= 0 {
		args.MaxResults = 100
	}
	if r.deps.Grep == nil {
		return tools.Errorf("no searcher is configured, so no listing ran — this is not an " +
			"empty repository. Build the analysis plane with `cargo build --release " +
			"--manifest-path crates/Cargo.toml`, or set " + dcgrep.BinaryEnv + " to a dcgrep binary")
	}

	targetPath := args.Path
	if targetPath == "" {
		targetPath = "."
	}
	full, err := r.resolveDirPath(targetPath)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	rel, contained := containedRelOf(r.deps.Root, full)
	if !contained {
		return tools.Errorf("path %q is outside the repository and this tool reads only inside it — "+
			"this is not an empty result, no listing ran", targetPath)
	}

	// The file list comes from the same walk devcouncil_grep searches, which is
	// the whole point of routing this through the analysis plane.
	//
	// It used to be a second filepath.WalkDir with its own five-name skip list,
	// and once grep moved onto ripgrep's ignore rules the two disagreed: this
	// tool reported `dist/generated.go` in a repository whose .gitignore
	// excluded `dist/`, and grep would never open it. An agent handed both
	// answers had no way to tell which described the tree it was editing.
	//
	// The listing is over-fetched deliberately. Matching happens below, so the
	// searcher's own limit would otherwise truncate the *candidates* rather
	// than the results, and a glob matching one file deep in a large tree would
	// come back empty because the first hundred paths did not match it.
	listing, err := r.deps.Grep.List(ctx, dcgrep.ListRequest{
		Path:           rel,
		MaxResults:     dcgrep.MaxListResults,
		IncludeIgnored: args.IncludeIgnored,
	})
	if err != nil {
		return tools.Errorf("%v — this is not an empty result, no listing ran", err)
	}

	// Matched here rather than in the analysis plane, and with the harness's
	// own fnmatch. That engine is pinned to a 775-case CPython parity fixture
	// shared with crates/dc-glob; moving the matching across the boundary would
	// fork the glob semantics to gain nothing. What was wrong was never the
	// matching — it was that there were two walks.
	matches, truncated := matchCandidates(args.Pattern, listing.Paths, args.MaxResults)

	payload := map[string]any{
		"pattern":              args.Pattern,
		"path":                 targetPath,
		"count":                len(matches),
		"files":                matches,
		"files_considered":     len(listing.Paths),
		"ignore_rules_applied": listing.IgnoreRulesApplied,
	}
	if truncated {
		payload["truncated"] = true
		payload["limit"] = args.MaxResults
	}
	// The candidate list itself was capped, so even an untruncated match list
	// does not cover the repository. Two different truncations, reported
	// separately, because they mean different things: one says "more matched",
	// the other says "more was never looked at".
	if listing.Truncated {
		payload["candidates_truncated"] = true
		payload["note"] = fmt.Sprintf(
			"only the first %d files were considered, so this list may be incomplete; "+
				"narrow it with the path argument", listing.Limit)
	}
	if listing.Skipped.Total() > 0 {
		payload["skipped"] = map[string]any{
			"unreadable":           listing.Skipped.Unreadable,
			"unrepresentable_name": listing.Skipped.UnrepresentableName,
		}
	}
	if len(listing.Paths) == 0 {
		payload["searched_nothing"] = true
		payload["note"] = "no file was listed, so this result is not evidence about the " +
			"repository's contents — the path may be empty, or every file under it may be " +
			"excluded by ignore rules. Re-run with include_ignored to find out which."
	}
	return ok(payload)
}
