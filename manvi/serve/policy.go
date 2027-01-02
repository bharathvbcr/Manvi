package serve

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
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
	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
	"github.com/bharathvbcr/Manvi/manvi/internal/filelock"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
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
	// RuleBranchPinnedPush is the Hard rule emitted when a git push command
	// violates an active AllowedPushBranch pin (wrong target branch, force
	// flags, tag pushes, deletions, or --all/--mirror).
	RuleBranchPinnedPush = "command.branch_pinned_push"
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

// beyondPostureDegraded mirrors tui.beyondPostureDegraded: under yolo the
// posture reason already says hard rules are off, so their marker is not also
// counted as a check that could not run. DegradedChecks still lists it.
func beyondPostureDegraded(posture string, degraded []string) []string {
	if posture != flags.PostureYolo {
		return degraded
	}
	out := make([]string, 0, len(degraded))
	for _, d := range degraded {
		if !ui.IsOnlyHardRulesDisabled([]string{d}) {
			out = append(out, d)
		}
	}
	return out
}

func countNoun(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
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
		reasons = append(reasons, countNoun(len(weak), "safety flag")+" off default")
	}
	if deg := beyondPostureDegraded(postureTier, degradedChecks); len(deg) > 0 {
		reasons = append(reasons, countNoun(len(deg), "check")+" could not run")
	}
	if activeGrantCount > 0 {
		reasons = append(reasons, countNoun(activeGrantCount, "override")+" applied")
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
	summary := BuildGovernanceSummary(s.postureTier, s.posture, s.weakenedFlags, degraded, grants)
	summary.ActivePolicyBundle = s.activeBundleSummary()
	return summary
}

// governanceStatus answers the read-only governance.status op.
func (s *Server) governanceStatus(p GovernanceStatusParams) (GovernanceSummary, *Error) {
	return s.governanceSummary(p.Root), nil
}

// demote resolves a decision under the posture.
//
// Only Soft denials move. A Hard denial is by definition one no task scope
// could authorise — a write to .env, a path outside the root, a force push
// over a protected branch — and those are the rules the host is embedding the
// gate *for*. A Warn already allows and is passed through with its note.
//
// Remote pull-request mutations (`gh pr merge` and `gh pr close`) are never
// demoted under PostureHost. DevCouncil refuses the forms it parses under the
// hard command.remote_pr_mutation, which no allowlist entry clears (only a
// signed approval ticket would); for the forms it does not parse, the soft
// `command.not_allowed` they reach is kept here rather than turned into an
// allow.
func (p Posture) demote(d policy.Decision, reason string) policy.Decision {
	return p.demoteWithCommand(d, d.Target, reason)
}

func (p Posture) demoteWithCommand(d policy.Decision, command, reason string) policy.Decision {
	if p != PostureHost || d.Action != policy.Deny || d.Severity != policy.Soft {
		return d
	}
	if d.Rule == RuleBranchPinnedPush || d.Rule == policy.RuleCommandForcePush {
		return d
	}
	if d.Rule == policy.RuleCommandNotAllowed {
		if refusalReason, blocked := remotePRMutationReason(command); blocked {
			if d.Reason == "" {
				d.Reason = refusalReason
			}
			return d
		}
	}
	if (d.Rule == policy.RuleCommandNotAllowed || d.Rule == policy.RuleCommandRemotePush) && isForcePushCommand(command) {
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

// extractedShellCommand represents a single CallExpr command invocation
// collected from a parsed POSIX/Bash AST.
type extractedShellCommand struct {
	tokens  []string
	dynamic []bool // parallel to tokens; true when the word has dynamic expansion
	// brace is parallel to tokens; true when the token came from Bash brace
	// expansion. Expansion is exact, so most checks read the expanded tokens
	// as written, but a brace in the command word or a git option/subcommand
	// position means the invoked program was spelled indirectly, and the push
	// guards refuse that (see braceAlignedSuffix).
	brace []bool
}

// extractedShellAST holds all CallExpr invocations collected by walking a
// parsed Bash AST, or parseErr/failClosedErr if the command string failed to
// parse or contained an unreadable/over-nested shell invocation.
type extractedShellAST struct {
	commands      []extractedShellCommand
	parseErr      error
	failClosedErr error
}

// maxBraceExpandedTokensPerClause bounds the total number of tokens produced
// by Bash brace expansion within a single shell CallExpr clause. Expansions
// exceeding this cap stop immediately and fail closed as dynamic tokens.
const maxBraceExpandedTokensPerClause = 64

// extractShellCommands parses command in Bash-compatible mode and walks the
// entire AST (subshells, brace groups, process/command substitutions,
// pipelines, logical lists, conditionals, loops, function definitions,
// assignments, and redirections) to collect every CallExpr invocation,
// recursively inspecting nested shell `-c` payloads up to maxNestedShellDepth.
// Unquoted Bash brace expressions are lazily expanded up to
// maxBraceExpandedTokensPerClause tokens per clause; expansions that error or
// exceed the cap fail closed as dynamic tokens.
func extractShellCommands(command string) extractedShellAST {
	return extractShellCommandsWithDepth(command, 0, false)
}

func extractShellCommandsWithDepth(command string, depth int, inheritedStdinFed bool) extractedShellAST {
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(command), "")
	if err != nil {
		return extractedShellAST{parseErr: err}
	}
	var out extractedShellAST
	var ancestors []syntax.Node
	syntax.Walk(file, func(node syntax.Node) bool {
		if node == nil {
			ancestors = ancestors[:len(ancestors)-1]
			return true
		}
		if out.parseErr != nil || out.failClosedErr != nil {
			return false
		}
		cont := true
		if call, ok := node.(*syntax.CallExpr); ok && len(call.Args) > 0 {
			tokens := make([]string, 0, len(call.Args))
			dynamic := make([]bool, 0, len(call.Args))
			brace := make([]bool, 0, len(call.Args))
			expandedTotal := 0
			for _, word := range call.Args {
				if !syntax.SplitBraces(word) {
					tok, dyn := wordToShellToken(word)
					tokens = append(tokens, tok)
					dynamic = append(dynamic, dyn)
					brace = append(brace, false)
					continue
				}
				var wordTokens []string
				var wordDyn []bool
				failClosed := false
				for expanded, expErr := range expand.BracesSeq(nil, word) {
					if expErr != nil {
						failClosed = true
						break
					}
					expandedTotal++
					if expandedTotal > maxBraceExpandedTokensPerClause {
						failClosed = true
						break
					}
					tok, dyn := wordToShellToken(expanded)
					wordTokens = append(wordTokens, tok)
					wordDyn = append(wordDyn, dyn)
				}
				if failClosed || len(wordTokens) == 0 {
					tokens = append(tokens, "")
					dynamic = append(dynamic, true)
					brace = append(brace, true)
					continue
				}
				tokens = append(tokens, wordTokens...)
				dynamic = append(dynamic, wordDyn...)
				for range wordTokens {
					brace = append(brace, true)
				}
			}
			out.commands = append(out.commands, extractedShellCommand{
				tokens:  tokens,
				dynamic: dynamic,
				brace:   brace,
			})
			unwrapped, unwrappedDyn, failClosedWrapper := unwrapCommandWrappers(tokens, dynamic)
			if failClosedWrapper == "" && len(unwrapped) > 0 {
				stdinFed := hasStdinFedContext(ancestors, inheritedStdinFed)
				script, isNested, nestedErr := extractNestedShellScript(unwrapped, unwrappedDyn, stdinFed)
				if nestedErr != nil {
					out.failClosedErr = nestedErr
					cont = false
				} else if isNested {
					if depth >= maxNestedShellDepth {
						out.failClosedErr = fmt.Errorf("nested shell -c recursion depth exceeds limit (%d)", maxNestedShellDepth)
						cont = false
					} else {
						nested := extractShellCommandsWithDepth(script, depth+1, stdinFed)
						if nested.parseErr != nil {
							out.parseErr = nested.parseErr
							cont = false
						} else if nested.failClosedErr != nil {
							out.failClosedErr = nested.failClosedErr
							cont = false
						} else {
							out.commands = append(out.commands, nested.commands...)
						}
					}
				}
			}
		}
		if cont {
			ancestors = append(ancestors, node)
		}
		return cont
	})
	return out
}

// hasStdinFedContext reports whether the current AST node inherits stdin from
// an outer stdin-fed shell, sits on the right-hand side of a pipeline (`|` or
// `|&`), or is enclosed by a statement carrying a stdin redirection (`<`, `<>`,
// `<&`, `<<`, `<<-`, or `<<<`).
func hasStdinFedContext(ancestors []syntax.Node, inheritedStdinFed bool) bool {
	if inheritedStdinFed {
		return true
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		switch n := ancestors[i].(type) {
		case *syntax.Stmt:
			if stmtHasStdinRedirect(n) {
				return true
			}
		case *syntax.BinaryCmd:
			if (n.Op == syntax.Pipe || n.Op == syntax.PipeAll) && i+1 < len(ancestors) && ancestors[i+1] == n.Y {
				return true
			}
		}
	}
	return false
}

// stmtHasStdinRedirect reports whether stmt carries a redirection targeting
// standard input (implicit fd 0 or explicit fd 0).
func stmtHasStdinRedirect(stmt *syntax.Stmt) bool {
	for _, r := range stmt.Redirs {
		if r.N != nil && r.N.Value != "0" {
			continue
		}
		switch r.Op {
		case syntax.RdrIn, syntax.RdrInOut, syntax.DplIn, syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
			return true
		}
	}
	return false
}

// extractNestedShellScript inspects a command whose leading wrappers have
// already been stripped. If it invokes a POSIX/Bash-compatible shell
// (`sh`, `bash`, `dash`, `zsh`, `ksh`, `ash`) with `-c` (or bundled short flags
// containing `c`), it returns the static script argument with isNested=true.
// It returns a non-nil error (fail-closed) if an option or option operand
// before the script is dynamic, if `-c` is present with a missing or dynamic
// script argument, or if `-c` is absent and stdinFed is true while the shell
// reads commands from stdin (no positional script-file operand, `-s`, a dynamic
// operand after `--`, or a stdin device path).
func extractNestedShellScript(tokens []string, dynamic []bool, stdinFed bool) (string, bool, error) {
	if len(tokens) == 0 || (len(dynamic) > 0 && dynamic[0]) {
		return "", false, nil
	}
	switch commandBasename(tokens[0]) {
	case "sh", "bash", "dash", "zsh", "ksh", "ash":
	default:
		return "", false, nil
	}
	hasC := false
	hasS := false
	i := 1
	for i < len(tokens) {
		if i < len(dynamic) && dynamic[i] {
			return "", true, fmt.Errorf("dynamic argument %q to %s", tokens[i], tokens[0])
		}
		arg := tokens[i]
		if arg == "--" || arg == "-" {
			i++
			break
		}
		if strings.HasPrefix(arg, "--") {
			if arg == "--rcfile" || arg == "--init-file" {
				if i+1 >= len(tokens) {
					i++
					break
				}
				if i+1 < len(dynamic) && dynamic[i+1] {
					return "", true, fmt.Errorf("dynamic operand to %s %s", tokens[0], arg)
				}
				i += 2
				continue
			}
			i++
			continue
		}
		if (strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "+")) && len(arg) > 1 {
			isDash := arg[0] == '-'
			short := arg[1:]
			argCount := 0
			for idx := 0; idx < len(short); idx++ {
				ch := short[idx]
				if isDash && ch == 'c' {
					hasC = true
				}
				if isDash && ch == 's' {
					hasS = true
				}
				if ch == 'o' || ch == 'O' {
					argCount++
				}
			}
			for k := 1; k <= argCount; k++ {
				if i+k >= len(tokens) {
					return "", true, fmt.Errorf("missing operand to %s %s", tokens[0], arg)
				}
				if i+k < len(dynamic) && dynamic[i+k] {
					return "", true, fmt.Errorf("dynamic operand to %s %s", tokens[0], arg)
				}
				if strings.HasPrefix(tokens[i+k], "-") || strings.HasPrefix(tokens[i+k], "+") {
					return "", true, fmt.Errorf("missing operand to %s %s (got flag %q)", tokens[0], arg, tokens[i+k])
				}
			}
			i += 1 + argCount
			continue
		}
		break
	}
	if !hasC {
		if stdinFed {
			readsStdin := hasS || i >= len(tokens)
			if !readsStdin && i < len(tokens) {
				if i < len(dynamic) && dynamic[i] {
					return "", true, fmt.Errorf("dynamic script operand %q to stdin-fed %s", tokens[i], tokens[0])
				}
				switch tokens[i] {
				case "/dev/stdin", "/dev/fd/0", "/proc/self/fd/0":
					readsStdin = true
				}
			}
			if readsStdin {
				return "", true, fmt.Errorf("stdin-fed %s invocation cannot be statically inspected", tokens[0])
			}
		}
		return "", false, nil
	}
	if i >= len(tokens) {
		return "", true, fmt.Errorf("%s -c missing command string", tokens[0])
	}
	if i < len(dynamic) && dynamic[i] {
		return "", true, fmt.Errorf("%s -c script argument is dynamic", tokens[0])
	}
	return tokens[i], true, nil
}

