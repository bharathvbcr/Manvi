package cmdclassify

import (
	"cmp"
	"path"
	"regexp"
	"strings"
	"sync"
)

// Class is the workload resource class for Forge offload and Mac local leases.
type Class string

const (
	ClassHeavy Class = "heavy"
	ClassLight Class = "light"
	ClassGPU   Class = "gpu"
)

// Route is the routing decision for a command or phase.
type Route string

const (
	RouteForge Route = "forge"
	RouteLocal Route = "local"
	RouteSplit Route = "split"
)

// Result is the structured whole-command classification result.
type Result struct {
	Eligible       bool
	HardLocalBlock bool
	DefaultClass   Class
	Reason         string
}

// Phase describes one executable segment of a split routing plan.
type Phase struct {
	Command        string `json:"command"`
	Route          Route  `json:"route"` // "forge" or "local"
	Class          Class  `json:"class,omitempty"`
	HardLocalBlock bool   `json:"hard_local_block,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Operator       string `json:"operator,omitempty"` // "" for first phase, "&&" or ";" for subsequent phases
}

// Plan is the full routing and phase-splitting plan for a command.
type Plan struct {
	Route          Route   `json:"route"` // "forge", "local", or "split"
	Class          Class   `json:"class,omitempty"`
	HardLocalBlock bool    `json:"hard_local_block,omitempty"`
	Reason         string  `json:"reason,omitempty"`
	Phases         []Phase `json:"phases,omitempty"`
}

// secretVarRe matches secret environment variable references across any token.
var secretVarRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)\b(VERTEX_|GOOGLE_APPLICATION_CREDENTIALS|ANTHROPIC_API_KEY|OPENAI_API_KEY|GEMINI_API_KEY|AWS_SECRET|AWS_ACCESS_KEY|GH_TOKEN|GITHUB_TOKEN|FIREBASE_TOKEN|STRIPE_)\w*`)
})

// localOnlyTools are macOS-only or credential-bound executables that must never
// run on Forge. Checked only against each statement's executable token.
var localOnlyTools = map[string]struct{}{
	"gcloud":       {},
	"firebase":     {},
	"security":     {},
	"osascript":    {},
	"xcodebuild":   {},
	"xcrun":        {},
	"pbcopy":       {},
	"pbpaste":      {},
	"launchctl":    {},
	"defaults":     {},
	"brew":         {},
	"codesign":     {},
	"notarytool":   {},
	"sandbox-exec": {},
	"open":         {},
}

// mutatingGitSubcommands are git operations that mutate repository state or
// remotes and must stay local.
var mutatingGitSubcommands = map[string]struct{}{
	"commit":      {},
	"push":        {},
	"reset":       {},
	"checkout":    {},
	"rebase":      {},
	"merge":       {},
	"cherry-pick": {},
	"tag":         {},
	"pull":        {},
	"fetch":       {},
	"stash":       {},
	"switch":      {},
	"restore":     {},
	"clean":       {},
	"revert":      {},
	"am":          {},
	"apply":       {},
}

// statefulBuiltins mutate shell state shared across subsequent statements in a
// compound chain, or end the shell, preventing safe phase splitting across
// Forge and Mac.
var statefulBuiltins = map[string]struct{}{
	"cd":       {},
	"export":   {},
	"unset":    {},
	"pushd":    {},
	"popd":     {},
	"alias":    {},
	"source":   {},
	".":        {},
	"set":      {},
	"shopt":    {},
	"setopt":   {},
	"unsetopt": {},
	"trap":     {},
	"exec":     {},
	"exit":     {},
	"return":   {},
	"umask":    {},
	"ulimit":   {},
	"read":     {},
	"mapfile":  {},
	"declare":  {},
	"typeset":  {},
	"local":    {},
	"readonly": {},
	"let":      {},
	"shift":    {},
	"wait":     {},
	"hash":     {},
	"enable":   {},
}

// compoundKeywords open, continue or close a compound statement, which must not
// be cut into phases.
var compoundKeywords = map[string]struct{}{
	"if": {}, "then": {}, "elif": {}, "else": {}, "fi": {},
	"for": {}, "while": {}, "until": {}, "select": {}, "do": {}, "done": {},
	"case": {}, "esac": {}, "function": {}, "coproc": {},
}

