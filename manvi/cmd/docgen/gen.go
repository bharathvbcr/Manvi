package main

import (
	"fmt"
	"html"
	"os"
	"regexp"
	"sort"
	"strings"
)

type depEntry struct {
	Module   string
	Version  string
	Indirect bool
	Scope    string // "cgo-off + cgo", "cgo-only", or "lint-only"
	Role     string
}

type allowlists struct {
	BaseRe  *regexp.Regexp
	NoCGORe *regexp.Regexp
	CGORe   *regexp.Regexp
	BaseRaw string
	CGORaw  string
}

type repoFacts struct {
	GoVersion     string
	DirectDeps    []depEntry
	IndirectDeps  []depEntry
	Allow         allowlists
	PolicyMatcher string // "Go fnmatch"
	GussetRole    string // "boundary self-test (manvi gusset-check)"
}

type docChange struct {
	Path string
	Diff string
}

type targetDoc struct {
	Path   string
	Blocks []string
}

var (
	reGoVersion    = regexp.MustCompile(`(?m)^go\s+(\S+)`)
	reAllowedBase  = regexp.MustCompile(`(?m)^allowed_base='([^']+)'`)
	reAllowedNoCGO = regexp.MustCompile(`(?m)^allowed_nocgo="\^\(\$\{allowed_base\}\)\(/\|\$\)"`)
	reAllowedCGO   = regexp.MustCompile(`(?m)^allowed_cgo="\^\(\$\{allowed_base\}\|([^)]+)\)\(/\|\$\)"`)
	depRoles       = map[string]string{
		"github.com/awnumar/memguard":                               "Seals credentials at rest (brings `memcall`, `x/crypto`, and `x/sys`)",
		"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator": "Pinned DevCouncil Go packages (`policy`, `gate`, `grants`, `flags`, `fnmatch`, `dc/*`)",
		"github.com/bharathvbcr/Manvi/hosttelemetry":                "This repository's own host telemetry module (`hosttelemetry/`): memory, swap and load snapshots for admission gating in `manvi/serve` and `manvi/devcouncil`",
		"github.com/bharathvbcr/gusset":                             "Gusset umbrella archive cgo seam linked on macOS/Linux for the `manvi serve` host policy gates and `manvi gusset-check`",
		"github.com/quasilyte/go-ruleguard/dsl":                     "Lint-only custom ruleguard DSL excluded from every build by the `ruleguard` tag",
		"golang.org/x/sys":                                          "OS and syscall helpers (also used by `memguard`)",
		"mvdan.cc/sh/v3":                                            "POSIX/Bash shell AST parser for hard command policy guards (`manvi/serve/policy.go`)",
		"modernc.org/sqlite":                                        "Pure-Go SQLite WAL engine for indexed session persistence and on-demand event paging (`manvi/session/store_sqlite.go`)",
	}
	depRolesHTML = map[string]string{
		"github.com/awnumar/memguard":                               "seals credentials at rest",
		"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator": "pinned DevCouncil Go packages",
		"github.com/bharathvbcr/Manvi/hosttelemetry":                "this repository's host telemetry module (admission gating)",
		"github.com/bharathvbcr/gusset":                             "cgo-only archive for the <code>manvi serve</code> policy gates and <code>manvi gusset-check</code>",
		"github.com/quasilyte/go-ruleguard/dsl":                     "lint-only ruleguard DSL",
		"golang.org/x/sys":                                          "OS/syscall helpers",
		"mvdan.cc/sh/v3":                                            "POSIX/Bash shell AST parser for command policy guards",
		"modernc.org/sqlite":                                        "pure-Go SQLite WAL session store",
	}
	managedDocs = []targetDoc{
		{Path: "README.md", Blocks: []string{"readme-gusset-approach", "readme-go-dependencies"}},
		{Path: "CONTRIBUTING.md", Blocks: []string{"contributing-go-dependencies"}},
		{Path: "docs/ARCHITECTURE.md", Blocks: []string{"architecture-go-dependencies"}},
		{Path: "docs/04-visual-architecture-guide.html", Blocks: []string{"visual-guide-gusset-callout", "visual-guide-go-dependencies"}},
	}
)