// wordToShellToken converts a parsed shell Word into its statically resolved
// argument string and reports whether any part of the word relies on dynamic
// expansion (parameter expansion, command/process/arithmetic substitution,
// brace expansion, or extended globbing) that cannot be resolved statically.
func wordToShellToken(word *syntax.Word) (string, bool) {
	if word == nil {
		return "", false
	}
	syntax.SplitBraces(word)
	var b strings.Builder
	dynamic := false
	for _, part := range word.Parts {
		if appendWordPart(&b, part, false) {
			dynamic = true
		}
	}
	return b.String(), dynamic
}

func appendWordPart(b *strings.Builder, part syntax.WordPart, inDoubleQuotes bool) bool {
	switch p := part.(type) {
	case *syntax.Lit:
		if inDoubleQuotes {
			unescapeDoubleQuotedLit(b, p.Value)
		} else {
			unescapeUnquotedLit(b, p.Value)
		}
		return false
	case *syntax.SglQuoted:
		if p.Dollar {
			unescapeANSIC(b, p.Value)
		} else {
			b.WriteString(p.Value)
		}
		return false
	case *syntax.DblQuoted:
		dyn := false
		for _, sub := range p.Parts {
			if appendWordPart(b, sub, true) {
				dyn = true
			}
		}
		return dyn
	case *syntax.ParamExp:
		if p.Param != nil && p.Param.Value != "" {
			b.WriteByte('$')
			b.WriteString(p.Param.Value)
		} else {
			b.WriteByte('$')
		}
		return true
	case *syntax.CmdSubst:
		b.WriteString("$(...)")
		return true
	case *syntax.ArithmExp:
		b.WriteString("$((...))")
		return true
	case *syntax.ProcSubst:
		b.WriteString(p.Op.String())
		b.WriteString("...)")
		return true
	case *syntax.BraceExp:
		b.WriteString("{...}")
		return true
	default:
		b.WriteString("$")
		return true
	}
}

func unescapeUnquotedLit(b *strings.Builder, s string) {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			if s[i+1] == '\n' {
				i++
				continue
			}
			if s[i+1] == '\r' && i+2 < len(s) && s[i+2] == '\n' {
				i += 2
				continue
			}
			i++
			b.WriteByte(s[i])
			continue
		}
		b.WriteByte(s[i])
	}
}

func unescapeDoubleQuotedLit(b *strings.Builder, s string) {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case '$', '`', '"', '\\':
				i++
				b.WriteByte(s[i])
				continue
			case '\n':
				i++
				continue
			case '\r':
				if i+2 < len(s) && s[i+2] == '\n' {
					i += 2
					continue
				}
			}
		}
		b.WriteByte(s[i])
	}
}

func unescapeANSIC(b *strings.Builder, s string) {
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'e', 'E':
			b.WriteByte(0x1b)
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte('\v')
		case '\\', '\'', '"', '?':
			b.WriteByte(s[i])
		case 'x':
			val, consumed := parseHexEscape(s[i+1:], 2)
			if consumed > 0 {
				b.WriteByte(byte(val))
				i += consumed
			} else {
				b.WriteString(`\x`)
			}
		case 'u':
			val, consumed := parseHexEscape(s[i+1:], 4)
			if consumed > 0 {
				b.WriteRune(rune(val))
				i += consumed
			} else {
				b.WriteString(`\u`)
			}
		case 'U':
			val, consumed := parseHexEscape(s[i+1:], 8)
			if consumed > 0 {
				b.WriteRune(rune(val))
				i += consumed
			} else {
				b.WriteString(`\U`)
			}
		case '0', '1', '2', '3', '4', '5', '6', '7':
			val := int(s[i] - '0')
			for digits := 1; digits < 3 && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '7'; digits++ {
				i++
				val = val*8 + int(s[i]-'0')
			}
			b.WriteByte(byte(val))
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
}

func parseHexEscape(s string, maxDigits int) (uint32, int) {
	var val uint32
	consumed := 0
	for consumed < maxDigits && consumed < len(s) {
		c := s[consumed]
		var digit uint32
		switch {
		case c >= '0' && c <= '9':
			digit = uint32(c - '0')
		case c >= 'a' && c <= 'f':
			digit = uint32(c-'a') + 10
		case c >= 'A' && c <= 'F':
			digit = uint32(c-'A') + 10
		default:
			return val, consumed
		}
		val = val*16 + digit
		consumed++
	}
	return val, consumed
}

// isRemotePRMutationCommand reports whether any command invocation in the
// parsed Bash AST invokes a non-read-only `gh pr`, `gh issue`, or `gh api`
// command. It fails closed on shell syntax errors or dynamic command words that
// cannot be resolved statically.
func isRemotePRMutationCommand(command string) bool {
	_, blocked := remotePRMutationReason(command)
	return blocked
}

// remotePRMutationReason reports whether any command invocation in the parsed
// Bash AST is blocked by the read-only allowlist for `gh pr`, `gh issue`, and
// `gh api`, returning a human-readable refusal reason naming the blocked
// subcommand, HTTP method, or GraphQL mutation.
func remotePRMutationReason(command string) (string, bool) {
	ast := extractShellCommands(command)
	if ast.parseErr != nil || ast.failClosedErr != nil {
		return "shell command could not be statically parsed for remote PR mutation check", true
	}
	for _, cmd := range ast.commands {
		if reason, blocked := clauseRemotePRMutationReason(cmd.tokens, cmd.dynamic); blocked {
			return reason, true
		}
	}
	return "", false
}

// ghPRReadOnlySubcommands and ghIssueReadOnlySubcommands are the explicit
// read-only allowlists for `gh pr` and `gh issue`. Any subcommand outside
// these sets is denied fail-closed.
var (
	ghPRReadOnlySubcommands = map[string]bool{
		"view":     true,
		"list":     true,
		"status":   true,
		"diff":     true,
		"checks":   true,
		"checkout": true,
	}
	ghIssueReadOnlySubcommands = map[string]bool{
		"view":   true,
		"list":   true,
		"status": true,
	}
)

// clauseInvokesRemotePRMutation reports whether one shell command invokes a
// non-read-only `gh pr`, `gh issue`, or `gh api` operation.
func clauseInvokesRemotePRMutation(tokens []string, dynamic []bool) bool {
	_, blocked := clauseRemotePRMutationReason(tokens, dynamic)
	return blocked
}

// clauseRemotePRMutationReason decides, fail-closed, whether one shell command
// violates the read-only allowlist for `gh pr`, `gh issue`, or `gh api`,
// returning a clear refusal reason when blocked. Any wrapper that
// unwrapCommandWrappers cannot read (non-empty wrapper name) is refused.
func clauseRemotePRMutationReason(tokens []string, dynamic []bool) (string, bool) {
	unwrapped, unwrappedDyn, failClosedWrapper := unwrapCommandWrappers(tokens, dynamic)
	if failClosedWrapper != "" {
		return fmt.Sprintf("wrapped shell command (unreadable or dynamic %s wrapper) could not be statically verified as read-only", failClosedWrapper), true
	}
	if len(unwrapped) == 0 {
		return "", false
	}
	if len(unwrappedDyn) == 0 || len(unwrappedDyn) != len(unwrapped) {
		return "shell command could not be statically verified as read-only", true
	}
	if unwrappedDyn[0] {
		return "dynamic command name cannot be verified against gh read-only allowlist", true
	}
	if commandBasename(unwrapped[0]) != "gh" {
		return "", false
	}
	i := 1
	// gh's repository selector may precede the command: `gh -R owner/repo api ...`.
	for i < len(unwrapped) && strings.HasPrefix(unwrapped[i], "-") {
		if unwrapped[i] == "--" {
			i++
			break
		}
		if (unwrapped[i] == "-R" || unwrapped[i] == "--repo") && i+1 < len(unwrapped) {
			i++
		}
		i++
	}
	if i >= len(unwrapped) {
		return "", false
	}
	if unwrappedDyn[i] {
		return "dynamic gh subcommand cannot be verified against read-only allowlist", true
	}
	switch unwrapped[i] {
	case "pr":
		i++
		for i < len(unwrapped) && strings.HasPrefix(unwrapped[i], "-") {
			if unwrapped[i] == "--" {
				i++
				break
			}
			if (unwrapped[i] == "-R" || unwrapped[i] == "--repo") && i+1 < len(unwrapped) {
				i++
			}
			i++
		}
		if i >= len(unwrapped) {
			return "", false
		}
		if unwrappedDyn[i] {
			return "dynamic gh pr subcommand cannot be verified against read-only allowlist", true
		}
		if !ghPRReadOnlySubcommands[unwrapped[i]] {
			return fmt.Sprintf("gh pr %s is not on the read-only allowlist (allowed: view, list, status, diff, checks, checkout)", unwrapped[i]), true
		}
		return "", false
	case "issue":
		i++
		for i < len(unwrapped) && strings.HasPrefix(unwrapped[i], "-") {
			if unwrapped[i] == "--" {
				i++
				break
			}
			if (unwrapped[i] == "-R" || unwrapped[i] == "--repo") && i+1 < len(unwrapped) {
				i++
			}
			i++
		}
		if i >= len(unwrapped) {
			return "", false
		}
		if unwrappedDyn[i] {
			return "dynamic gh issue subcommand cannot be verified against read-only allowlist", true
		}
		if !ghIssueReadOnlySubcommands[unwrapped[i]] {
			return fmt.Sprintf("gh issue %s is not on the read-only allowlist (allowed: view, list, status)", unwrapped[i]), true
		}
		return "", false
	case "api":
		if slices.Contains(unwrappedDyn[i+1:], true) {
			return "gh api command contains dynamic token that cannot be verified as read-only", true
		}
		return ghAPIMutationReason(unwrapped[i+1:])
	}
	return "", false
}

// ghAPIValueFlags are the `gh api` flags that consume a value.
var ghAPIValueFlags = map[string]bool{
	"-X": true, "--method": true, "-f": true, "-F": true, "--field": true,
	"--raw-field": true, "-H": true, "--header": true, "--input": true,
	"-q": true, "--jq": true, "-t": true, "--template": true, "--cache": true,
	"--hostname": true, "-p": true, "--preview": true,
}