// systemDirRe matches installed programs, which are not build output.
var systemDirRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^/(usr|bin|opt|sbin|System)/`) })

// shellStateRe matches the parameters a fresh shell would not have: the last
// exit code, background PID and last argument.
var shellStateRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\$(\{?[?!]|\{?_\b)`) })

// buildDirRe matches a word that names a build directory, whose contents are on
// the machine that built them.
var buildDirRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(^|[=/])(target|bin|build|dist|out)(/|$)`) })

// gpuTools are GPU workload executables on the offload allowlist.
var gpuTools = map[string]struct{}{
	"nvcc":       {},
	"torchrun":   {},
	"accelerate": {},
	"deepspeed":  {},
}

// heavyTextRe and goBuildOrTestRe find heavy commands anywhere in the text. The
// shared classifier gives no class to a command it does not parse, such as
// `(cd x && cargo build) || exit 1`.
var (
	heavyTextRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`\bcargo\s+(build|test)\b|(^|[\s;&|(/])verify\.sh(\s|$|[;&|)])|\bci[-_:]local\b`)
	})
	goBuildOrTestRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`\bgo\s+(build|test)\b`)
	})
)

// MacLeaseClass selects ClassHeavy for full builds, tests, GPU workloads, and
// unparsed heavy-command text patterns, and ClassLight for narrow or quick
// commands on the shared Mac lease broker. It returns ClassHeavy when either
// Split or the fallback text patterns match: an undersized lease overloads the
// Mac, whereas an oversized one only waits.
func MacLeaseClass(shell string, argv []string) Class {
	switch Split(shell, argv).Class {
	case ClassHeavy, ClassGPU:
		return ClassHeavy
	}
	text := shell
	if strings.TrimSpace(text) == "" && len(argv) > 0 {
		text = strings.Join(argv, " ")
	}
	if heavyTextRe().MatchString(text) {
		return ClassHeavy
	}
	if goBuildOrTestRe().MatchString(text) && (strings.Contains(text, "./...") || strings.Contains(text, "-race")) {
		return ClassHeavy
	}
	return ClassLight
}

// Classify decides whether a command is eligible as a single unit for automatic
// offload to Forge, whether it carries a hard local-only block that must never
// be overridden by `--class` or `--force`, and its default workload class.
func Classify(shellCmd string, argv []string) Result {
	plan := Split(shellCmd, argv)
	return Result{
		Eligible:       plan.Route == RouteForge,
		HardLocalBlock: plan.HardLocalBlock,
		DefaultClass:   plan.Class,
		Reason:         plan.Reason,
	}
}

// Split tokenizes a command and produces a routing and phase-splitting plan.
// Mixed chains separated by top-level `&&` or `;` without stateful transitions
// are divided into ordered Forge and Local phases.
func Split(shellCmd string, argv []string) Plan {
	trimmed := strings.TrimSpace(shellCmd)
	if trimmed == "" && len(argv) == 0 {
		return Plan{Route: RouteLocal, Reason: "empty command"}
	}

	// Argv-only execution is a single execve without shell chain operators.
	if trimmed == "" {
		tokens := make([]Token, 0, len(argv))
		for _, a := range argv {
			tokens = append(tokens, Token{Kind: TokenWord, Raw: a, Value: a})
		}
		st := classifyStatement(Statement{
			Raw:    strings.Join(argv, " "),
			Tokens: tokens,
		})
		return singleStatementPlan(st)
	}

	stmts, err := TokenizeStatements(trimmed)
	if err != nil {
		return Plan{
			Route:          RouteLocal,
			HardLocalBlock: true,
			Reason:         "unsupported shell syntax: " + err.Error(),
		}
	}
	if len(stmts) == 0 {
		return Plan{Route: RouteLocal, Reason: "empty command"}
	}

	if len(stmts) == 1 {
		st := classifyStatement(stmts[0])
		return singleStatementPlan(st)
	}

	classified := make([]stmtClassification, len(stmts))
	anyStateful := false
	anyHardBlock := false
	anyEligible := false
	anyUnsupported := false
	anyWrites := false
	firstWriteReason := ""
	firstHardReason := ""
	firstEligibleReason := ""
	maxClass := Class("")

	for i, s := range stmts {
		c := classifyStatement(s)
		classified[i] = c
		if c.stateful {
			anyStateful = true
		}
		if c.unsupported {
			anyUnsupported = true
		}
		if c.writes && !anyWrites {
			anyWrites, firstWriteReason = true, c.reason
		}
		if c.hardLocalBlock {
			anyHardBlock = true
			if firstHardReason == "" {
				firstHardReason = c.reason
			}
		}
		if c.eligible {
			anyEligible = true
			if firstEligibleReason == "" {
				firstEligibleReason = c.reason
			}
		}
		maxClass = heavierClass(maxClass, c.defaultClass)
	}

	if anyUnsupported {
		return Plan{
			Route:          RouteLocal,
			Class:          maxClass,
			HardLocalBlock: true,
			Reason:         firstHardReason,
		}
	}

	// Stateful transitions (cd, export, unset, bare VAR=val) cannot be split
	// across Forge and Mac. If no statement has a hard local block and at least
	// one is offload-eligible (e.g. `cd manvi && go test ./devcouncil`), the
	// entire chain may still run on Forge as a single unit; otherwise fail closed
	// to local.
	if anyStateful {
		if anyWrites && !anyHardBlock {
			return Plan{Route: RouteLocal, Class: maxClass, Reason: firstWriteReason}
		}
		if !anyHardBlock && anyEligible {
			return Plan{
				Route:  RouteForge,
				Class:  maxClass,
				Reason: firstEligibleReason,
			}
		}
		reason := "stateful compound command cannot be split across forge and local"
		if firstHardReason != "" {
			reason = reason + " (" + firstHardReason + ")"
		}
		return Plan{
			Route:          RouteLocal,
			Class:          maxClass,
			HardLocalBlock: anyHardBlock || anyEligible,
			Reason:         reason,
		}
	}

	// Non-stateful compound chain.
	if !anyEligible {
		reason := "command is not on the heavy build/test allowlist"
		if firstHardReason != "" {
			reason = firstHardReason
		}
		return Plan{
			Route:          RouteLocal,
			Class:          maxClass,
			HardLocalBlock: anyHardBlock,
			Reason:         reason,
		}
	}

	allEligible := true
	for _, c := range classified {
		if !c.eligible {
			allEligible = false
			break
		}
	}
	if allEligible {
		return Plan{
			Route:  RouteForge,
			Class:  maxClass,
			Reason: firstEligibleReason,
		}
	}

	// Forge sees only the git snapshot and sends no files back, so there is at most
	// one handoff: allowlisted statements first, on Forge, then the rest here.
	if !eligiblePrefix(classified) {
		if !anyHardBlock && !anyWrites && classified[len(classified)-1].eligible {
			// Setup steps and the test that needs them (`npm ci && cargo test`).
			return Plan{Route: RouteForge, Class: maxClass, Reason: firstEligibleReason}
		}
		reason := firstHardReason
		if reason == "" {
			reason = cmp.Or(firstWriteReason, "a local step comes before the heavy command, which would not see its files on forge")
		}
		return Plan{Route: RouteLocal, Class: maxClass, HardLocalBlock: anyHardBlock, Reason: reason}
	}
	if reason := unsplittable(classified); reason != "" {
		return Plan{
			Route:          RouteLocal,
			Class:          maxClass,
			HardLocalBlock: anyHardBlock,
			Reason:         reason,
		}
	}

	// Mixed chain: some statements are Forge-eligible and others must run locally.
	// Coalesce adjacent statements with the same route into phases.
	var phases []Phase
	for _, c := range classified {
		r := RouteLocal
		if c.eligible {
			r = RouteForge
		}
		if len(phases) > 0 && phases[len(phases)-1].Route == r {
			prev := &phases[len(phases)-1]
			sep := c.sepBefore
			if sep == "" {
				sep = ";"
			}
			if sep == ";" {
				prev.Command = prev.Command + "; " + c.raw
			} else {
				prev.Command = prev.Command + " " + sep + " " + c.raw
			}
			prev.Class = heavierClass(prev.Class, c.defaultClass)
			prev.HardLocalBlock = prev.HardLocalBlock || c.hardLocalBlock
			continue
		}
		phases = append(phases, Phase{
			Command:        c.raw,
			Route:          r,
			Class:          c.defaultClass,
			HardLocalBlock: c.hardLocalBlock,
			Reason:         c.reason,
			Operator:       c.sepBefore,
		})
	}

	forgeClass := Class("")
	for _, p := range phases {
		if p.Route == RouteForge {
			forgeClass = heavierClass(forgeClass, p.Class)
		}
	}

	return Plan{
		Route:          RouteSplit,
		Class:          forgeClass,
		HardLocalBlock: anyHardBlock,
		Reason:         "mixed compound command split into forge and local phases",
		Phases:         phases,
	}
}

// eligiblePrefix reports whether every eligible statement comes before every
// other one.
func eligiblePrefix(stmts []stmtClassification) bool {
	for i, c := range stmts {
		if c.eligible && i > 0 && !stmts[i-1].eligible {
			return false
		}
	}
	return true
}

// unsplittable says why a chain with an eligible prefix must run as one unit, or
// "" if phases in separate shells do the same as the chain.
func unsplittable(stmts []stmtClassification) string {
	for i, c := range stmts {
		if i > 1 && c.sepBefore != stmts[1].sepBefore {
			// `a && b; c` runs c even when a fails: phases cannot express that.
			return "command mixes && and ; and cannot be split across forge and local"
		}
		if !c.eligible && c.buildDir {
			return "a later local step uses a build directory, so the build must run locally"
		}
	}
	return ""
}

func singleStatementPlan(st stmtClassification) Plan {
	if st.eligible {
		return Plan{
			Route:  RouteForge,
			Class:  st.defaultClass,
			Reason: st.reason,
		}
	}
	return Plan{
		Route:          RouteLocal,
		Class:          st.defaultClass,
		HardLocalBlock: st.hardLocalBlock,
		Reason:         st.reason,
	}
}

type stmtClassification struct {
	raw            string
	sepBefore      string
	eligible       bool
	hardLocalBlock bool
	unsupported    bool
	stateful       bool
	writes         bool // needs this machine: its result is a file here, or forge lacks what it uses
	buildDir       bool // names a build directory
	defaultClass   Class
	reason         string
}

func classifyStatement(stmt Statement) stmtClassification {
	out := stmtClassification{
		raw:       stmt.Raw,
		sepBefore: stmt.SepBefore,
	}

	for _, tok := range stmt.Tokens {
		out.stateful = out.stateful || shellStateRe().MatchString(tok.Raw)
		out.buildDir = out.buildDir || (tok.Kind == TokenWord && !systemDirRe().MatchString(tok.Value) && buildDirRe().MatchString(tok.Value))
	}

	// 1. Inspect every token for secret environment variable references.
	for _, tok := range stmt.Tokens {
		if m := secretVarRe().FindString(tok.Raw); m != "" {
			out.hardLocalBlock = true
			out.reason = "local-only tool or secret reference (" + strings.TrimSpace(m) + ")"
			break
		}
		if m := secretVarRe().FindString(tok.Value); m != "" {
			out.hardLocalBlock = true
			out.reason = "local-only tool or secret reference (" + strings.TrimSpace(m) + ")"
			break
		}
	}

	// 2. Inspect unquoted redirect operators and extract command word tokens
	// (skipping redirect targets so they are not mistaken for command args).
	var words []Token
	hasLocalRedirect := false
	piped := false // past the first pipe there are only read-only filters
	for i := 0; i < len(stmt.Tokens); i++ {
		tok := stmt.Tokens[i]
		if tok.Kind == TokenOp {
			piped = piped || tok.Value == "|"
			if isOutputRedirectOp(tok.Value) {
				if i+1 >= len(stmt.Tokens) || stmt.Tokens[i+1].Kind != TokenWord {
					hasLocalRedirect = true
					continue
				}
				target := stmt.Tokens[i+1]
				i++ // consume redirect target
				if !isBenignOutputRedirect(tok.Value, target.Value) {
					hasLocalRedirect = true
				}
				continue
			}
			if isInputRedirectOp(tok.Value) {
				if i+1 < len(stmt.Tokens) && stmt.Tokens[i+1].Kind == TokenWord {
					i++ // consume input redirect target
				}
				continue
			}
			continue
		}
		if !piped {
			words = append(words, tok)
		}
	}

	// 3. Parse leading environment variable assignments (KEY=VALUE) and wrappers.
	envNames := make([]string, 0, 2)
	cmdIdx := 0
	for cmdIdx < len(words) {
		if name, ok := parseEnvAssignment(words[cmdIdx]); ok {
			envNames = append(envNames, name)
			cmdIdx++
			continue
		}
		break
	}

	// Bare variable assignment(s) without an executable (e.g. `FOO=bar`).
	if cmdIdx >= len(words) {
		if len(envNames) > 0 {
			out.stateful = true
		}
		if hasLocalRedirect && !out.hardLocalBlock {
			out.hardLocalBlock = true
			out.reason = "command redirects output to a local file"
		}
		if out.reason == "" {
			out.reason = "command is not on the heavy build/test allowlist"
		}
		return out
	}

	// Unwrap leading `env`, `command`, `time`, `timeout`, `nice` prefixes to reach
	// the actual executable.
	cmdIdx, envNames = unwrapCommandPrefixes(words, cmdIdx, envNames)
	if cmdIdx >= len(words) {
		if out.reason == "" {
			out.reason = "command is not on the heavy build/test allowlist"
		}
		return out
	}

	execTok := words[cmdIdx]
	execBase := path.Base(execTok.Value)
	args := words[cmdIdx+1:]

	// 4. Check unsupported `eval` executable.
	if execBase == "eval" {
		out.hardLocalBlock = true
		out.unsupported = true
		out.reason = "unsupported shell construct (eval)"
		return out
	}

	if _, ok := compoundKeywords[execTok.Value]; ok && !execTok.Quoted {
		out.hardLocalBlock = true
		out.unsupported = true
		out.reason = "unsupported shell construct (" + execTok.Value + ")"
		return out
	}

	// 5. Check stateful builtins (`cd`, `export`, `unset`, ...).
	if _, ok := statefulBuiltins[execBase]; ok {
		out.stateful = true
	}

	// 6. Compute workload class (even if hardLocalBlock is set, so local Mac
	// lease sizing still knows whether the workload is heavy or light).
	matchedName, matchedClass := matchAllowlist(execBase, args, envNames)
	out.defaultClass = matchedClass

	// 7. Check hard local-only blocks: secrets (already checked), macOS-only
	// executable token, mutating git subcommand token, local file redirects.
	if out.hardLocalBlock {
		return out
	}
	if _, isLocalTool := localOnlyTools[execBase]; isLocalTool {
		out.hardLocalBlock = true
		out.reason = "local-only tool or secret reference (" + execBase + ")"
		return out
	}
	if execBase == "git" {
		if sub, mutating := mutatingGitSubcommand(args); mutating {
			out.hardLocalBlock = true
			out.reason = "local-only tool or secret reference (git " + sub + ")"
			return out
		}
	}
	if tool := mentionedLocalTool(stmt.Tokens); tool != "" {
		out.hardLocalBlock = true
		out.reason = "local-only tool or secret reference (" + tool + ")"
		return out
	}
	if hasLocalRedirect {
		out.hardLocalBlock = true
		out.reason = "command redirects output to a local file"
		return out
	}
	if script, ok := shellScript(execBase, args); ok {
		inner := Split(script, nil)
		out.hardLocalBlock = inner.HardLocalBlock
		out.eligible = inner.Route == RouteForge
		out.defaultClass = inner.Class
		out.reason = inner.Reason
		return out
	}
	if what := writesResult(execBase, args); what != "" {
		out.writes = true
		out.reason = what + " writes its result to a file, which would stay on forge"
		return out
	}
	if missing := missingOnForge(execBase, stmt.Tokens); missing != "" {
		out.writes = true
		out.reason = missing + " is not available on forge"
		return out
	}

	// 8. Final allowlist decision.
	if matchedName != "" {
		out.eligible = true
		out.reason = "matched allowlisted heavy command: " + matchedName
		return out
	}

	out.reason = "command is not on the heavy build/test allowlist"
	return out
}

// shellScript returns the script of `sh -c SCRIPT` and `bash -lc SCRIPT`.
func shellScript(execBase string, args []Token) (string, bool) {
	if execBase != "sh" && execBase != "bash" && execBase != "zsh" {
		return "", false
	}
	for i := 0; i < len(args); i++ {
		v := args[i].Value
		if !strings.HasPrefix(v, "-") && !strings.HasPrefix(v, "+") {
			break
		}
		if v == "-o" || v == "+o" || v == "-O" || v == "+O" {
			i++ // takes an option name
			continue
		}
		if !strings.HasPrefix(v, "--") && strings.Contains(v, "c") && i+1 < len(args) {
			return args[i+1].Value, true
		}
	}
	return "", false
}

// credentialToolRe matches the tools that use the Mac's cloud credentials as part
// of any name, such as firebase-tools@15 or scripts/ops/firebase-secrets.mjs.
var credentialToolRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\b(gcloud|firebase)\b`) })

