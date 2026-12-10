package devcouncil

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// TestDocumentedToolCountMatchesRegistry pins every documented native-tool
// count to the registry itself.
//
// This guard exists because the counts drifted three ways at once: the README
// status line said 37, the README architecture diagram said 23, and
// docs/TOOLS_REFERENCE.md said 37 over a category table that summed to 30 —
// while the registry shipped 44. A count in prose is a claim, and nothing was
// checking it, so every tool added after the docs were written made all four
// numbers quietly wronger.
//
// Failing here means a tool was added or removed. Update the prose, do not
// weaken the test.
func TestDocumentedToolCountMatchesRegistry(t *testing.T) {
	want := registryToolCount(t)
	core := coreToolCount(t)
	if core != want-1 {
		t.Fatalf("a session with no skills registers %d tools against a catalogue of %d: devcouncil_load_skill must be the only conditional tool counted here", core, want)
	}

	root := repoRoot(t)
	// Every doc location that states the count, and the pattern that finds it.
	// Adding a new count to the docs means adding it here too.
	sites := []struct {
		file    string
		pattern string
	}{
		{"README.md", `(\d+) native tools \(including a native git integration`},
		{"README.md", `Tools\["(\d+) Native Tools"\]`},
		{"README.md", `\| All (\d+) native tools in Go and Rust \|`},
		{"docs/README.md", `Category summary of all (\d+) native tools`},
		{"docs/CLI_AND_CONFIGURATION.md", `List all (\d+) native tools`},
		{"docs/TOOLS_REFERENCE.md", `\((\d+) with it\)`},
		{"docs/TOOLS_REFERENCE.md", `sum to the (\d+) tools ` + "`manvi tools`" + ` reports`},
	}

	// The count a repository with no skills sees: the catalogue less the one
	// tool registered only when the repository has skills.
	body := readFile(t, filepath.Join(root, "docs/TOOLS_REFERENCE.md"))
	const corePattern = `natively in Go and Rust — \*\*(\d+) core tools\*\*`
	if m := regexp.MustCompile(corePattern).FindStringSubmatch(body); m == nil {
		t.Errorf("docs/TOOLS_REFERENCE.md: no core count matched %q — the sentence stating the tool count was reworded or removed; re-point this guard at it", corePattern)
	} else if got, err := strconv.Atoi(m[1]); err != nil || got != core {
		t.Errorf("docs/TOOLS_REFERENCE.md: documents %q core tools, a session with no skills registers %d", m[1], core)
	}

	// Sites that restate the catalogue, often beside the no-skills count. Each
	// capture group is checked against its count, and every match in the file
	// must agree, so a stale copy further down a page fails too.
	restated := []struct {
		file    string
		pattern string
		counts  []int
	}{
		{"README.md", `badge/tools-(\d+)_native`, []int{want}},
		{"README.md", `(?i)\b(\d+) native tools`, []int{want}},
		{"README.md", `(\d+) in a repository with no skills`, []int{core}},
		{"docs/WORKBENCH.md", `(\d+) native tools, (\d+) with no skills`, []int{want, core}},
		{"docs/04-visual-architecture-guide.html", `the (\d+) native tools \((\d+) without repo skills\)`, []int{want, core}},
		{".github/METADATA.md", `(\d+) native tools \((\d+) with no skills\)`, []int{want, core}},
		{"docs/README.md", `\x60(\d+)-tools\x60`, []int{want}},
		{"docs/README.md", `all (\d+) native tools \((\d+) in a repository with no skills\)`, []int{want, core}},
	}
	for _, s := range restated {
		body := readFile(t, filepath.Join(root, s.file))
		ms := regexp.MustCompile(s.pattern).FindAllStringSubmatch(body, -1)
		if len(ms) == 0 {
			t.Errorf("%s: no count matched %q — the sentence stating the tool count was reworded or removed; re-point this guard at it", s.file, s.pattern)
			continue
		}
		for _, m := range ms {
			for i, count := range s.counts {
				got, err := strconv.Atoi(m[i+1])
				if err != nil {
					t.Fatalf("%s: %q is not a number: %v", s.file, m[i+1], err)
				}
				if got != count {
					t.Errorf("%s: states %d where the registry gives %d (pattern %q)", s.file, got, count, s.pattern)
				}
			}
		}
	}

	for _, s := range sites {
		body := readFile(t, filepath.Join(root, s.file))
		m := regexp.MustCompile(s.pattern).FindStringSubmatch(body)
		if m == nil {
			t.Errorf("%s: no count matched %q — the sentence stating the tool count was reworded or removed; re-point this guard at it", s.file, s.pattern)
			continue
		}
		got, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("%s: %q is not a number: %v", s.file, m[1], err)
		}
		if got != want {
			t.Errorf("%s: documents %d native tools, registry has %d (pattern %q)", s.file, got, want, s.pattern)
		}
	}
}