// pullMergePath matches the REST pull-request merge endpoint, which is always
// refused regardless of HTTP method. graphqlMutationPattern matches any
// GraphQL `mutation` operation keyword.
var (
	pullMergePath          = lazyRegexp{expr: `(^|/)pulls/[^/]+/merge$`}
	graphqlMutationPattern = lazyRegexp{expr: `(?i)\bmutation\b`}
)

// ghAPIMutatesPullRequest decides, fail-closed, whether the arguments of a
// `gh api` call violate the read-only allowlist.
func ghAPIMutatesPullRequest(args []string) bool {
	_, blocked := ghAPIMutationReason(args)
	return blocked
}

// ghAPIMutationReason decides, fail-closed, whether the arguments of a
// `gh api` call violate the read-only allowlist: REST calls must use GET or
// HEAD with no body, and GraphQL calls must contain no `mutation` operation.
// Unreadable bodies (`--input`, `@file`), missing flag values, and unparseable
// URLs fail closed.
func ghAPIMutationReason(args []string) (string, bool) {
	var methods []string
	var endpoint string
	var hasBody, unreadable bool
	var queries []string
	afterDoubleDash := false

	recordFlag := func(name, value string) {
		switch name {
		case "-X", "--method":
			methods = append(methods, strings.ToUpper(strings.TrimSpace(value)))
		case "-f", "-F", "--field", "--raw-field":
			hasBody = true
			key, val, _ := strings.Cut(value, "=")
			if strings.EqualFold(strings.TrimSpace(key), "query") {
				queries = append(queries, val)
			}
			if strings.HasPrefix(val, "@") {
				unreadable = true
			}
		case "--input":
			hasBody, unreadable = true, true
		}
	}
	for j := 0; j < len(args); j++ {
		arg := args[j]
		if afterDoubleDash {
			if endpoint == "" {
				endpoint = arg
			}
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if endpoint == "" {
				endpoint = arg
			}
			continue
		}
		if strings.HasPrefix(arg, "--") {
			name, value, hasValue := arg, "", false
			if k, v, ok := strings.Cut(arg, "="); ok {
				name, value, hasValue = k, v, true
			}
			if ghAPIValueFlags[name] && !hasValue {
				if j+1 >= len(args) {
					return fmt.Sprintf("gh api flag %s is missing its value", name), true
				}
				j++
				value = args[j]
			}
			recordFlag(name, value)
			continue
		}
		// Parse bundled short flags left-to-right per spf13/pflag rules:
		// boolean short flags advance one rune; the first value-taking short
		// flag consumes the rest of the token (if non-empty) or the next arg.
		shorts := arg[1:]
		for k := 0; k < len(shorts); k++ {
			flag := "-" + shorts[k:k+1]
			if !ghAPIValueFlags[flag] {
				continue
			}
			var value string
			if k+1 < len(shorts) {
				value = shorts[k+1:]
			} else if j+1 < len(args) {
				j++
				value = args[j]
			} else {
				return fmt.Sprintf("gh api flag %s is missing its value", flag), true
			}
			recordFlag(flag, value)
			break
		}
	}

	method := "GET"
	if hasBody {
		method = "POST" // gh sends a request with fields or --input as POST
	}
	if len(methods) > 0 {
		method = methods[len(methods)-1]
	}

	isGraphQL := false
	normalizedEndpoint := ""
	if endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil {
			return fmt.Sprintf("gh api endpoint %q could not be parsed", endpoint), true
		}
		p := strings.Trim(path.Clean("/"+u.Path), "/")
		if u.Scheme == "" && u.Host == "" {
			if slash := strings.Index(p, "/"); slash >= 0 && strings.Contains(p[:slash], ".") {
				p = strings.Trim(p[slash:], "/")
			}
		}
		if len(p) >= len("api/v3/") && strings.EqualFold(p[:len("api/v3/")], "api/v3/") {
			p = p[len("api/v3/"):] // GitHub Enterprise REST prefix
		}
		normalizedEndpoint = p
		if strings.EqualFold(p, "api/graphql") || strings.EqualFold(p, "graphql") {
			isGraphQL = true
		}
	}

	if isGraphQL {
		if unreadable {
			return "gh api GraphQL request with unreadable body (--input or @file) is blocked", true
		}
		for _, m := range methods {
			if m != "GET" && m != "HEAD" && m != "POST" {
				return fmt.Sprintf("gh api GraphQL request with HTTP method %s is not allowed", m), true
			}
		}
		if method != "GET" && method != "HEAD" && method != "POST" {
			return fmt.Sprintf("gh api GraphQL request with HTTP method %s is not allowed", method), true
		}
		for _, q := range queries {
			if graphqlMutationPattern.get().MatchString(q) {
				return "gh api GraphQL mutation operation is not allowed (only read-only GraphQL queries are permitted)", true
			}
		}
		if (hasBody || method == "POST") && len(queries) == 0 {
			return "gh api GraphQL request without a static query field is blocked", true
		}
		return "", false
	}
	if unreadable {
		return "gh api REST request with unreadable body (--input or @file) is blocked", true
	}
	for _, m := range methods {
		if m != "GET" && m != "HEAD" {
			return fmt.Sprintf("gh api HTTP method %s is not allowed (only read-only GET and HEAD without a request body are permitted)", m), true
		}
	}
	if method != "GET" && method != "HEAD" {
		return fmt.Sprintf("gh api HTTP method %s is not allowed (only read-only GET and HEAD without a request body are permitted)", method), true
	}
	if hasBody {
		return fmt.Sprintf("gh api %s request with a request body is not allowed (only read-only GET and HEAD without a request body are permitted)", method), true
	}
	if pullMergePath.get().MatchString(normalizedEndpoint) {
		return "gh api pull request merge endpoint is not allowed", true
	}
	return "", false
}