// mentionedLocalTool finds a local-only tool or a mutating git command named as a
// whole word anywhere in the statement: behind a wrapper, in a script passed to
// a shell, in a flag (`-exec "xcrun x"`) or in a variable (`CC="xcrun clang"`).
// A path inside the repository (`./internal/security/...`) is no tool.
func mentionedLocalTool(toks []Token) string {
	var words []Token
	for _, t := range toks {
		if t.Kind != TokenWord {
			continue
		}
		if m := credentialToolRe().FindString(t.Value); m != "" {
			return m
		}
		for _, w := range strings.FieldsFunc(t.Value, func(r rune) bool { return strings.ContainsRune(" \t\r\n;&|()<>{}`'\"=$,", r) }) {
			words = append(words, Token{Kind: TokenWord, Raw: w, Value: w})
		}
	}
	for i, w := range words {
		name := w.Value
		if strings.HasPrefix(name, "/") {
			name = path.Base(name)
		}
		if _, ok := localOnlyTools[name]; ok {
			return name
		}
		if name == "git" {
			if sub, ok := mutatingGitSubcommand(words[i+1:]); ok {
				return "git " + sub
			}
		}
	}
	return ""
}

// macPathRe matches paths that exist only on the Mac.
var macPathRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(^|[=:,\s"'])(~/|/(Users|Applications|Library|Volumes|private|opt/homebrew)/)`)
})