// TestToolsReferenceCategoryTableSumsToRegistry checks the category table's
// arithmetic, not just its prose total. The table summed to 30 against a
// claimed 37 for long enough that both numbers were wrong and neither was
// checkable from the other.
func TestToolsReferenceCategoryTableSumsToRegistry(t *testing.T) {
	want := registryToolCount(t)
	body := readFile(t, filepath.Join(repoRoot(t), "docs/TOOLS_REFERENCE.md"))

	const marker = "## Tool Category Summary"
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("docs/TOOLS_REFERENCE.md: %q section is gone", marker)
	}
	table := body[i:]
	if end := strings.Index(table, "\n## "); end > 0 {
		table = table[:end]
	}

	rows := regexp.MustCompile(`(?m)^\|\s*\*\*(.+?)\*\*\s*\|\s*(\d+)\s*\|`).FindAllStringSubmatch(table, -1)
	if len(rows) == 0 {
		t.Fatal("docs/TOOLS_REFERENCE.md: category table has no bolded rows with counts")
	}
	sum := 0
	for _, r := range rows {
		n, err := strconv.Atoi(r[2])
		if err != nil {
			t.Fatalf("category %q: count %q is not a number: %v", r[1], r[2], err)
		}
		sum += n
	}
	if sum != want {
		t.Errorf("docs/TOOLS_REFERENCE.md category table sums to %d across %d categories, registry has %d tools", sum, len(rows), want)
	}
}