func loadFacts(rootFS *os.Root) (repoFacts, error) {
	goModRaw, err := rootFS.ReadFile("manvi/go.mod")
	if err != nil {
		return repoFacts{}, fmt.Errorf("read manvi/go.mod: %w", err)
	}
	verifyRaw, err := rootFS.ReadFile("verify.sh")
	if err != nil {
		return repoFacts{}, fmt.Errorf("read verify.sh: %w", err)
	}
	gateRaw, err := rootFS.ReadFile("manvi/cmd/manvi/gate.go")
	if err != nil {
		return repoFacts{}, fmt.Errorf("read manvi/cmd/manvi/gate.go: %w", err)
	}
	gussetCheckRaw, err := rootFS.ReadFile("manvi/gussetcheck/check.go")
	if err != nil {
		return repoFacts{}, fmt.Errorf("read manvi/gussetcheck/check.go: %w", err)
	}
	gussetTestRaw, err := rootFS.ReadFile("manvi/serve/gusset_policy_test.go")
	if err != nil {
		return repoFacts{}, fmt.Errorf("read manvi/serve/gusset_policy_test.go: %w", err)
	}

	allow, err := parseVerifyAllowlists(string(verifyRaw))
	if err != nil {
		return repoFacts{}, err
	}
	goVer, direct, indirect, err := parseGoMod(string(goModRaw), allow)
	if err != nil {
		return repoFacts{}, err
	}
	matcher, gussetRole, err := verifyPolicyMetadata(string(gateRaw), string(gussetCheckRaw), string(gussetTestRaw))
	if err != nil {
		return repoFacts{}, err
	}

	return repoFacts{
		GoVersion:     goVer,
		DirectDeps:    direct,
		IndirectDeps:  indirect,
		Allow:         allow,
		PolicyMatcher: matcher,
		GussetRole:    gussetRole,
	}, nil
}

func parseVerifyAllowlists(src string) (allowlists, error) {
	baseMatch := reAllowedBase.FindStringSubmatch(src)
	if baseMatch == nil {
		return allowlists{}, fmt.Errorf("verify.sh: could not find allowed_base allowlist")
	}
	if !reAllowedNoCGO.MatchString(src) {
		return allowlists{}, fmt.Errorf("verify.sh: could not find allowed_nocgo allowlist")
	}
	cgoMatch := reAllowedCGO.FindStringSubmatch(src)
	if cgoMatch == nil {
		return allowlists{}, fmt.Errorf("verify.sh: could not find allowed_cgo allowlist")
	}

	baseRaw := baseMatch[1]
	cgoExtra := cgoMatch[1]
	nocgoPat := "^(" + baseRaw + ")(/|$)"
	cgoPat := "^(" + baseRaw + "|" + cgoExtra + ")(/|$)"

	baseRe, err := regexp.Compile(baseRaw)
	if err != nil {
		return allowlists{}, fmt.Errorf("compile allowed_base: %w", err)
	}
	nocgoRe, err := regexp.Compile(nocgoPat)
	if err != nil {
		return allowlists{}, fmt.Errorf("compile allowed_nocgo: %w", err)
	}
	cgoRe, err := regexp.Compile(cgoPat)
	if err != nil {
		return allowlists{}, fmt.Errorf("compile allowed_cgo: %w", err)
	}

	return allowlists{
		BaseRe:  baseRe,
		NoCGORe: nocgoRe,
		CGORe:   cgoRe,
		BaseRaw: baseRaw,
		CGORaw:  cgoExtra,
	}, nil
}