// missingOnForge names what the statement needs and a forge job does not have: a
// Python environment (there is no python or pytest there, and the repository's
// virtual environment is not in the snapshot) or a path on the Mac. Such a run
// would fail there whatever the code does.
func missingOnForge(execBase string, toks []Token) string {
	switch execBase {
	case "pytest", "python", "python3", "torchrun", "accelerate", "deepspeed":
		return "the Python environment for " + execBase
	}
	for _, t := range toks {
		if t.Kind == TokenWord && macPathRe().MatchString(t.Value) {
			return "a path on this Mac (" + t.Value + ")"
		}
	}
	return ""
}

// goTestFileFlags make `go test` leave a file behind.
var goTestFileFlags = map[string]struct{}{
	"c": {}, "o": {}, "coverprofile": {}, "cpuprofile": {}, "memprofile": {}, "blockprofile": {},
	"mutexprofile": {}, "trace": {}, "outputdir": {}, "test.coverprofile": {},
}

// writesResult names a command run for the file it leaves behind: on forge that
// file would be missing on the Mac, and an older one there would be used instead.
// `go build ./...` only checks that the packages compile.
func writesResult(execBase string, args []Token) string {
	switch execBase {
	case "nvcc":
		return "nvcc"
	case "cargo":
		if cargoSubcommand(args) == "build" {
			return "cargo build"
		}
	case "go":
		if len(args) == 0 {
			return ""
		}
		sub, wildcard := args[0].Value, false
		for _, a := range args[1:] {
			flag, _, _ := strings.Cut(strings.TrimLeft(a.Value, "-"), "=")
			if strings.HasPrefix(a.Value, "-") {
				if _, ok := goTestFileFlags[flag]; ok && (sub == "test" || flag == "o") {
					return "go " + sub + " -" + flag
				}
			}
			wildcard = wildcard || strings.Contains(a.Value, "...")
		}
		if sub == "build" && !wildcard {
			return "go build"
		}
	}
	return ""
}