func isEnvAssignment(token string) bool {
	eq := strings.IndexByte(token, '=')
	if eq <= 0 {
		return false
	}
	for idx := 0; idx < eq; idx++ {
		c := token[idx]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if idx == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func commandBasename(token string) string {
	idx := strings.LastIndexAny(token, `/\`)
	if idx >= 0 {
		token = token[idx+1:]
	}
	base := strings.ToLower(token)
	return strings.TrimSuffix(base, ".exe")
}

const (
	maxEnvSplitDepth    = 4
	maxNestedShellDepth = maxEnvSplitDepth
)

// splitEnvSplitString tokenizes an `env -S` / `--split-string` payload into
// simple words. It fails closed (returns ok=false) if the payload is empty,
// has unclosed quotes or trailing escapes, or contains shell metacharacters /
// variable expansions whose runtime expansion cannot be statically verified.
func splitEnvSplitString(payload string) ([]string, bool) {
	if strings.TrimSpace(payload) == "" {
		return nil, false
	}
	var out []string
	var cur strings.Builder
	var quote rune
	inToken := false
	runes := []rune(payload)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if quote == '\'' {
			if r == '\'' {
				quote = 0
				continue
			}
			cur.WriteRune(r)
			continue
		}
		if quote == '"' {
			if r == '"' {
				quote = 0
				continue
			}
			if r == '$' || r == '`' || r == '\\' {
				return nil, false
			}
			cur.WriteRune(r)
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
			inToken = true
		case ' ', '\t', '\r':
			if inToken {
				out = append(out, cur.String())
				cur.Reset()
				inToken = false
			}
		case '$', '`', '\\', ';', '&', '|', '\n':
			return nil, false
		default:
			cur.WriteRune(r)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	if inToken {
		out = append(out, cur.String())
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

var (
	timeoutLongValueFlags = map[string]bool{
		"--kill-after": true,
		"--signal":     true,
	}
	niceLongValueFlags = map[string]bool{
		"--adjustment": true,
	}
	ioniceLongValueFlags = map[string]bool{
		"--class":     true,
		"--classdata": true,
		"--pid":       true,
		"--pgid":      true,
		"--uid":       true,
	}
	stdbufLongValueFlags = map[string]bool{
		"--input":  true,
		"--output": true,
		"--error":  true,
	}
	timeLongValueFlags = map[string]bool{
		"--format": true,
		"--output": true,
	}
	xargsLongValueFlags = map[string]bool{
		"--arg-file":         true,
		"--delimiter":        true,
		"--max-lines":        true,
		"--max-args":         true,
		"--max-procs":        true,
		"--max-chars":        true,
		"--process-slot-var": true,
	}
)

// xargsFlagsFailClosed reports whether consumed xargs option tokens contain
// replacement flags (-I, -i, -J, --replace, --replace=*) or a value-taking
// option missing its operand, all of which must fail closed.
func xargsFlagsFailClosed(flags []string) bool {
	for i := 0; i < len(flags); i++ {
		arg := flags[i]
		if arg == "--" {
			return false
		}
		if strings.HasPrefix(arg, "--") {
			if arg == "--replace" || strings.HasPrefix(arg, "--replace=") {
				return true
			}
			if xargsLongValueFlags[arg] {
				if i+1 >= len(flags) {
					return true
				}
				i++
			}
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return false
		}
		short := arg[1:]
		for idx := 0; idx < len(short); idx++ {
			ch := short[idx]
			if ch == 'I' || ch == 'i' || ch == 'J' {
				return true
			}
			if strings.IndexByte("adELnPsRS", ch) >= 0 {
				if idx+1 == len(short) {
					if i+1 >= len(flags) {
						return true
					}
					i++
				}
				break
			}
		}
	}
	return false
}

// consumeRunnerFlags strips leading POSIX/GNU flags from work/dyn for a
// transparent command wrapper. shortValueFlags lists single-letter options that
// consume an operand (either attached like -s9 or as the next token like -s 9);
// longValueFlags lists "--name" options that consume the next token when not
// given with "=". Flag parsing stops at "--" (consuming it) or the first
// non-flag token. It returns failClosed=true if a flag or flag operand is
// dynamically expanded.
func consumeRunnerFlags(
	work []string,
	dyn []bool,
	shortValueFlags string,
	longValueFlags map[string]bool,
) ([]string, []bool, bool) {
	for len(work) > 0 {
		if dyn[0] {
			return nil, nil, true
		}
		arg := work[0]
		if arg == "--" {
			work = work[1:]
			dyn = dyn[1:]
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			break
		}
		if strings.HasPrefix(arg, "--") {
			if longValueFlags[arg] {
				if len(work) < 2 {
					return nil, nil, false
				}
				if dyn[1] {
					return nil, nil, true
				}
				work = work[2:]
				dyn = dyn[2:]
				continue
			}
			work = work[1:]
			dyn = dyn[1:]
			continue
		}
		short := arg[1:]
		consumed := false
		for idx := 0; idx < len(short); idx++ {
			if strings.IndexByte(shortValueFlags, short[idx]) >= 0 {
				if idx+1 < len(short) {
					work = work[1:]
					dyn = dyn[1:]
				} else if len(work) >= 2 {
					if dyn[1] {
						return nil, nil, true
					}
					work = work[2:]
					dyn = dyn[2:]
				} else {
					return nil, nil, false
				}
				consumed = true
				break
			}
		}
		if !consumed {
			work = work[1:]
			dyn = dyn[1:]
		}
	}
	return work, dyn, false
}

// unwrapCommandWrappers strips leading K=V environment assignments and
// normalized command wrappers (`env`, `command`, `builtin`, `exec`, `nohup`,
// `timeout`, `nice`, `ionice`, `stdbuf`, `time`, `setsid`, `xargs`), consuming
// their flags and positional operands (such as `timeout`'s duration) and
// stopping flag parsing at `--`.
//
// When `env -S` / `--split-string` is encountered, its payload is re-parsed
// and spliced into the token stream so wrapped commands are still inspected;
// unreadable, dynamic, or deeply nested wrapper payloads/flags return the
// failing wrapper name (non-empty) so callers fail closed with clear
// diagnostics.
func unwrapCommandWrappers(tokens []string, dynamic []bool) ([]string, []bool, string) {
	work := tokens
	dyn := dynamic
	if len(dyn) != len(work) {
		dyn = make([]bool, len(work))
	}
	splitDepth := 0
	for len(work) > 0 {
		t := work[0]
		if isEnvAssignment(t) {
			work = work[1:]
			dyn = dyn[1:]
			continue
		}
		if dyn[0] {
			return work, dyn, ""
		}
		switch commandBasename(t) {
		case "env":
			work = work[1:]
			dyn = dyn[1:]
			for len(work) > 0 {
				arg := work[0]
				if isEnvAssignment(arg) {
					work = work[1:]
					dyn = dyn[1:]
					continue
				}
				if dyn[0] {
					break
				}
				if arg == "--" {
					work = work[1:]
					dyn = dyn[1:]
					break
				}
				if arg == "-" {
					work = work[1:]
					dyn = dyn[1:]
					continue
				}
				if !strings.HasPrefix(arg, "-") {
					break
				}
				if strings.HasPrefix(arg, "--") {
					switch {
					case arg == "--unset" || arg == "--chdir" || arg == "--argv0":
						if len(work) < 2 {
							return nil, nil, ""
						}
						work = work[2:]
						dyn = dyn[2:]
					case arg == "--split-string":
						if len(work) < 2 || dyn[1] {
							return nil, nil, "env"
						}
						splitDepth++
						if splitDepth > maxEnvSplitDepth {
							return nil, nil, "env"
						}
						expanded, ok := splitEnvSplitString(work[1])
						if !ok {
							return nil, nil, "env"
						}
						work = append(expanded, work[2:]...)
						dyn = append(make([]bool, len(expanded)), dyn[2:]...)
					case strings.HasPrefix(arg, "--split-string="):
						splitDepth++
						if splitDepth > maxEnvSplitDepth {
							return nil, nil, "env"
						}
						expanded, ok := splitEnvSplitString(strings.TrimPrefix(arg, "--split-string="))
						if !ok {
							return nil, nil, "env"
						}
						work = append(expanded, work[1:]...)
						dyn = append(make([]bool, len(expanded)), dyn[1:]...)
					default:
						work = work[1:]
						dyn = dyn[1:]
					}
					continue
				}
				// Short flags (possibly bundled, e.g. -iu FOO or -iS "cmd args").
				short := arg[1:]
				consumed := false
				for idx := 0; idx < len(short); idx++ {
					switch short[idx] {
					case 'u', 'C', 'P', 'a':
						if idx+1 < len(short) {
							work = work[1:]
							dyn = dyn[1:]
						} else if len(work) >= 2 {
							work = work[2:]
							dyn = dyn[2:]
						} else {
							return nil, nil, ""
						}
						consumed = true
					case 'S':
						var payload string
						var rest []string
						var restDyn []bool
						if idx+1 < len(short) {
							payload = short[idx+1:]
							rest = work[1:]
							restDyn = dyn[1:]
						} else if len(work) >= 2 {
							if dyn[1] {
								return nil, nil, "env"
							}
							payload = work[1]
							rest = work[2:]
							restDyn = dyn[2:]
						} else {
							return nil, nil, "env"
						}
						splitDepth++
						if splitDepth > maxEnvSplitDepth {
							return nil, nil, "env"
						}
						expanded, ok := splitEnvSplitString(payload)
						if !ok {
							return nil, nil, "env"
						}
						work = append(expanded, rest...)
						dyn = append(make([]bool, len(expanded)), restDyn...)
						consumed = true
					}
					if consumed {
						break
					}
				}
				if !consumed {
					work = work[1:]
					dyn = dyn[1:]
				}
			}
			continue
		case "command", "builtin":
			work = work[1:]
			dyn = dyn[1:]
			for len(work) > 0 && !dyn[0] && strings.HasPrefix(work[0], "-") {
				if work[0] == "--" {
					work = work[1:]
					dyn = dyn[1:]
					break
				}
				work = work[1:]
				dyn = dyn[1:]
			}
			continue
		case "exec":
			work = work[1:]
			dyn = dyn[1:]
			for len(work) > 0 && !dyn[0] && strings.HasPrefix(work[0], "-") {
				arg := work[0]
				if arg == "--" {
					work = work[1:]
					dyn = dyn[1:]
					break
				}
				if strings.HasPrefix(arg, "--") {
					work = work[1:]
					dyn = dyn[1:]
					continue
				}
				short := arg[1:]
				consumed := false
				for idx := 0; idx < len(short); idx++ {
					if short[idx] == 'a' {
						if idx+1 < len(short) {
							work = work[1:]
							dyn = dyn[1:]
						} else if len(work) >= 2 {
							work = work[2:]
							dyn = dyn[2:]
						} else {
							return nil, nil, ""
						}
						consumed = true
						break
					}
				}
				if !consumed {
					work = work[1:]
					dyn = dyn[1:]
				}
			}
			continue
		case "nohup":
			work = work[1:]
			dyn = dyn[1:]
			var fc bool
			work, dyn, fc = consumeRunnerFlags(work, dyn, "", nil)
			if fc {
				return nil, nil, "nohup"
			}
			continue
		case "timeout":
			work = work[1:]
			dyn = dyn[1:]
			var fc bool
			work, dyn, fc = consumeRunnerFlags(work, dyn, "ks", timeoutLongValueFlags)
			if fc {
				return nil, nil, "timeout"
			}
			if len(work) == 0 {
				return nil, nil, ""
			}
			if dyn[0] {
				return nil, nil, "timeout"
			}
			// Consume the required DURATION positional operand.
			work = work[1:]
			dyn = dyn[1:]
			continue
		case "nice":
			work = work[1:]
			dyn = dyn[1:]
			var fc bool
			work, dyn, fc = consumeRunnerFlags(work, dyn, "n", niceLongValueFlags)
			if fc {
				return nil, nil, "nice"
			}
			continue
		case "ionice":
			work = work[1:]
			dyn = dyn[1:]
			var fc bool
			work, dyn, fc = consumeRunnerFlags(work, dyn, "cnpPu", ioniceLongValueFlags)
			if fc {
				return nil, nil, "ionice"
			}
			continue
		case "stdbuf":
			work = work[1:]
			dyn = dyn[1:]
			var fc bool
			work, dyn, fc = consumeRunnerFlags(work, dyn, "ioe", stdbufLongValueFlags)
			if fc {
				return nil, nil, "stdbuf"
			}
			continue
		case "time":
			work = work[1:]
			dyn = dyn[1:]
			var fc bool
			work, dyn, fc = consumeRunnerFlags(work, dyn, "fo", timeLongValueFlags)
			if fc {
				return nil, nil, "time"
			}
			continue
		case "setsid":
			work = work[1:]
			dyn = dyn[1:]
			var fc bool
			work, dyn, fc = consumeRunnerFlags(work, dyn, "", nil)
			if fc {
				return nil, nil, "setsid"
			}
			continue
		case "xargs":
			work = work[1:]
			dyn = dyn[1:]
			before := work
			var fc bool
			work, dyn, fc = consumeRunnerFlags(work, dyn, "adEIJLnPsRS", xargsLongValueFlags)
			if fc {
				return nil, nil, "xargs"
			}
			// Replacement flags (-I/-i/-J/--replace) splice stdin into arbitrary
			// argument positions, and a value flag missing its operand cannot be
			// read: both fail closed.
			consumed := before[:len(before)-len(work)]
			if xargsFlagsFailClosed(consumed) {
				return nil, nil, "xargs"
			}
			if len(work) == 0 {
				return nil, nil, ""
			}
			if dyn[0] {
				return nil, nil, "xargs"
			}
			// xargs appends stdin-supplied arguments to the wrapped command at runtime;
			// append a dynamic trailing marker so push/git/gh/sh guards fail closed
			// when runtime arguments could alter the subcommand or push flags.
			work = append(slices.Clone(work), "")
			dyn = append(slices.Clone(dyn), true)
			continue
		default:
			return work, dyn, ""
		}
	}
	return nil, nil, ""
}

// safeGitConfigKeys is the explicit allowlist of git `-c` / `--config-env`
// keys permitted on `git push` commands in strict mode. Keys are compared
// lowercased and trimmed; all other keys (including `alias.*`, `push.*`,
// `remote.*.push`, `core.sshCommand`, etc.) fail closed.
var safeGitConfigKeys = map[string]bool{
	"core.quotepath": true,
	"color.ui":       true,
	"color.diff":     true,
	"color.status":   true,
	"color.branch":   true,
}

// safeGitGlobalBoolFlags is the explicit allowlist of zero-argument git global
// options permitted before a subcommand in strict mode.
var safeGitGlobalBoolFlags = map[string]bool{
	"-p":                   true,
	"--paginate":           true,
	"-P":                   true,
	"--no-pager":           true,
	"--no-replace-objects": true,
	"--no-lazy-fetch":      true,
	"--no-optional-locks":  true,
	"--no-advice":          true,
	"--bare":               true,
	"--literal-pathspecs":  true,
	"--glob-pathspecs":     true,
	"--noglob-pathspecs":   true,
	"--icase-pathspecs":    true,
}

// safeGitGlobalValueFlags is the explicit allowlist of git global options that
// take an operand (either as `<flag> <val>` or `--<flag>=<val>`).
var safeGitGlobalValueFlags = map[string]bool{
	"-C":             true,
	"--git-dir":      true,
	"--work-tree":    true,
	"--namespace":    true,
	"--super-prefix": true,
	"--attr-source":  true,
}

// safeGitPushLongFlags is the explicit allowlist of long flags permitted on
// `git push`. Any other flag — including force/delete/tag/prune flags,
// unambiguous Git prefix abbreviations (e.g. `--force-with`, `--del`, `--fol`),
// or unknown future flags — fails closed.
var safeGitPushLongFlags = map[string]bool{
	"--set-upstream": true,
	"--porcelain":    true,
	"--dry-run":      true,
	"--verbose":      true,
	"--quiet":        true,
	"--progress":     true,
	"--no-progress":  true,
}

// isSafeGitPushFlag reports whether arg (which starts with "-" and is not "--")
// is in the explicit safe `git push` flag allowlist. Short flag bundles (such
// as `-uv`) are permitted only when every flag in the bundle is a safe
// zero-argument short flag (`u`, `n`, `v`, `q`).
func isSafeGitPushFlag(arg string) bool {
	if strings.HasPrefix(arg, "--") {
		return safeGitPushLongFlags[arg]
	}
	if len(arg) < 2 {
		return false
	}
	for _, r := range arg[1:] {
		switch r {
		case 'u', 'n', 'v', 'q':
		default:
			return false
		}
	}
	return true
}

func parseGitConfigKey(kv string) (string, bool) {
	key, _, _ := strings.Cut(kv, "=")
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "" {
		return "", false
	}
	return key, true
}

// isBlockedGitPushConfig reports whether an inline `-c` or `--config-env`
// key-value pair defines a git config key that can alias subcommands or mutate
// push behavior (`alias.*`, `push.*`, `remote.*.push`, `remote.*.pushurl`,
// `remote.*.mirror`, `url.*.pushInsteadOf`, `branch.*.pushRemote`).
func isBlockedGitPushConfig(kv string) bool {
	key, _, _ := strings.Cut(kv, "=")
	k := strings.ToLower(strings.TrimSpace(key))
	if strings.HasPrefix(k, "alias.") || strings.HasPrefix(k, "push.") {
		return true
	}
	section, rest, ok := strings.Cut(k, ".")
	if !ok {
		return false
	}
	lastDot := strings.LastIndexByte(rest, '.')
	if lastDot < 0 {
		return false
	}
	varName := rest[lastDot+1:]
	switch section {
	case "remote":
		return varName == "push" || varName == "pushurl" || varName == "mirror"
	case "url":
		return varName == "pushinsteadof"
	case "branch":
		return varName == "pushremote"
	default:
		return false
	}
}

// parseGitGlobalOptions skips git top-level options before the subcommand and
// returns the index of the subcommand token in tokens.
//
// In strict mode:
//   - alwaysErr is non-empty for conditions that can disguise the subcommand
//     itself or rewrite push behaviour for any subcommand: `alias.*` and the
//     push-mutating keys isBlockedGitPushConfig names, incomplete `-c` /
//     `--config-env` / two-token global flags, or any global flag outside the
//     explicit allowlist.
//   - pushConfigErr is non-empty when `-c` or `--config-env` specifies any
//     other key outside safeGitConfigKeys; callers enforce it whenever the
//     resolved subcommand is `push` (leaving non-push subcommands like `log`
//     or `diff` to their own gates).
func parseGitGlobalOptions(tokens []string, strict bool) (int, string, string) {
	i := 0
	pushConfigErr := ""
	checkConfig := func(flagName, raw string) string {
		if !strict {
			return ""
		}
		key, ok := parseGitConfigKey(raw)
		if !ok {
			return fmt.Sprintf("git push policy blocks incomplete git %s config flag", flagName)
		}
		if strings.HasPrefix(key, "alias.") {
			return fmt.Sprintf("git push policy blocks inline git alias %q", raw)
		}
		if isBlockedGitPushConfig(raw) {
			return fmt.Sprintf("git push policy blocks inline git config %q", raw)
		}
		if !safeGitConfigKeys[key] && pushConfigErr == "" {
			pushConfigErr = fmt.Sprintf("git push policy blocks unsupported git config key %q", key)
		}
		return ""
	}
	for i < len(tokens) {
		tok := tokens[i]
		if !strings.HasPrefix(tok, "-") {
			break
		}
		if tok == "--" {
			i++
			break
		}
		switch {
		case tok == "-c":
			if i+1 >= len(tokens) {
				if strict {
					return i, "git push policy blocks incomplete git -c config flag", ""
				}
				i++
				continue
			}
			if errStr := checkConfig("-c", tokens[i+1]); errStr != "" {
				return i, errStr, ""
			}
			i += 2
		case strings.HasPrefix(tok, "-c") && len(tok) > 2:
			if errStr := checkConfig("-c", tok[2:]); errStr != "" {
				return i, errStr, ""
			}
			i++
		case tok == "--config-env":
			if i+1 >= len(tokens) {
				if strict {
					return i, "git push policy blocks incomplete git --config-env flag", ""
				}
				i++
				continue
			}
			if errStr := checkConfig("--config-env", tokens[i+1]); errStr != "" {
				return i, errStr, ""
			}
			i += 2
		case strings.HasPrefix(tok, "--config-env="):
			val := strings.TrimPrefix(tok, "--config-env=")
			if errStr := checkConfig("--config-env", val); errStr != "" {
				return i, errStr, ""
			}
			i++
		case safeGitGlobalValueFlags[tok]:
			if i+1 >= len(tokens) {
				if strict {
					return i, fmt.Sprintf("git push policy blocks incomplete git global option %q", tok), ""
				}
				i++
				continue
			}
			i += 2
		case strings.HasPrefix(tok, "-C") && len(tok) > 2:
			i++
		case strings.HasPrefix(tok, "--") && strings.Contains(tok, "="):
			name, _, _ := strings.Cut(tok, "=")
			if safeGitGlobalValueFlags[name] {
				i++
				continue
			}
			if strict {
				return i, fmt.Sprintf("git push policy blocks unsupported git global option %q", tok), ""
			}
			i++
		case safeGitGlobalBoolFlags[tok]:
			i++
		default:
			if strict {
				return i, fmt.Sprintf("git push policy blocks unsupported git global option %q", tok), ""
			}
			i++
		}
	}
	return i, "", pushConfigErr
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
	// AllowedPushBranch, when set, pins all `git push` commands to
	// `refs/heads/<AllowedPushBranch>` without force flags, tag pushes,
	// deletions, or `--all`/`--mirror`, denying all other push targets and
	// remote PR merge/close commands as `policy.Hard`.
	AllowedPushBranch string `json:"allowed_push_branch,omitempty"`
	// HostArgv is the argv behind Command when the host built the command
	// itself and is about to run it, program first. Setting it says "this is
	// mine, not an agent's", and a host sets it for nothing else: not for a
	// line somebody typed, an agent's tool call, or words a caller supplied.
	//
	// It is read only after the ordinary rules have refused Command, and only
	// when it is word for word what Command says. It is then judged by
	// DevCouncil's closed table of host commands (policy.EvaluateHostCommand).
	// One that fits no shape changes nothing: the ordinary refusal stands. The
	// credential, restricted, forbidden and org rules apply to every path it
	// names, and enforce_allowlist, secret_gate and allowed_push_branch apply
	// as they do without it.
	HostArgv []string `json:"host_argv,omitempty"`
	// ApprovalTicket is an optional Ed25519-signed, single-use human approval
	// ticket authorizing a remote pull-request write (`gh pr create`,
	// `gh pr review`, `gh pr merge`, `gh pr close`, or mutating `gh api /pulls/...`).
	// Evaluated only after org policy bundles, SecretGate, AllowedPushBranch,
	// and force-push checks pass.
	ApprovalTicket *policy.ApprovalTicket `json:"approval_ticket,omitempty"`
	// PRHeadOID is the pull request's head commit as the host sees it now, a full
	// SHA. An approval ticket signs the head it was given for. `gh pr merge` pins
	// that head itself; no other `gh pr` command can, so for those this is what
	// the signed head is compared with, and a difference refuses the command.
	// Without it the signed head is not compared, and the allow says so.
	PRHeadOID string `json:"pr_head_oid,omitempty"`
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
func (s *Server) checkFile(p FileCheckParams) (policy.Decision, *Error) {
	if p.Root == "" {
		return policy.Decision{}, badRequest("policy.check.file requires a root; without one the outside-root rung cannot run")
	}
	if p.Path == "" {
		return policy.Decision{}, badRequest("policy.check.file requires a path")
	}

	op, err := parseOperation(p.Op)
	if err != nil {
		return policy.Decision{}, badRequest("%v", err)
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
// On cgo-enabled Unix builds, its gates use the linked Gusset matcher (and fail
// closed on engine errors or poisoned handles); on !cgo or Windows builds
// Matcher is nil and Go fnmatch decides every pattern question.
func (s *Server) evaluateHostWrite(
	root, path string,
	op dc.Operation,
	internal bool,
	scope *HostScope,
) policy.Decision {
	return s.judgeHostWrite(root, op, scope, func(gate policy.FileGate, task *dc.Task) policy.Decision {
		return gate.EvaluateFileChange(path, task, op, internal)
	})
}

// policyMatcher returns the pattern matcher for host policy gates. On
// cgo-enabled Unix builds this is the linked Gusset engine (draining its Rust
// log ring to diagnostics on error); on !cgo or Windows builds it is nil so
// policy gates ask Go fnmatch.
func (s *Server) policyMatcher() policy.Matcher {
	if s.matcher != nil {
		return s.matcher
	}
	return gussetcheck.MatcherWithLogWriter(s.diagnostics)
}

// judgeHostWrite asks judge about one write with the host's gate and scope, and
// settles the answer for a host with no task model.
func (s *Server) judgeHostWrite(
	root string,
	op dc.Operation,
	scope *HostScope,
	judge func(policy.FileGate, *dc.Task) policy.Decision,
) policy.Decision {
	task := scope.task(op)
	fileGate := policy.FileGate{
		Root:           root,
		Subsystems:     s.subsystemsFor(root),
		AllowNeighbors: s.allowNeighbors,
		// Mirrors policy.scope.allow_same_dir, exactly as the harness's own
		// gate resolves it. Deriving it from whether a scope was declared
		// would have hardcoded the rung ON for every host that sends one —
		// widening what a task authorises, on a plane whose whole purpose is
		// to report scope faithfully, without any operator asking for it.
		AllowSameDir:        s.allowSameDir,
		HardRules:           s.hardRules,
		OrgForbiddenChanges: s.activeOrgForbiddenChanges(),
		Matcher:             s.policyMatcher(),
	}
	d := judge(fileGate, task)
	s.recordDegraded(d.Degraded)
	if task != nil {
		// The host declared a task model, so the demotion's own justification —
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

// subsystemLoadBudget bounds how long an inline policy.check.file waits for an
// uncached code_graph.json load before degrading honestly to nil. A variable so
// tests can shorten it.
var subsystemLoadBudget = 250 * time.Millisecond

// loadCodeGraph loads a code_graph.json artifact. A variable so tests can
// inject a slow loader without depending on filesystem latency.
var loadCodeGraph = repomap.LoadIfPresent

type subsystemLoad struct {
	path    string
	size    int64
	modTime time.Time
	done    chan struct{}
	graph   *repomap.Map
}

// subsystemCache caches loaded *repomap.Map artifacts per repository root keyed
// by file path, size and mtime so policy.check.file evaluates neighbor scope
// without re-parsing code_graph.json on every write check.
type subsystemCache struct {
	mu       sync.Mutex
	entries  map[string]cachedSubsystemEntry
	inFlight map[string]*subsystemLoad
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
	size := info.Size()
	modTime := info.ModTime()

	c.mu.Lock()
	if prev, ok := c.entries[canon]; ok && prev.path == graphPath && prev.size == size && prev.modTime.Equal(modTime) {
		g := prev.graph
		c.mu.Unlock()
		if g == nil {
			return nil
		}
		return g
	}
	flight := c.inFlight[canon]
	if flight == nil || flight.path != graphPath || flight.size != size || !flight.modTime.Equal(modTime) {
		if c.inFlight == nil {
			c.inFlight = make(map[string]*subsystemLoad)
		}
		flight = &subsystemLoad{
			path:    graphPath,
			size:    size,
			modTime: modTime,
			done:    make(chan struct{}),
		}
		c.inFlight[canon] = flight
		loader := loadCodeGraph
		go func(f *subsystemLoad) {
			m, err := loader(f.path)
			c.mu.Lock()
			if err == nil && m != nil {
				f.graph = m
				if c.entries == nil {
					c.entries = make(map[string]cachedSubsystemEntry)
				}
				// Keep the cache bounded for long-lived multi-repo sidecars.
				if len(c.entries) >= maxWarmDevmapPoolEntries {
					clear(c.entries)
				}
				if c.inFlight[canon] == f {
					c.entries[canon] = cachedSubsystemEntry{
						path:    f.path,
						size:    f.size,
						modTime: f.modTime,
						graph:   m,
					}
				}
			}
			if c.inFlight[canon] == f {
				delete(c.inFlight, canon)
			}
			close(f.done)
			c.mu.Unlock()
		}(flight)
	}
	c.mu.Unlock()

	budget := subsystemLoadBudget
	if budget <= 0 {
		select {
		case <-flight.done:
			if flight.graph == nil {
				return nil
			}
			return flight.graph
		default:
			return nil
		}
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-flight.done:
		if flight.graph == nil {
			return nil
		}
		return flight.graph
	case <-timer.C:
		return nil
	}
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

// CheckCommand evaluates one command through the policy.check.command gate.
// In-process hosts (such as Jarvis) call this method so host-plane script
// execution shares the exact Bash AST, redirect, secret-gate, and host-argv
// rules exposed on the NDJSON serve wire.
func (s *Server) CheckCommand(p CommandCheckParams) (policy.Decision, *Error) {
	return s.checkCommand(context.Background(), p)
}

// checkCommand evaluates one command: by the ordinary rules, and then, for a
// command the host built itself that they refuse only for its form, by the
// table of host commands.
func (s *Server) checkCommand(ctx context.Context, p CommandCheckParams) (policy.Decision, *Error) {
	d, err := s.checkCommandLine(ctx, p)
	if err != nil || len(p.HostArgv) == 0 || !d.Blocked() || !policy.HostCommandMayWaive(d.Rule) {
		return d, err
	}
	if host, shape := s.checkHostCommand(p); shape != "" {
		return host, nil
	}
	return d, nil
}

// checkHostCommand judges p.HostArgv by the table of host commands. shape is
// empty when it is not one, and the decision is then not an answer.
//
// The checks checkCommandLine makes besides the ladder are made again here
// rather than inferred from the refusal that led here: that refusal is only the
// first one the line met.
func (s *Server) checkHostCommand(p CommandCheckParams) (d policy.Decision, shape string) {
	if p.Root == "" {
		return policy.Decision{}, ""
	}
	cmdGate := policy.CommandGate{HardRules: s.hardRules, Root: p.Root, Matcher: s.policyMatcher()}
	judge := func(path policy.HostPath) policy.Decision {
		if path.Role == policy.HostPathWrite {
			return s.judgeHostWrite(p.Root, path.Op, p.Scope, func(gate policy.FileGate, task *dc.Task) policy.Decision {
				return gate.EvaluateHostPath(path, task)
			})
		}
		verdict := policy.FileGate{
			Root:                p.Root,
			Subsystems:          s.subsystemsFor(p.Root),
			HardRules:           s.hardRules,
			OrgForbiddenChanges: s.activeOrgForbiddenChanges(),
			Matcher:             s.policyMatcher(),
		}.EvaluateHostPath(path, p.Scope.task(path.Op))
		s.recordDegraded(verdict.Degraded)
		return verdict
	}
	// A bundle with commands of its own has the line judged twice, and the
	// answer about a path is the same both times.
	type asked struct {
		path string
		op   dc.Operation
		role policy.HostPathRole
	}
	judged := map[asked]policy.Decision{}
	judgeOnce := func(path policy.HostPath) policy.Decision {
		key := asked{path.Path, path.Op, path.Role}
		d, found := judged[key]
		if !found {
			d = judge(path)
			judged[key] = d
		}
		return d
	}
	if bundleTask := s.bundleTask(); bundleTask != nil {
		if d, shape = cmdGate.EvaluateHostCommand(p.Command, p.HostArgv, bundleTask, judgeOnce); shape == "" || d.Blocked() {
			return d, shape
		}
	}
	scope, id := s.commandScope(p)
	d, shape = cmdGate.EvaluateHostCommand(p.Command, p.HostArgv, scope, judgeOnce)
	if shape == "" {
		return d, ""
	}
	s.recordDegraded(d.Degraded)
	if refusal, blocked := commandPreconditionRefusal(p, id); blocked {
		return refusal, shape
	}
	// Only the allowlist refusal is the posture's to relax, and only where it
	// relaxes it for any other command. The rule stays on the decision, and the
	// reason it was relaxed names it a host action.
	if d.Blocked() && d.Rule == policy.RuleCommandNotAllowed && !p.EnforceAllowlist && s.posture == PostureHost {
		d.Action = policy.Allow
		d.Demoted = "host action: " + shape
	}
	return d, shape
}

// bundleTask is the active org policy bundle's allowed_commands as a task, or
// nil when no active bundle lists any.
func (s *Server) bundleTask() *dc.Task {
	bundle := s.getActiveBundle()
	if bundle == nil || len(bundle.Spec.AllowedCommands) == 0 {
		return nil
	}
	return &dc.Task{
		ID:              "bundle:" + strings.TrimSpace(bundle.Spec.ID),
		Title:           "org policy bundle " + bundle.Spec.Name,
		AllowedCommands: bundle.Spec.AllowedCommands,
	}
}

// commandScope is the task a command is judged under, and its id.
//
// Under PostureDevCouncil a missing scope means no task lease, so the task is
// nil and the ladder denies non-bootstrap commands with RuleCommandNoLease —
// matching policy.check.file's RuleNoTask behavior. Under PostureHost, the
// host's declared scope is carried as a synthesised task so hosts without a
// DevCouncil task model can still supply allowlists or opt into
// enforce_allowlist without hitting RuleCommandNoLease.
func (s *Server) commandScope(p CommandCheckParams) (*dc.Task, string) {
	switch {
	case p.Scope != nil:
		id := p.Scope.TaskID
		if id == "" {
			id = hostScopeID
		}
		return &dc.Task{
			ID:              id,
			Title:           "embedding host scope",
			AllowedCommands: append(append([]string(nil), p.AllowedCommands...), p.Scope.AllowedCommands...),
		}, id
	case s.posture != PostureDevCouncil:
		return &dc.Task{
			ID:              hostScopeID,
			Title:           "embedding host scope",
			AllowedCommands: p.AllowedCommands,
		}, hostScopeID
	}
	return nil, ""
}

// commandPreconditionRefusal is what the request itself rules out before any
// ladder reads the line: a secret scan that did not come back clean, and a push
// a branch-pinned lane may not make.
func commandPreconditionRefusal(p CommandCheckParams, id string) (policy.Decision, bool) {
	if p.SecretGate != nil {
		if refusal, blocked := secretGateRefusal(p.Command, id, p.SecretGate); blocked {
			return refusal, true
		}
	}
	if strings.TrimSpace(p.AllowedPushBranch) != "" {
		if refusal, blocked := branchPinnedPushRefusal(p.Command, p.AllowedPushBranch, id); blocked {
			return refusal, true
		}
		// Autonomous PR/issue mutations are permanently blocked in branch-pinned auto-fix lanes.
		if reason, blocked := remotePRMutationReason(p.Command); blocked {
			return policy.Decision{
				Action:   policy.Deny,
				Rule:     policy.RuleCommandNotAllowed,
				Severity: policy.Hard,
				Reason:   reason,
				Target:   p.Command,
				TaskID:   id,
			}, true
		}
	}
	return policy.Decision{}, false
}

// approvalLedgerLockWait bounds the wait for another server's use of the ledger,
// which is one read and one small write.
var approvalLedgerLockWait = 5 * time.Second

// consumeApprovalTicket checks the ticket against the command and records it as
// used. Several servers can share one ledger file, and the ledger serialises
// only its own process, so the read, the check and the write happen under a
// lock beside the file. A ledger that cannot be locked accepts nothing.
func (s *Server) consumeApprovalTicket(ctx context.Context, p CommandCheckParams) error {
	if s.ticketLedgerPath != "" {
		if err := os.MkdirAll(filepath.Dir(s.ticketLedgerPath), 0o700); err != nil {
			return fmt.Errorf("lock the approval nonce ledger: %w", err)
		}
		ctx, cancel := context.WithTimeout(ctx, approvalLedgerLockWait)
		defer cancel()
		unlock, err := filelock.Lock(ctx, s.ticketLedgerPath+".lock")
		if err != nil {
			return fmt.Errorf("lock the approval nonce ledger: %w", err)
		}
		defer unlock()
	}
	return s.ticketVerifier.VerifyAndConsumeForCommand(p.ApprovalTicket, p.Command, p.PRHeadOID)
}

// signedHeadUnchecked reports whether a command that a ticket allowed carries a
// signed head nobody compared. The verifier lets through only a plain
// `gh pr <verb>`, a merge only with its head pinned, and a create signs no head.
func signedHeadUnchecked(p CommandCheckParams) bool {
	words := strings.Fields(p.Command)
	return strings.TrimSpace(p.PRHeadOID) == "" && len(words) > 2 && words[2] != "merge" && words[2] != "create"
}

// checkCommandLine evaluates one command line by the ordinary rules.
func (s *Server) checkCommandLine(ctx context.Context, p CommandCheckParams) (policy.Decision, *Error) {
	// Root is optional on the wire; empty keeps the fail-closed behaviour in
	// which no absolute path is treated as this tree's own dev CLI.
	cmdGate := policy.CommandGate{HardRules: s.hardRules, Root: p.Root, Matcher: s.policyMatcher()}

	// If an org policy bundle with allowed_commands is active for this session,
	// enforce it fail-closed before any host allowlist or posture demotion so a
	// caller cannot widen org policy by omitting enforce_allowlist or passing
	// extra allowed_commands.
	if bundleTask := s.bundleTask(); bundleTask != nil {
		bd := cmdGate.EvaluateCommand(p.Command, bundleTask)
		if bd.Blocked() {
			return bd, nil
		}
	}

	scope, id := s.commandScope(p)
	if refusal, blocked := commandPreconditionRefusal(p, id); blocked {
		return refusal, nil
	}
	if s.hardRules {
		if refusal, blocked := forcePushRefusal(p.Command, id); blocked {
			return refusal, nil
		}
	}
	d := cmdGate.EvaluateCommand(p.Command, scope)
	s.recordDegraded(d.Degraded)

	// Non-read-only `gh pr`, `gh issue`, and `gh api` commands that DevCouncil's
	// command.remote_pr_mutation did not read, and that are not allowlisted,
	// are upgraded to policy.Hard with an explicit refusal reason so
	// Posture.demote never relaxes them.
	prMutationDenied := d.Action == policy.Deny && d.Rule == policy.RuleCommandRemotePrMutation
	if d.Action == policy.Deny && d.Rule == policy.RuleCommandNotAllowed {
		if reason, blocked := remotePRMutationReason(p.Command); blocked {
			d.Severity = policy.Hard
			d.Reason = reason
			prMutationDenied = true
		}
	}

	// Evaluate a signed single-use human approval ticket only after org policy
	// bundles, SecretGate, AllowedPushBranch, and force-push checks have all
	// passed, and only when the refusal is a remote PR write denial.
	if prMutationDenied && p.ApprovalTicket != nil {
		if s.ticketVerifier == nil {
			d.Reason = d.Reason + " (approval ticket rejected: no trusted approval public keys configured)"
		} else if err := s.consumeApprovalTicket(ctx, p); err != nil {
			d.Reason = fmt.Sprintf("%s (approval ticket rejected: %v)", d.Reason, err)
		} else {
			d = policy.Decision{
				Action:   policy.Allow,
				Rule:     policy.RuleNone,
				Severity: policy.None,
				Reason:   fmt.Sprintf("authorized by signed human approval ticket %s (key %s)", p.ApprovalTicket.TicketID, p.ApprovalTicket.KeyID),
				Target:   p.Command,
				TaskID:   id,
			}
			// gh can pin a head only for a merge, and this check asks no network,
			// so for the rest it is compared only when the host said what it is.
			// Say so, rather than let the allow read as if it had been.
			if signedHeadUnchecked(p) {
				d.Reason += "; the signed head commit was not compared with the pull request's current head"
			}
		}
	}

	// The files this command line redirects into are judged before the
	// demotion below, for the same reason the harness gate judges them before
	// its own: a refusal that is about to be relaxed must not carry an
	// unexamined write through with it. Under PostureHost every Soft denial is
	// demoted, so without this a host asking about `nope > .env` would be told
	// "allowed" — the allowlist refusal demoted, the write to .env never
	// looked at.
	// An empty command has nothing to run and nothing to grant; it is Hard, so
	// it never reaches this demotion. Stated here because it is the one command
	// outcome a host might expect to be demoted and must not be.
	if !p.EnforceAllowlist {
		d = s.posture.demoteWithCommand(d, p.Command, "serve.posture=host: allowlist not enforced (enforce_allowlist=false)")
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
	orgForbidden := s.activeOrgForbiddenChanges()
	refusal, err := gate.EvaluateRedirectsOpsInRootWithOptions(p.Command, p.Root, id,
		gate.RedirectOptions{
			ScopeBound:     p.Scope != nil,
			OrgPolicyBound: len(orgForbidden) > 0,
		},
		func(target string, op dc.Operation) (policy.Decision, error) {
			if p.Root == "" {
				return policy.Decision{}, errCommandRootMissing
			}
			return s.evaluateHostWrite(p.Root, target, op, false, p.Scope), nil
		},
		func(siblingRoot, target string, op dc.Operation) (policy.Decision, error) {
			d := policy.FileGate{
				Root:                siblingRoot,
				Subsystems:          s.subsystemsFor(siblingRoot),
				HardRules:           s.hardRules,
				OrgForbiddenChanges: orgForbidden,
				Matcher:             s.policyMatcher(),
			}.EvaluateFileChange(target, nil, op, false)
			s.recordDegraded(d.Degraded)
			if d.Blocked() && d.Severity == policy.Hard {
				return d, nil
			}
			return policy.Decision{
				Action: policy.Allow,
				Reason: "Sibling worktree write passed hard rules.",
				Target: target,
			}, nil
		})
	if err != nil {
		if unreadable {
			// The line was already refused; a redirect that could not be judged
			// (no root) leaves it refused as before, without the marker that
			// would vouch for redirects nobody looked at.
			return d, nil
		}
		return policy.Decision{}, badRequest("%v", err)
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

// branchPinnedPushRefusal evaluates every shell clause (and command
// substitution) in command against allowedBranch. When any clause invokes
// `git push`, it is allowed ONLY if it pushes strictly to
// `refs/heads/<allowedBranch>` with no force flags, tag pushes, deletions, or
// `--all`/`--mirror`. Every violation is denied as `policy.Hard`.
func branchPinnedPushRefusal(command, allowedBranch, taskID string) (policy.Decision, bool) {
	branch := strings.TrimSpace(allowedBranch)
	if branch == "" || strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "refs/") ||
		strings.Contains(branch, "..") || strings.ContainsAny(branch, " \t\r\n\x00~^:?*[\\") {
		return policy.Decision{
			Action:   policy.Deny,
			Rule:     RuleBranchPinnedPush,
			Severity: policy.Hard,
			Reason:   fmt.Sprintf("invalid allowed_push_branch %q; failing closed", allowedBranch),
			Target:   command,
			TaskID:   taskID,
		}, true
	}
	if reason, blocked := checkBranchPinnedPushRecursive(command, branch); blocked {
		return policy.Decision{
			Action:   policy.Deny,
			Rule:     RuleBranchPinnedPush,
			Severity: policy.Hard,
			Reason:   reason,
			Target:   command,
			TaskID:   taskID,
		}, true
	}
	return policy.Decision{}, false
}

func checkBranchPinnedPushRecursive(command, allowedBranch string) (string, bool) {
	ast := extractShellCommands(command)
	if ast.parseErr != nil {
		return fmt.Sprintf("branch-pinned push policy blocks command with shell syntax error: %v", ast.parseErr), true
	}
	if ast.failClosedErr != nil {
		return fmt.Sprintf("branch-pinned push policy blocks unreadable nested shell: %v", ast.failClosedErr), true
	}
	for _, cmd := range ast.commands {
		if reason, blocked := checkClauseBranchPinnedPush(cmd.tokens, cmd.dynamic, cmd.brace, allowedBranch); blocked {
			return reason, true
		}
	}
	return "", false
}

// isForcePushCommand reports whether any command invocation in the parsed Bash
// AST invokes a normalized `git` force push (or fails closed on syntax errors
// / dynamic command invocations).
func isForcePushCommand(command string) bool {
	_, blocked := checkForcePushRecursive(command)
	return blocked
}

// forcePushRefusal evaluates every command invocation in the parsed Bash AST
// for a normalized `git` (including `git.exe` / case variants) force push,
// returning a Hard `policy.RuleCommandForcePush` denial when matched.
func forcePushRefusal(command, taskID string) (policy.Decision, bool) {
	if reason, blocked := checkForcePushRecursive(command); blocked {
		return policy.Decision{
			Action:   policy.Deny,
			Rule:     policy.RuleCommandForcePush,
			Severity: policy.Hard,
			Reason:   reason,
			Target:   command,
			TaskID:   taskID,
		}, true
	}
	return policy.Decision{}, false
}

func checkForcePushRecursive(command string) (string, bool) {
	ast := extractShellCommands(command)
	if ast.parseErr != nil {
		return fmt.Sprintf("Force pushes are not allowed (shell syntax error: %v).", ast.parseErr), true
	}
	if ast.failClosedErr != nil {
		return fmt.Sprintf("Force pushes are not allowed (unreadable nested shell: %v).", ast.failClosedErr), true
	}
	for _, cmd := range ast.commands {
		if reason, blocked := clauseInvokesForcePush(cmd.tokens, cmd.dynamic, cmd.brace); blocked {
			return reason, true
		}
	}
	return "", false
}

// braceAlignedSuffix returns the brace-origin flags for unwrapped, the token
// slice unwrapCommandWrappers produced from tokens. Wrapper stripping removes
// a prefix and an `env -S` payload is split and spliced in front of the
// tokens that followed it, so the tail of unwrapped is the tail of tokens:
// flags are copied right to left while the two agree. Tokens before that
// point in unwrapped came from a split payload string, which brace expansion
// never touched. When a brace-expanded token sits in the part of tokens that
// did not carry over (a wrapper argument such as `env FOO={a,b}`), which
// tokens it fed cannot be told apart, so every flag is set and the caller
// refuses.
func braceAlignedSuffix(tokens []string, brace []bool, unwrapped []string) []bool {
	out := make([]bool, len(unwrapped))
	if len(brace) != len(tokens) {
		for i := range out {
			out[i] = true
		}
		return out
	}
	i, j := len(tokens)-1, len(unwrapped)-1
	for ; i >= 0 && j >= 0 && tokens[i] == unwrapped[j]; i, j = i-1, j-1 {
		out[j] = brace[i]
	}
	if slices.Contains(brace[:i+1], true) {
		for k := range out {
			out[k] = true
		}
	}
	return out
}

func clauseInvokesForcePush(tokens []string, dynamic, brace []bool) (string, bool) {
	if len(tokens) == 0 {
		return "", false
	}
	unwrapped, unwrappedDyn, failClosedWrapper := unwrapCommandWrappers(tokens, dynamic)
	if failClosedWrapper != "" {
		return fmt.Sprintf("force-push policy blocks unreadable or dynamic %s command wrapper payload", failClosedWrapper), true
	}
	if len(unwrapped) == 0 {
		return "", false
	}
	unwrappedBrace := braceAlignedSuffix(tokens, brace, unwrapped)
	if unwrappedDyn[0] {
		return "Force pushes are not allowed (dynamic command invocation).", true
	}
	if commandBasename(unwrapped[0]) != "git" {
		return "", false
	}
	// Expansion is exact, so a braced command word that did not resolve to git
	// runs something else; one that did is git spelled indirectly.
	if unwrappedBrace[0] {
		return "Force pushes are not allowed (dynamic command invocation).", true
	}
	subIdx, alwaysErr, pushConfigErr := parseGitGlobalOptions(unwrapped[1:], true)
	if alwaysErr != "" {
		return alwaysErr, true
	}
	i := 1 + subIdx
	if slices.Contains(unwrappedDyn[1:min(i+1, len(unwrappedDyn))], true) ||
		slices.Contains(unwrappedBrace[1:min(i+1, len(unwrappedBrace))], true) {
		return "Force pushes are not allowed (dynamic git options or subcommand).", true
	}
	if i >= len(unwrapped) || unwrapped[i] != "push" {
		return "", false
	}
	if pushConfigErr != "" {
		return pushConfigErr, true
	}
	if slices.Contains(unwrappedDyn[i+1:], true) {
		return "Force pushes are not allowed (dynamic git push argument).", true
	}
	pushArgs := unwrapped[i+1:]

	afterDoubleDash := false
	for j := 0; j < len(pushArgs); j++ {
		arg := pushArgs[j]
		if !afterDoubleDash && arg == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(arg, "-") {
			if !isSafeGitPushFlag(arg) {
				return fmt.Sprintf("Force pushes are not allowed (unsupported git push flag %q).", arg), true
			}
			continue
		}
		if strings.HasPrefix(arg, "+") {
			return "Force pushes are not allowed (force refspec +).", true
		}
	}
	return "", false
}

func checkClauseBranchPinnedPush(tokens []string, dynamic, brace []bool, allowedBranch string) (string, bool) {
	if len(tokens) == 0 {
		return "", false
	}
	unwrapped, unwrappedDyn, failClosedWrapper := unwrapCommandWrappers(tokens, dynamic)
	if failClosedWrapper != "" {
		return fmt.Sprintf("branch-pinned push policy blocks unreadable or dynamic %s command wrapper payload", failClosedWrapper), true
	}
	if len(unwrapped) == 0 {
		return "", false
	}
	unwrappedBrace := braceAlignedSuffix(tokens, brace, unwrapped)
	if unwrappedDyn[0] {
		return "branch-pinned push policy blocks dynamic command invocation", true
	}
	if commandBasename(unwrapped[0]) != "git" {
		return "", false
	}
	if unwrappedBrace[0] {
		return "branch-pinned push policy blocks dynamic command invocation", true
	}

	subIdx, alwaysErr, pushConfigErr := parseGitGlobalOptions(unwrapped[1:], true)
	if alwaysErr != "" {
		return alwaysErr, true
	}
	i := 1 + subIdx
	if slices.Contains(unwrappedDyn[1:min(i+1, len(unwrappedDyn))], true) ||
		slices.Contains(unwrappedBrace[1:min(i+1, len(unwrappedBrace))], true) {
		return "branch-pinned push policy blocks dynamic git options or subcommand", true
	}
	if i >= len(unwrapped) || unwrapped[i] != "push" {
		return "", false
	}
	if pushConfigErr != "" {
		return pushConfigErr, true
	}
	if slices.Contains(unwrappedDyn[i+1:], true) {
		return "branch-pinned push policy blocks dynamic git push arguments", true
	}
	pushArgs := unwrapped[i+1:]

	var positionals []string
	afterDoubleDash := false
	for j := 0; j < len(pushArgs); j++ {
		arg := pushArgs[j]
		if !afterDoubleDash && arg == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(arg, "-") {
			if !isSafeGitPushFlag(arg) {
				return fmt.Sprintf("branch-pinned push policy blocks unsupported git push flag %q", arg), true
			}
			continue
		}
		positionals = append(positionals, arg)
	}

	// Must explicitly specify `<remote> <refspec>` (exactly 1 refspec).
	if len(positionals) != 2 {
		return fmt.Sprintf("branch-pinned push requires explicit remote and single refspec refs/heads/%s", allowedBranch), true
	}
	refspec := positionals[1]
	if strings.HasPrefix(refspec, "+") {
		return "branch-pinned push policy blocks force refspecs (+)", true
	}
	if strings.HasPrefix(refspec, ":") || strings.Contains(refspec, "*") {
		return "branch-pinned push policy blocks deletion or wildcard refspecs", true
	}

	targetRef := "refs/heads/" + allowedBranch
	if refspec == targetRef || refspec == "HEAD:"+targetRef || refspec == allowedBranch+":"+targetRef {
		return "", false
	}
	return fmt.Sprintf("branch-pinned push policy only permits pushing to %s (got %q)", targetRef, refspec), true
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
	maxPolicyBundleBytes        = 128 * 1024
	maxPolicyBundleItemsPerList = 128
	maxPolicyBundleItemLen      = 512
	policyBundleSigningPrefix   = "gitpulse-policy-bundle/v1\x00"
)

// PolicyBundleSpec is the execution-policy rule set carried inside a signed
// org policy bundle (matching Waylode's PolicyBundleSpec).
type PolicyBundleSpec struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Version          string   `json:"version"`
	AllowedCommands  []string `json:"allowed_commands,omitempty"`
	ForbiddenChanges []string `json:"forbidden_changes,omitempty"`
	SampleCommands   []string `json:"sample_commands,omitempty"`
	SamplePaths      []string `json:"sample_paths,omitempty"`
}

// CompositePolicyBundlePayload is the unified Primary/Labs envelope payload
// carrying execution_policy alongside optional relay_policy.
type CompositePolicyBundlePayload struct {
	ExecutionPolicy *PolicyBundleSpec `json:"execution_policy"`
	RelayPolicy     json.RawMessage   `json:"relay_policy,omitempty"`
}

// PolicyBundleVerifyAndApplyParams is the wire request for
// `policy.bundle.verify_and_apply`.
//
// Manvi remains stateless across restarts: the Tauri host retains anti-rollback
// persistence in `policy-bundle-state.json` and supplies its pinned Ed25519
// verifying key and signed bundle on startup or bundle refresh.
type PolicyBundleVerifyAndApplyParams struct {
	SpaceID            string `json:"space_id"`
	Version            int64  `json:"version"`
	SignerDeviceID     string `json:"signer_device_id,omitempty"`
	PinnedPublicKeyB64 string `json:"pinned_public_key_b64"`
	SignatureB64       string `json:"signature_b64"`
	SHA256             string `json:"sha256,omitempty"`
	// BundleJSON is the JSON manifest (either PolicyBundleSpec or
	// CompositePolicyBundlePayload) whose execution_policy rules will be
	// enforced in memory for this session.
	BundleJSON string `json:"bundle_json"`
	// SignedPayload is optional. When the host decrypted an E2EE envelope whose
	// outer ciphertext JSON was signed by the org key, the host passes that
	// outer wire JSON here so Manvi verifies SHA-256 and Ed25519 over the exact
	// signed bytes. When empty, BundleJSON itself is the signed payload.
	SignedPayload string `json:"signed_payload,omitempty"`
}

// PolicyBundleSummary reports read-only metadata for the org policy bundle
// currently active in memory for this serve session.
type PolicyBundleSummary struct {
	SpaceID               string `json:"space_id"`
	Version               int64  `json:"version"`
	BundleID              string `json:"bundle_id"`
	BundleName            string `json:"bundle_name"`
	BundleVersion         string `json:"bundle_version"`
	SignerDeviceID        string `json:"signer_device_id,omitempty"`
	SHA256                string `json:"sha256"`
	AllowedCommandsCount  int    `json:"allowed_commands_count"`
	ForbiddenChangesCount int    `json:"forbidden_changes_count"`
}

// PolicyBundleApplyResult confirms an org policy bundle was verified and
// activated in memory for this serve session.
type PolicyBundleApplyResult struct {
	Applied               bool   `json:"applied"`
	SpaceID               string `json:"space_id"`
	Version               int64  `json:"version"`
	BundleID              string `json:"bundle_id"`
	BundleName            string `json:"bundle_name"`
	BundleVersion         string `json:"bundle_version"`
	SignerDeviceID        string `json:"signer_device_id,omitempty"`
	SHA256                string `json:"sha256"`
	AllowedCommandsCount  int    `json:"allowed_commands_count"`
	ForbiddenChangesCount int    `json:"forbidden_changes_count"`
}

type appliedPolicyBundle struct {
	SpaceID        string
	Version        int64
	SignerDeviceID string
	SHA256         string
	Spec           PolicyBundleSpec
}

func (s *Server) getActiveBundle() *appliedPolicyBundle {
	s.bundleMu.RLock()
	b := s.activeBundle
	s.bundleMu.RUnlock()
	return b
}

func (s *Server) clearActiveBundle() {
	s.bundleMu.Lock()
	s.activeBundle = nil
	s.bundleMu.Unlock()
}

func (s *Server) activeBundleSummary() *PolicyBundleSummary {
	b := s.getActiveBundle()
	if b == nil {
		return nil
	}
	return &PolicyBundleSummary{
		SpaceID:               b.SpaceID,
		Version:               b.Version,
		BundleID:              b.Spec.ID,
		BundleName:            b.Spec.Name,
		BundleVersion:         b.Spec.Version,
		SignerDeviceID:        b.SignerDeviceID,
		SHA256:                b.SHA256,
		AllowedCommandsCount:  len(b.Spec.AllowedCommands),
		ForbiddenChangesCount: len(b.Spec.ForbiddenChanges),
	}
}

func (s *Server) activeOrgForbiddenChanges() []string {
	bundle := s.getActiveBundle()
	if bundle == nil || len(bundle.Spec.ForbiddenChanges) == 0 {
		return nil
	}
	return append([]string(nil), bundle.Spec.ForbiddenChanges...)
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func validatePolicyBundleSpec(spec *PolicyBundleSpec) error {
	if spec == nil {
		return errors.New("policy bundle spec is missing")
	}
	for _, check := range []struct {
		field  string
		val    string
		maxLen int
	}{
		{"id", spec.ID, 80},
		{"name", spec.Name, 120},
		{"version", spec.Version, 40},
	} {
		trimmed := strings.TrimSpace(check.val)
		if trimmed == "" || len(trimmed) > check.maxLen || hasControlChar(trimmed) {
			return fmt.Errorf("policy bundle %s is invalid", check.field)
		}
	}
	for _, list := range []struct {
		field string
		items []string
	}{
		{"allowed_commands", spec.AllowedCommands},
		{"forbidden_changes", spec.ForbiddenChanges},
		{"sample_commands", spec.SampleCommands},
		{"sample_paths", spec.SamplePaths},
	} {
		if len(list.items) > maxPolicyBundleItemsPerList {
			return fmt.Errorf("policy bundle %s exceeds maximum length (%d)", list.field, maxPolicyBundleItemsPerList)
		}
		for _, item := range list.items {
			if len(item) > maxPolicyBundleItemLen || hasControlChar(item) {
				return fmt.Errorf("policy bundle %s contains an invalid entry", list.field)
			}
		}
	}
	return nil
}

func parsePolicyBundleSpecJSON(raw string) (PolicyBundleSpec, error) {
	rawJSON := json.RawMessage(raw)
	var composite CompositePolicyBundlePayload
	if err := decodeWireParams(rawJSON, &composite); err != nil {
		return PolicyBundleSpec{}, fmt.Errorf("malformed policy bundle JSON: %w", err)
	}
	if composite.ExecutionPolicy != nil {
		if err := validatePolicyBundleSpec(composite.ExecutionPolicy); err != nil {
			return PolicyBundleSpec{}, err
		}
		return *composite.ExecutionPolicy, nil
	}
	var spec PolicyBundleSpec
	if err := decodeWireParams(rawJSON, &spec); err != nil {
		return PolicyBundleSpec{}, fmt.Errorf("malformed policy bundle JSON: %w", err)
	}
	if err := validatePolicyBundleSpec(&spec); err != nil {
		return PolicyBundleSpec{}, err
	}
	return spec, nil
}

// verifyAndApplyBundle verifies an org-signed policy bundle against the
// host-supplied pinned Ed25519 key and activates its rules in memory for this
// session. Any validation or cryptographic failure fails closed without
// mutating any previously applied bundle.
func (s *Server) verifyAndApplyBundle(p PolicyBundleVerifyAndApplyParams) (PolicyBundleApplyResult, *Error) {
	spaceID := strings.TrimSpace(p.SpaceID)
	if spaceID == "" || hasControlChar(spaceID) {
		return PolicyBundleApplyResult{}, badRequest("policy.bundle.verify_and_apply requires a valid space_id")
	}
	if p.Version <= 0 {
		return PolicyBundleApplyResult{}, badRequest("policy.bundle.verify_and_apply requires a positive version")
	}
	if p.BundleJSON == "" || len(p.BundleJSON) > maxPolicyBundleBytes {
		return PolicyBundleApplyResult{}, badRequest("policy.bundle.verify_and_apply bundle_json is empty or exceeds %d bytes", maxPolicyBundleBytes)
	}
	if len(p.SignedPayload) > maxPolicyBundleBytes {
		return PolicyBundleApplyResult{}, badRequest("policy.bundle.verify_and_apply signed_payload exceeds %d bytes", maxPolicyBundleBytes)
	}

	pubBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(p.PinnedPublicKeyB64))
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return PolicyBundleApplyResult{}, badRequest("policy.bundle.verify_and_apply pinned_public_key_b64 must decode to a 32-byte Ed25519 public key")
	}
	sigBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(p.SignatureB64))
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return PolicyBundleApplyResult{}, &Error{
			Code:    ErrSignatureInvalid,
			Message: "policy bundle signature_b64 must decode to a 64-byte Ed25519 signature",
		}
	}

	payload := p.SignedPayload
	if payload == "" {
		payload = p.BundleJSON
	}
	sum := sha256.Sum256([]byte(payload))
	computedSHA := hex.EncodeToString(sum[:])
	if wantSHA := strings.TrimSpace(p.SHA256); wantSHA != "" && !strings.EqualFold(wantSHA, computedSHA) {
		return PolicyBundleApplyResult{}, &Error{
			Code:    ErrSignatureInvalid,
			Message: "policy bundle SHA-256 digest does not match signed payload",
		}
	}

	signingMsg := fmt.Sprintf("%s%s\x00%d\x00%s", policyBundleSigningPrefix, spaceID, p.Version, computedSHA)
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), []byte(signingMsg), sigBytes) {
		return PolicyBundleApplyResult{}, &Error{
			Code:    ErrSignatureInvalid,
			Message: "policy bundle Ed25519 signature verification failed",
		}
	}

	spec, err := parsePolicyBundleSpecJSON(p.BundleJSON)
	if err != nil {
		return PolicyBundleApplyResult{}, badRequest("policy.bundle.verify_and_apply: %v", err)
	}

	applied := &appliedPolicyBundle{
		SpaceID:        spaceID,
		Version:        p.Version,
		SignerDeviceID: strings.TrimSpace(p.SignerDeviceID),
		SHA256:         computedSHA,
		Spec:           spec,
	}
	s.bundleMu.Lock()
	s.activeBundle = applied
	s.bundleMu.Unlock()

	return PolicyBundleApplyResult{
		Applied:               true,
		SpaceID:               applied.SpaceID,
		Version:               applied.Version,
		BundleID:              spec.ID,
		BundleName:            spec.Name,
		BundleVersion:         spec.Version,
		SignerDeviceID:        applied.SignerDeviceID,
		SHA256:                computedSHA,
		AllowedCommandsCount:  len(spec.AllowedCommands),
		ForbiddenChangesCount: len(spec.ForbiddenChanges),
	}, nil
}