func parseGoMod(src string, allow allowlists) (string, []depEntry, []depEntry, error) {
	verMatch := reGoVersion.FindStringSubmatch(src)
	if verMatch == nil {
		return "", nil, nil, fmt.Errorf("manvi/go.mod: missing go version directive")
	}

	var direct, indirect []depEntry
	inRequire := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if strings.HasPrefix(line, "require (") {
			inRequire = true
			continue
		}
		if inRequire && line == ")" {
			inRequire = false
			continue
		}
		if strings.HasPrefix(line, "require ") {
			entry, ok := parseRequireLine(strings.TrimSpace(strings.TrimPrefix(line, "require ")), allow)
			if ok {
				if entry.Indirect {
					indirect = append(indirect, entry)
				} else {
					direct = append(direct, entry)
				}
			}
			continue
		}
		if inRequire {
			entry, ok := parseRequireLine(line, allow)
			if ok {
				if entry.Indirect {
					indirect = append(indirect, entry)
				} else {
					direct = append(direct, entry)
				}
			}
		}
	}

	if len(direct) == 0 {
		return "", nil, nil, fmt.Errorf("manvi/go.mod: found zero direct require entries")
	}
	sort.Slice(direct, func(i, j int) bool { return direct[i].Module < direct[j].Module })
	sort.Slice(indirect, func(i, j int) bool { return indirect[i].Module < indirect[j].Module })
	return verMatch[1], direct, indirect, nil
}

func parseRequireLine(line string, allow allowlists) (depEntry, bool) {
	isIndirect := strings.Contains(line, "// indirect")
	if idx := strings.Index(line, "//"); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return depEntry{}, false
	}
	mod, ver := fields[0], fields[1]
	scope := classifyScope(mod, allow)
	role := depRoles[mod]
	if role == "" {
		role = fmt.Sprintf("Allowlisted %s dependency", scope)
	}
	return depEntry{
		Module:   mod,
		Version:  ver,
		Indirect: isIndirect,
		Scope:    scope,
		Role:     role,
	}, true
}

func classifyScope(mod string, allow allowlists) string {
	switch {
	case allow.NoCGORe.MatchString(mod):
		return "cgo-off + cgo"
	case allow.CGORe.MatchString(mod):
		return "cgo-only"
	default:
		return "lint-only"
	}
}

func verifyPolicyMetadata(gateSrc, gussetCheckSrc, gussetTestSrc string) (string, string, error) {
	if !strings.Contains(gateSrc, "fnmatch decides every pattern question") {
		return "", "", fmt.Errorf("manvi/cmd/manvi/gate.go: expected fnmatch policy-matcher statement not found")
	}
	if !strings.Contains(gussetCheckSrc, "func MatcherWithLogWriter(") {
		return "", "", fmt.Errorf("manvi/gussetcheck/check.go: expected the Gusset policy matcher not found")
	}
	for _, name := range []string{"TestEvaluateHostWriteUsesGussetMatcher", "TestGussetAndGoFnmatchDifferentialParity", "TestEvaluateHostWriteFailsClosedOnPoisonedHandle"} {
		if !strings.Contains(gussetTestSrc, "func "+name+"(") {
			return "", "", fmt.Errorf("manvi/serve/gusset_policy_test.go: expected %s not found", name)
		}
	}
	return "Gusset in `manvi serve` on macOS/Linux, Go `fnmatch` elsewhere", "linked on macOS/Linux for the `manvi serve` host policy gates and `manvi gusset-check`", nil
}

func syncDocs(rootFS *os.Root, facts repoFacts, fix bool) ([]docChange, error) {
	var changes []docChange
	for _, doc := range managedDocs {
		raw, err := rootFS.ReadFile(doc.Path)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", doc.Path, err)
		}
		orig := strings.ReplaceAll(string(raw), "\r\n", "\n")
		updated := orig
		for _, blockID := range doc.Blocks {
			rendered, err := renderBlock(blockID, facts)
			if err != nil {
				return nil, fmt.Errorf("render %s for %s: %w", blockID, doc.Path, err)
			}
			updated, err = replaceMarkedBlock(updated, blockID, rendered)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", doc.Path, err)
			}
		}
		if updated == orig {
			continue
		}
		changes = append(changes, docChange{
			Path: doc.Path,
			Diff: simpleLineDiff(orig, updated),
		})
		if fix {
			if err := rootFS.WriteFile(doc.Path, []byte(updated), 0o600); err != nil {
				return nil, fmt.Errorf("write %s: %w", doc.Path, err)
			}
		}
	}
	return changes, nil
}