func isOutputRedirectOp(op string) bool {
	switch op {
	case ">", ">>", ">|", ">&", "&>", "&>>":
		return true
	default:
		return false
	}
}

func isInputRedirectOp(op string) bool {
	switch op {
	case "<", "<&", "<>":
		return true
	default:
		return false
	}
}

func isBenignOutputRedirect(op, target string) bool {
	if target == "/dev/null" {
		return true
	}
	if op == ">&" && (isAllDigits(target) || target == "-") {
		return true
	}
	return false
}

func parseEnvAssignment(tok Token) (string, bool) {
	if tok.Quoted {
		// Check if the key portion before '=' was unquoted in Raw.
		eqRaw := strings.IndexByte(tok.Raw, '=')
		if eqRaw <= 0 {
			return "", false
		}
		key := tok.Raw[:eqRaw]
		if !isValidIdent(key) {
			return "", false
		}
		return key, true
	}
	eq := strings.IndexByte(tok.Value, '=')
	if eq <= 0 {
		return "", false
	}
	key := tok.Value[:eq]
	if !isValidIdent(key) {
		return "", false
	}
	return key, true
}

func isValidIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func unwrapCommandPrefixes(words []Token, idx int, envNames []string) (int, []string) {
	for idx < len(words) {
		base := path.Base(words[idx].Value)
		switch base {
		case "env":
			idx++
			for idx < len(words) {
				v := words[idx].Value
				if v == "--" {
					idx++
					break
				}
				if v == "-u" || v == "--unset" || v == "-C" || v == "--chdir" {
					idx += 2
					continue
				}
				if strings.HasPrefix(v, "-") {
					idx++
					continue
				}
				if name, ok := parseEnvAssignment(words[idx]); ok {
					envNames = append(envNames, name)
					idx++
					continue
				}
				break
			}
		case "command":
			idx++
			for idx < len(words) && strings.HasPrefix(words[idx].Value, "-") {
				if words[idx].Value == "--" {
					idx++
					break
				}
				idx++
			}
		case "time":
			idx++
			for idx < len(words) && strings.HasPrefix(words[idx].Value, "-") {
				idx++
			}
		case "timeout", "gtimeout", "nice":
			// Step over the flags and, for timeout, the duration. Only an allowlisted
			// or local-only command behind them matters: anything else stays local.
			next := idx + 1
			for next < len(words) && strings.HasPrefix(words[next].Value, "-") {
				switch words[next].Value {
				case "-k", "-s", "-n", "--kill-after", "--signal", "--adjustment":
					next++
				}
				next++
			}
			if base != "nice" {
				next++
			}
			if next >= len(words) {
				return idx, envNames
			}
			idx = next
		default:
			return idx, envNames
		}
	}
	return idx, envNames
}