// TestToolsReferenceSpecifiesEveryTool holds the document to the whole
// registry, in both directions.
//
// It replaces a guard that policed a disclaimer. The document used to specify
// the first eight categories and merely tabulate the other five, and that
// guard's job was to make sure the fourteen unspecified tools were at least
// *named* as unspecified — so a reader could tell "not documented" from "does
// not exist". All fourteen are specified now, the disclaimer is gone, and the
// weaker invariant went with it.
//
// What replaces it is the stronger one: every tool the registry ships has a
// row of its own under "Detailed Tool Specifications", and every row there
// names a tool that exists. A row is the unit because a bare mention in prose
// is what the old disclaimer was made of, and prose is exactly what drifted.
//
// Failing here means a tool was added, removed, or renamed. Write the row, do
// not weaken the test.
func TestToolsReferenceSpecifiesEveryTool(t *testing.T) {
	body := readFile(t, filepath.Join(repoRoot(t), "docs/TOOLS_REFERENCE.md"))

	const marker = "## Detailed Tool Specifications"
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("docs/TOOLS_REFERENCE.md: %q section is gone", marker)
	}
	spec := body[i:]
	if end := strings.Index(spec, "\n## Direct CLI Tool Invocation"); end > 0 {
		spec = spec[:end]
	}

	// The first cell of a specification row, and nothing else. Matching the
	// name anywhere in the section would count a cross-reference in a
	// paragraph as a specification, which is the drift this guard exists to
	// catch.
	// The name cell and the access cell together. Access is captured because a
	// row that names a write tool as read-only is worse than no row at all:
	// it is a permission claim, and a reader budgeting risk from this table
	// would be reading a number the registry does not agree with.
	rowName := regexp.MustCompile("(?m)^\\|\\s*`((?:devcouncil|mcp|work)_[a-z_0-9]+)`\\s*\\|\\s*([^|]+?)\\s*\\|")
	specified := map[string]string{}
	for _, m := range rowName.FindAllStringSubmatch(spec, -1) {
		specified[m[1]] = m[2]
	}
	if len(specified) == 0 {
		t.Fatal("docs/TOOLS_REFERENCE.md: no specification rows matched; the table format changed and this guard is now checking nothing")
	}

	// Access, against the registry's own ReadOnly flag.
	r := agentSurfaceRegistry(&Registry{session: &Session{}})
	for _, tl := range r.Tools() {
		documented, ok := specified[tl.Schema.Name]
		if !ok {
			continue // reported as missing below
		}
		want := "Write"
		if tl.ReadOnly {
			want = "Read-only"
		}
		if documented != want {
			t.Errorf("docs/TOOLS_REFERENCE.md: %s is documented as %q, the registry has it as %q",
				tl.Schema.Name, documented, want)
		}
	}

	reg := freshRegistry(t)
	live := map[string]bool{}
	var missing []string
	for _, s := range reg.Schemas() {
		live[s.Name] = true
		if _, ok := specified[s.Name]; !ok {
			missing = append(missing, s.Name)
		}
	}
	if len(missing) > 0 {
		t.Errorf("docs/TOOLS_REFERENCE.md: %d registered tool(s) have no specification row: %v",
			len(missing), missing)
	}

	// The converse. A row for a tool that no longer exists documents a surface
	// the harness does not offer, which is the same lie pointing the other way.
	//
	// devcouncil_fetch_url, devcouncil_script and devcouncil_debate are the
	// three exceptions, and all are real ones rather than allowances:
	// devcouncil_fetch_url is registered only when an operator sets
	// MANVI_FETCH_HOSTS, devcouncil_script only when an operator sets
	// harness.script_tool=on, and devcouncil_debate only when an operator sets
	// harness.debate_tool=true, so all three are absent from the default
	// registry by construction while being tools a configured harness
	// genuinely offers.
	for name := range specified {
		if name == "devcouncil_fetch_url" || name == "devcouncil_script" || name == "devcouncil_debate" {
			continue
		}
		if !live[name] {
			t.Errorf("docs/TOOLS_REFERENCE.md specifies %q, which is not in the registry", name)
		}
	}
}

func freshRegistry(t *testing.T) *tools.Registry {
	t.Helper()
	reg := tools.NewRegistry(nil)
	r := agentSurfaceRegistry(&Registry{session: &Session{}})
	for _, tl := range r.Tools() {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("register %s: %v", tl.Schema.Name, err)
		}
	}
	return reg
}

// coreToolCount is what a session registers in a repository with no skills,
// through Register itself: the count `manvi tools` reports there.
func coreToolCount(t *testing.T) int {
	t.Helper()
	f := newSkillFixture(t)
	agentSurfaceRegistry(f.reg)
	return len(f.openSession(t).Schemas())
}

// registryToolCount is the whole catalogue, the conditional tool included.
func registryToolCount(t *testing.T) int {
	t.Helper()
	return len(freshRegistry(t).Schemas())
}

func repoRoot(t *testing.T) string {
	t.Helper()
	// manvi/devcouncil -> manvi -> repo root
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "README.md")); err != nil {
		t.Fatalf("repo root %s has no README.md: %v", root, err)
	}
	return root
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return fmt.Sprintf("%s", b)
}

// agentSurfaceRegistry binds the work_* board tools to r, as the host does for
// the surface a model-driven session holds (cmd/manvi agentTools). The
// documented counts are that surface's: it is what `manvi tools` lists and what
// `manvi run` and the TUI offer. The store is a value with no database behind
// it, which is enough: building the catalogue reads nothing from it.
func agentSurfaceRegistry(r *Registry) *Registry {
	r.deps.Store = &store.Client{}
	r.deps.Work = &WorkBinding{}
	return r
}