func replaceMarkedBlock(content, blockID, replacement string) (string, error) {
	begin := fmt.Sprintf("<!-- BEGIN GENERATED: %s -->", blockID)
	end := fmt.Sprintf("<!-- END GENERATED: %s -->", blockID)

	bCount := strings.Count(content, begin)
	eCount := strings.Count(content, end)
	if bCount != 1 || eCount != 1 {
		return "", fmt.Errorf("marker %q: found %d begin and %d end markers (want exactly 1 each)", blockID, bCount, eCount)
	}
	bIdx := strings.Index(content, begin)
	eIdx := strings.Index(content, end)
	if eIdx <= bIdx {
		return "", fmt.Errorf("marker %q: end marker appears before begin marker", blockID)
	}

	// Preserve leading indentation of the begin marker line if any.
	lineStart := strings.LastIndex(content[:bIdx], "\n") + 1
	indent := content[lineStart:bIdx]
	indented := indentBlock(replacement, indent)

	var out strings.Builder
	out.WriteString(content[:bIdx+len(begin)])
	out.WriteByte('\n')
	out.WriteString(indented)
	out.WriteByte('\n')
	out.WriteString(indent)
	out.WriteString(content[eIdx:])
	return out.String(), nil
}

func indentBlock(block, indent string) string {
	if indent == "" {
		return block
	}
	lines := strings.Split(block, "\n")
	for i, ln := range lines {
		if ln != "" {
			lines[i] = indent + ln
		}
	}
	return strings.Join(lines, "\n")
}

func renderBlock(blockID string, facts repoFacts) (string, error) {
	switch blockID {
	case "readme-gusset-approach":
		return renderReadmeGussetApproach(facts), nil
	case "readme-go-dependencies":
		return renderReadmeGoDeps(facts), nil
	case "contributing-go-dependencies":
		return renderContributingGoDeps(facts), nil
	case "architecture-go-dependencies":
		return renderArchitectureGoDeps(facts), nil
	case "visual-guide-gusset-callout":
		return renderVisualGuideGussetCallout(facts), nil
	case "visual-guide-go-dependencies":
		return renderVisualGuideGoDeps(facts), nil
	default:
		return "", fmt.Errorf("unknown block id %q", blockID)
	}
}

func renderReadmeGussetApproach(_ repoFacts) string {
	return "The Rust components never link — with one exception: macOS and Linux release binaries link the Gusset umbrella archive (statically via musl on Linux) for the `manvi serve` host policy gates and the `manvi gusset-check` self-test, while Windows and `CGO_ENABLED=0` builds omit the archive and return `ErrNotLinked` from `gusset-check`. In a release binary with the archive, `manvi serve` asks the engine each policy pattern question and denies when the engine cannot answer. The command-line gate, Windows and `CGO_ENABLED=0` builds ask Go's `fnmatch`. Tests hold the two to the same answers."
}

func renderReadmeGoDeps(facts repoFacts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "`manvi/go.mod` declares **%d direct dependencies** (`go %s`), and `verify.sh` holds both the `CGO_ENABLED=0` and `cgo` build graphs to its explicit allowlist on every run; nothing in `fetch` adds a dependency:\n\n", len(facts.DirectDeps), facts.GoVersion)
	b.WriteString("| Direct module (`manvi/go.mod`) | Build graph (`verify.sh`) | Purpose |\n")
	b.WriteString("|---|---|---|\n")
	for _, d := range facts.DirectDeps {
		fmt.Fprintf(&b, "| `%s` | `%s` | %s |\n", d.Module, d.Scope, d.Role)
	}
	return strings.TrimRight(b.String(), "\n")
}

func renderContributingGoDeps(facts repoFacts) string {
	names := make([]string, 0, len(facts.DirectDeps))
	for _, d := range facts.DirectDeps {
		names = append(names, fmt.Sprintf("`%s` (%s)", d.Module, d.Scope))
	}
	return fmt.Sprintf(
		"- **A new Go dependency.** `manvi/go.mod` currently declares **%d direct dependencies** (%s) governed by `allowed_base` and `allowed_cgo` in `verify.sh`. Any package outside that allowlist is a build failure rather than something noticed in review, and `./verify.sh` fails if generated dependency blocks drift from `manvi/go.mod` or `verify.sh` (regenerate with `./verify.sh --fix`). The Rust members declare their own; nothing is hoisted to the workspace.",
		len(facts.DirectDeps),
		strings.Join(names, ", "),
	)
}