func mutatingGitSubcommand(args []Token) (string, bool) {
	// Skip global git flags before the subcommand.
	i := 0
	for i < len(args) {
		v := args[i].Value
		if v == "--" {
			return "", false
		}
		if !strings.HasPrefix(v, "-") {
			break
		}
		// Global git flags that take a separate argument.
		switch v {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix", "--config-env":
			i += 2
		default:
			i++
		}
	}
	if i >= len(args) {
		return "", false
	}
	sub := args[i].Value
	if _, ok := mutatingGitSubcommands[sub]; ok {
		return sub, true
	}
	if sub == "branch" {
		for _, a := range args[i+1:] {
			v := a.Value
			if v == "--" {
				break
			}
			if v == "--delete" || v == "--move" {
				return "branch " + v, true
			}
			if strings.HasPrefix(v, "-") && !strings.HasPrefix(v, "--") {
				if strings.ContainsAny(v[1:], "dDmM") {
					return "branch " + v, true
				}
			}
		}
	}
	return "", false
}

func matchAllowlist(execBase string, args []Token, envNames []string) (string, Class) {
	hasCUDAEnv := false
	for _, k := range envNames {
		if k == "CUDA_VISIBLE_DEVICES" {
			hasCUDAEnv = true
			break
		}
	}

	// 1. Direct script / binary matches.
	if execBase == "verify.sh" {
		return "verify.sh", ClassHeavy
	}
	if isCILocalName(execBase) {
		return "ci-local", ClassHeavy
	}
	if execBase == "pytest" {
		if hasCUDAEnv {
			return "pytest (gpu)", ClassGPU
		}
		return "pytest", ClassHeavy
	}
	if _, ok := gpuTools[execBase]; ok {
		return execBase, ClassGPU
	}

	// 2. Shell runners invoking verify.sh or ci-local scripts.
	if execBase == "sh" || execBase == "bash" || execBase == "zsh" {
		for _, a := range args {
			if strings.HasPrefix(a.Value, "-") {
				continue
			}
			b := path.Base(a.Value)
			if b == "verify.sh" {
				return "verify.sh", ClassHeavy
			}
			if isCILocalName(b) {
				return "ci-local", ClassHeavy
			}
			break
		}
	}

	// 3. Task runners / JS runtimes invoking ci:local or ci-local.
	switch execBase {
	case "bun", "npm", "pnpm", "yarn", "node", "make", "just", "task", "mise":
		for _, a := range args {
			if a.Value == "ci:local" {
				return "ci:local", ClassHeavy
			}
			if isCILocalName(path.Base(a.Value)) {
				return "ci-local", ClassHeavy
			}
		}
	}

	// 4. Python `-m pytest` or CUDA_VISIBLE_DEVICES-scoped python GPU workloads.
	if execBase == "python" || execBase == "python3" {
		for i := 0; i < len(args); i++ {
			if args[i].Value == "-m" && i+1 < len(args) && args[i+1].Value == "pytest" {
				if hasCUDAEnv {
					return "pytest (gpu)", ClassGPU
				}
				return "pytest", ClassHeavy
			}
		}
		if hasCUDAEnv {
			return execBase + " (gpu)", ClassGPU
		}
	}

	// 5. Cargo subcommands: test, clippy, build.
	if execBase == "cargo" {
		sub := cargoSubcommand(args)
		switch sub {
		case "test":
			return "cargo test", ClassHeavy
		case "clippy":
			return "cargo clippy", ClassLight
		case "build":
			return "cargo build", ClassHeavy
		}
	}

	// 6. Go subcommands: test, build.
	if execBase == "go" && len(args) > 0 {
		sub := args[0].Value
		switch sub {
		case "test":
			if hasRaceOrWildcard(args[1:]) {
				return "go test", ClassHeavy
			}
			return "go test", ClassLight
		case "build":
			if hasRaceOrWildcard(args[1:]) {
				return "go build", ClassHeavy
			}
			return "go build", ClassLight
		}
	}

	return "", ""
}

func isCILocalName(base string) bool {
	switch base {
	case "ci-local", "ci_local",
		"ci-local.sh", "ci-local.js", "ci-local.mjs",
		"ci_local.sh", "ci_local.js", "ci_local.mjs":
		return true
	default:
		return false
	}
}

func cargoSubcommand(args []Token) string {
	for _, a := range args {
		v := a.Value
		if strings.HasPrefix(v, "+") || strings.HasPrefix(v, "-") {
			continue
		}
		return v
	}
	return ""
}

func hasRaceOrWildcard(args []Token) bool {
	for _, a := range args {
		v := a.Value
		if v == "-race" || strings.HasPrefix(v, "-race=") || strings.Contains(v, "...") {
			return true
		}
	}
	return false
}

func heavierClass(a, b Class) Class {
	rank := func(c Class) int {
		switch c {
		case ClassGPU:
			return 3
		case ClassHeavy:
			return 2
		case ClassLight:
			return 1
		default:
			return 0
		}
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}