func renderArchitectureGoDeps(facts repoFacts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Go Module Direct Dependencies (`manvi/go.mod`, `go %s`)\n\n", facts.GoVersion)
	fmt.Fprintf(&b, "`manvi/go.mod` declares **%d direct dependencies** checked against `allowed_nocgo` and `allowed_cgo` in `verify.sh`:\n\n", len(facts.DirectDeps))
	b.WriteString("| Module | Build graph | Rationale |\n")
	b.WriteString("|---|---|---|\n")
	for _, d := range facts.DirectDeps {
		fmt.Fprintf(&b, "| `%s` | `%s` | %s |\n", d.Module, d.Scope, d.Role)
	}
	b.WriteString("\n**Policy matching & Gusset linking:** macOS and Linux release binaries link the Gusset umbrella archive. In them the `manvi serve` host policy gates ask the engine each pattern question, and deny with `path.engine_unavailable` or `command.engine_unavailable` when it cannot answer. The command-line gate, Windows and `CGO_ENABLED=0` builds ask Go's `fnmatch` (`DevCouncil/backend/go_orchestrator/fnmatch`); builds without the archive return `ErrNotLinked` from `gusset-check`. Tests hold the two matchers to the same answers. Everything else in the Go plane uses the standard library.")
	return b.String()
}

func renderVisualGuideGussetCallout(_ repoFacts) string {
	return `<strong>The one linked archive (and where policy matching runs).</strong> macOS and Linux release binaries link the <strong>Gusset</strong> umbrella archive (statically via musl on Linux). In them the <code>manvi serve</code> host gates ask the engine each policy pattern question (secret paths, protected paths, planned-file globs, command allowlists) and deny when it cannot answer; the command-line gate and builds without the archive ask Go's <code>fnmatch</code>, which tests hold to the same answers. <code>manvi gusset-check</code> is the boundary and panic-firewall self-test; Windows and <code>CGO_ENABLED=0</code> builds omit the archive and return <code>ErrNotLinked</code> from <code>manvi gusset-check</code>.`
}

func renderVisualGuideGoDeps(facts repoFacts) string {
	items := make([]string, 0, len(facts.DirectDeps))
	for _, d := range facts.DirectDeps {
		short := shortModuleName(d.Module)
		desc := depRolesHTML[d.Module]
		if desc == "" {
			desc = html.EscapeString(d.Scope)
		}
		items = append(items, fmt.Sprintf("<code>%s</code> (%s)", html.EscapeString(short), desc))
	}
	return fmt.Sprintf(
		`<span class="tag">Go module</span><h3>%d direct dependencies</h3><p><code>manvi/go.mod</code> (<code>go %s</code>) declares %s — all enforced by <code>verify.sh</code>'s <code>allowed_nocgo</code>/<code>allowed_cgo</code> allowlists. Everything else is the Go standard library.</p>`,
		len(facts.DirectDeps),
		html.EscapeString(facts.GoVersion),
		strings.Join(items, ", "),
	)
}

func shortModuleName(mod string) string {
	return strings.TrimPrefix(mod, "github.com/")
}

func simpleLineDiff(before, after string) string {
	a := strings.Split(before, "\n")
	b := strings.Split(after, "\n")
	var out strings.Builder
	maxLen := len(a)
	if len(b) > maxLen {
		maxLen = len(b)
	}
	shown := 0
	for i := 0; i < maxLen && shown < 40; i++ {
		var la, lb string
		hasA := i < len(a)
		hasB := i < len(b)
		if hasA {
			la = a[i]
		}
		if hasB {
			lb = b[i]
		}
		if hasA && hasB && la == lb {
			continue
		}
		if hasA {
			fmt.Fprintf(&out, "-L%d: %s\n", i+1, la)
			shown++
		}
		if hasB {
			fmt.Fprintf(&out, "+L%d: %s\n", i+1, lb)
			shown++
		}
	}
	return strings.TrimRight(out.String(), "\n")
}
