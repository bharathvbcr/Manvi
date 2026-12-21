package devcouncil

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The two invariants exercised in this file exist because `llm.local.
// core_tools_only` shipped violating both, and the violation was a dead end
// rather than a degradation.
//
// The flag drops every tool marked Extended. `devcouncil_policy_check_write`
// and `devcouncil_verify_task` were core but reached a lease check, and the
// only tool that takes a lease — `devcouncil_checkout_task` — was Extended. So
// the reduced surface offered two tools that could never succeed, and every
// refusal they produced named tools the model had not been given. Under the
// strict posture that closed the loop entirely: writes were refused for
// `task.absent`, the refusal pointed at `devcouncil_checkout_task`, and the
// only alternative it named was `devcouncil_request_override` — also removed.
//
// Both tests are written over the registry and over the package's own source
// rather than over a list of tool pairs, because a hand-written list is exactly
// what stops being true the next time a tool is added.

// coreNames is the set of tools a core-profile model can actually call.
func coreNames(f *fixture) map[string]bool {
	f.t.Helper()
	return schemaNames(f.pipe.CoreSchemas())
}

func schemaNames(schemas []llm.ToolSchema) map[string]bool {
	out := map[string]bool{}
	for _, s := range schemas {
		out[s.Name] = true
	}
	return out
}

func allNames(f *fixture) []string {
	f.t.Helper()
	var out []string
	for _, s := range f.pipe.Schemas() {
		out = append(out, s.Name)
	}
	sort.Strings(out)
	return out
}

// TestNoToolNamesAToolTheCoreProfileDoesNotOffer reads the package's own source
// for every tool name it puts in front of a model.
//
// A string literal naming a tool is only ever written here for one reason: to
// route an agent somewhere after a refusal. Naming a tool the agent has not
// been offered is worse than naming nothing — it sends the model to call
// something that will come back "unknown tool", and it does so at exactly the
// moment the model is already stuck.
//
// Definition sites are excluded: `schema("devcouncil_get_gaps", …)` declares a
// tool rather than referring to one, and an Extended tool is entitled to
// declare itself. Everything else is a reference, and every reference must
// resolve inside the smallest profile the harness offers.
func TestNoToolNamesAToolTheCoreProfileDoesNotOffer(t *testing.T) {
	f := newFixture(t)
	// devcouncil_load_skill is offered only in a repository with skills, and
	// every string that names it is shown only there too, so the references are
	// judged against a session opened in such a repository.
	addSkill(t, f.root, "present")
	f.reopenSession()
	core := coreNames(f)
	registered := schemaNames(f.pipe.Schemas())

	fset := token.NewFileSet()
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("listing the package source: %v", err)
	}
	for _, path := range sources {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", path, err)
		}

		// Definition sites: the first argument of every schema(...) call. A
		// tool is entitled to declare its own name whatever profile it is in.
		defined := map[token.Pos]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			call, isCall := n.(*ast.CallExpr)
			if !isCall || len(call.Args) == 0 {
				return true
			}
			if ident, isIdent := call.Fun.(*ast.Ident); !isIdent || ident.Name != "schema" {
				return true
			}
			if lit, isLit := call.Args[0].(*ast.BasicLit); isLit {
				defined[lit.Pos()] = true
			}
			return true
		})

		ast.Inspect(file, func(n ast.Node) bool {
			lit, isLit := n.(*ast.BasicLit)
			if !isLit || lit.Kind != token.STRING || defined[lit.Pos()] {
				return true
			}
			value, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			for _, name := range toolNamesIn(value) {
				line := fset.Position(lit.Pos()).Line
				if !registered[name] {
					t.Errorf("%s:%d names %q, which is not a registered tool", path, line, name)
					continue
				}
				if !core[name] {
					t.Errorf("%s:%d names %q, which the core profile does not offer; "+
						"a model running with llm.local.core_tools_only cannot call it",
						path, line, name)
				}
			}
			return true
		})
	}
}

// toolNamesIn pulls every devcouncil_* token out of a string, so a name
// embedded in a sentence is found as readily as one that is the whole literal.
func toolNamesIn(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		idx := strings.Index(s[i:], "devcouncil_")
		if idx < 0 {
			break
		}
		start := i + idx
		end := start
		for end < len(s) && (s[end] == '_' || (s[end] >= 'a' && s[end] <= 'z') || (s[end] >= 'A' && s[end] <= 'Z')) {
			end++
		}
		out = append(out, s[start:end])
		i = end
	}
	return out
}

// TestTheCoreProfileHasARouteOutOfEveryRefusal is the same invariant driven
// through the tools rather than read out of the source: take the posture that
// refuses the most, hold no lease, and check that nothing an agent is told
// mentions a tool it was not given.
//
// The measured failure this pins: under harness.posture=strict with
// core_tools_only on, devcouncil_write_file returned
// {"suggested_tool":"devcouncil_checkout_task", …} and
// devcouncil_policy_check_write returned "no task is checked out; call
// devcouncil_checkout_task first" — both naming a tool the flag had removed.
func TestTheCoreProfileHasARouteOutOfEveryRefusal(t *testing.T) {
	f := newFixture(t)
	core := coreNames(f)
	every := allNames(f)

	// No checkout: this is the state the flag leaves an agent in when it has
	// no way to leave it.
	for _, probe := range []struct {
		tool string
		args any
	}{
		{"devcouncil_policy_check_write", map[string]string{"path": "src/calc.go"}},
		{"devcouncil_write_file", map[string]string{"path": "docs/notes.md", "content": "x"}},
		{"devcouncil_verify_task", map[string]any{}},
	} {
		result := f.call(probe.tool, probe.args)
		for _, name := range every {
			if !strings.Contains(result.Text, name) || core[name] {
				continue
			}
			t.Errorf("%s named %q, which the core profile does not offer: %s",
				probe.tool, name, result.Text)
		}
	}
}

// attachNavigator gives the fixture a code-graph navigator, which is what
// registers devcouncil_code (core) and devcouncil_code_extended (Extended). The
// navigator only has to be reachable for the tools to be registered; nothing
// here runs it, because an extended kind is refused by the schema before the
// handler is reached.
func attachNavigator(t *testing.T, f *fixture) {
	t.Helper()
	devmapBin := filepath.Join(t.TempDir(), "devmap")
	if err := os.WriteFile(devmapBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	f.reg.deps.Map = devmap.New(devmapBin, f.root)
	f.reopenSession()
}

// offerOf is the offer a loop on surface puts on a step whose request carried
// schemas, by the rule agent.Loop applies (activationNote): activation never
// widens a core-only request, and otherwise a tool can be activated when the
// surface holds it registered and inactive.
func offerOf(surface *tools.Registry, schemas []llm.ToolSchema, coreOnly bool) tools.Offer {
	names := make([]string, 0, len(schemas))
	for _, s := range schemas {
		names = append(names, s.Name)
	}
	return tools.NewOffer(names, func(name string) bool {
		if coreOnly {
			return false
		}
		_, ok := surface.InactiveNote(name)
		return ok
	})
}

// refuseExtendedKind sends an extended kind to devcouncil_code on pipe, under
// the offer ctx carries, and returns the refusal.
func refuseExtendedKind(t *testing.T, ctx context.Context, pipe *tools.Registry, kind string) tools.Result {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"kind": kind})
	if err != nil {
		t.Fatal(err)
	}
	res := pipe.Run(ctx, tools.Call{ID: llm.CallID("route-" + kind), Name: "devcouncil_code", Arguments: raw})
	if !res.IsError || !res.SchemaError {
		t.Fatalf("devcouncil_code did not refuse extended kind %q as a schema error: %+v", kind, res)
	}
	if !strings.Contains(res.Text, "extended code-graph operation") || !strings.Contains(res.Text, joinKindsWithOr(coreCodeToolKinds())) {
		t.Errorf("devcouncil_code's refusal of %q no longer routes: it must call the kind extended and list the core kinds: %s", kind, res.Text)
	}
	return res
}

// TestCodeGraphRoutingNamesOnlyToolsTheCoreProfileOffers is the same invariant
// for the code graph, which the source scan above cannot judge: its fixture has
// no navigator, so neither code-graph tool is registered there, and the names
// of the tools a refusal routes to are taken from the step's offer at run time
// rather than written as literals the scan could read.
//
// With a navigator attached devcouncil_code is core, so its description and the
// refusal it gives an extended kind reach a model running under
// llm.local.core_tools_only. Neither may send that model to
// devcouncil_code_extended (Extended) or devcouncil_activate_tools
// (DynamicOnly), which that profile does not offer — whether the call carries
// the core profile's offer or, coming from outside the loop, no offer at all.
// The routing itself must survive: the refusal still says the kind is an
// extended operation and lists the kinds devcouncil_code does run.
func TestCodeGraphRoutingNamesOnlyToolsTheCoreProfileOffers(t *testing.T) {
	f := newFixture(t)
	attachNavigator(t, f)
	core := coreNames(f)
	every := allNames(f)
	if !core["devcouncil_code"] {
		t.Fatal("devcouncil_code is not core with a navigator attached; the fixture did not attach one")
	}
	if !slices.Contains(every, "devcouncil_code_extended") {
		t.Fatal("devcouncil_code_extended is not registered with a navigator attached")
	}
	namesOutsideCore := func(text string) []string {
		var out []string
		for _, name := range every {
			if !core[name] && strings.Contains(text, name) {
				out = append(out, name)
			}
		}
		return out
	}

	for _, s := range f.pipe.CoreSchemas() {
		if s.Name != "devcouncil_code" {
			continue
		}
		if names := namesOutsideCore(s.Description); len(names) > 0 {
			t.Errorf("devcouncil_code's description names %v, which the core profile does not offer: %s", names, s.Description)
		}
	}

	for _, ctx := range []struct {
		name string
		ctx  context.Context
	}{
		{"no offer", t.Context()},
		{"core offer", tools.WithOffer(t.Context(), offerOf(f.pipe, f.pipe.CoreSchemas(), true))},
	} {
		for _, kind := range extendedCodeToolKinds() {
			res := refuseExtendedKind(t, ctx.ctx, f.pipe, kind)
			if names := namesOutsideCore(res.Text); len(names) > 0 {
				t.Errorf("%s: devcouncil_code's refusal of %q names %v, which the core profile does not offer: %s", ctx.name, kind, names, res.Text)
			}
		}
	}
}

// TestCodeGraphRefusalNamesExactlyTheToolsEachProfileOffers drives
// devcouncil_code's refusal of every extended kind through the three tool
// profiles a session can run under, each built the way the turn loop builds it
// (harnessrun.BuildTurnSurface, agent.Loop.schemas), and asserts exactly which
// tool names the refusal carries:
//
//   - core_tools_only offers neither devcouncil_code_extended nor the
//     activation tool, so the refusal names only devcouncil_code;
//   - the full static set offers devcouncil_code_extended but never the
//     DynamicOnly activation tool, so the refusal names the extended tool and
//     not the activation tool;
//   - dynamic loading offers the activation tool and leaves the extended tool
//     inactive, so the refusal says to activate the extended tool through it;
//     once activated, the extended tool is offered and is named on its own;
//     and on a dynamic surface that does not hold the extended tool at all (a
//     sub-agent role whose allowed_tools leave it out), activation cannot
//     reach it, so the refusal names neither.
func TestCodeGraphRefusalNamesExactlyTheToolsEachProfileOffers(t *testing.T) {
	f := newFixture(t)
	attachNavigator(t, f)
	const (
		code     = "devcouncil_code"
		extended = "devcouncil_code_extended"
	)

	coreSurface := f.pipe.Subset(func(tl tools.Tool) bool {
		return !tl.Extended && tl.Schema.Name != tools.SearchToolName && tl.Schema.Name != tools.ActivateToolName
	})
	coreSurface.SetDynamicMode(false)

	fullSurface := f.pipe.Subset(func(tools.Tool) bool { return true })
	fullSurface.SetDynamicMode(false)

	dynamicSurface := f.pipe.Subset(func(tools.Tool) bool { return true })
	dynamicSurface.SyncToolProfile(tools.ProfileMinimal)

	activatedSurface := f.pipe.Subset(func(tools.Tool) bool { return true })
	activatedSurface.SyncToolProfile(tools.ProfileMinimal)
	if _, err := activatedSurface.Activate(extended); err != nil {
		t.Fatalf("activating %s: %v", extended, err)
	}

	// A sub-agent's role surface narrows the registry by name (allowed_tools),
	// so it can keep devcouncil_code and the activation tool and drop the
	// extended tool.
	strandedSurface := f.pipe.Subset(func(tl tools.Tool) bool { return tl.Schema.Name != extended })
	strandedSurface.SyncToolProfile(tools.ProfileMinimal)

	profiles := []struct {
		name    string
		surface *tools.Registry
		offered []llm.ToolSchema
		offer   tools.Offer
		want    []string
	}{
		{name: "core_tools_only", surface: coreSurface, offered: coreSurface.CoreSchemas(), want: []string{code}},
		{name: "full_static", surface: fullSurface, offered: fullSurface.ActiveSchemas(), want: []string{code, extended}},
		{name: "dynamic_loading", surface: dynamicSurface, offered: dynamicSurface.ActiveSchemas(), want: []string{code, extended, tools.ActivateToolName}},
		{name: "dynamic_loading_after_activation", surface: activatedSurface, offered: activatedSurface.ActiveSchemas(), want: []string{code, extended}},
		{name: "dynamic_loading_without_the_extended_tool", surface: strandedSurface, offered: strandedSurface.ActiveSchemas(), want: []string{code}},
	}
	for i := range profiles {
		profiles[i].offer = offerOf(profiles[i].surface, profiles[i].offered, profiles[i].name == "core_tools_only")
	}

	// The surfaces are what the profiles claim to be, so the assertions below
	// are about routing and not about a fixture that drifted.
	for _, p := range profiles {
		offered := schemaNames(p.offered)
		if !offered[code] {
			t.Fatalf("%s: %s is not offered; it is core whenever a navigator is attached", p.name, code)
		}
	}
	for _, check := range []struct {
		profile string
		offered map[string]bool
		name    string
		want    bool
	}{
		{"core_tools_only", schemaNames(profiles[0].offered), extended, false},
		{"core_tools_only", schemaNames(profiles[0].offered), tools.ActivateToolName, false},
		{"full_static", schemaNames(profiles[1].offered), extended, true},
		{"full_static", schemaNames(profiles[1].offered), tools.ActivateToolName, false},
		{"dynamic_loading", schemaNames(profiles[2].offered), extended, false},
		{"dynamic_loading", schemaNames(profiles[2].offered), tools.ActivateToolName, true},
		{"dynamic_loading_after_activation", schemaNames(profiles[3].offered), extended, true},
		{"dynamic_loading_without_the_extended_tool", schemaNames(profiles[4].offered), tools.ActivateToolName, true},
	} {
		if check.offered[check.name] != check.want {
			t.Fatalf("%s offers %s = %v, want %v; the surface is not the profile this test means", check.profile, check.name, check.offered[check.name], check.want)
		}
	}

	for _, p := range profiles {
		t.Run(p.name, func(t *testing.T) {
			ctx := tools.WithOffer(t.Context(), p.offer)
			want := slices.Clone(p.want)
			sort.Strings(want)
			for _, kind := range extendedCodeToolKinds() {
				res := refuseExtendedKind(t, ctx, p.surface, kind)
				got := toolNamesIn(res.Text)
				sort.Strings(got)
				got = slices.Compact(got)
				if !slices.Equal(got, want) {
					t.Errorf("refusal of %q names %v, want exactly %v: %s", kind, got, want, res.Text)
				}
				offered := schemaNames(p.offered)
				for _, name := range got {
					if !offered[name] && !p.offer.CanActivate(name) {
						t.Errorf("refusal of %q names %s, which %s neither offers nor can activate: %s", kind, name, p.name, res.Text)
					}
				}
			}
		})
	}
}

// TestPolicyCheckAnswersWhatTheWriteWouldAnswer is the disagreement underneath
// the dead end.
//
// devcouncil_policy_check_write exists to preview devcouncil_write_file without
// performing it, so the two must reach the same verdict from the same state.
// They did not: the write asked the gate with a nil task and let the posture
// decide, while the preview refused up front on the missing lease. Under the
// shipped dev posture — and under yolo, whose entire meaning is that the gate is
// not containing the agent — the write succeeded and the preview reported a
// hard stop for the same path. An agent that trusts the cheaper call is told
// the work is impossible when it is not.
func TestPolicyCheckAnswersWhatTheWriteWouldAnswer(t *testing.T) {
	for _, posture := range []string{flags.PostureDev, flags.PostureStrict, flags.PostureYolo} {
		t.Run(posture, func(t *testing.T) {
			f := newFixtureWith(t, map[string]string{flags.HarnessPosture: posture})

			// A preview that answers "no" is still an answer, so the two are
			// compared on their verdict rather than on IsError: what the
			// preview reports as `allowed` must be what the write then does.
			preview := f.call("devcouncil_policy_check_write", map[string]string{"path": "docs/notes.md"})
			if preview.IsError {
				t.Fatalf("the preview could not answer at all: %s", preview.Text)
			}
			var verdict struct {
				Allowed *bool `json:"allowed"`
			}
			if err := json.Unmarshal([]byte(preview.Text), &verdict); err != nil || verdict.Allowed == nil {
				t.Fatalf("the preview returned no verdict to compare: %v (%q)", err, preview.Text)
			}

			write := f.call("devcouncil_write_file", map[string]string{
				"path": "docs/notes.md", "content": "x",
			})
			if *verdict.Allowed == write.IsError {
				t.Fatalf("preview said allowed=%v but the write %s;\n  preview: %s\n  write:   %s",
					*verdict.Allowed,
					map[bool]string{true: "was refused", false: "succeeded"}[write.IsError],
					preview.Text, write.Text)
			}
		})
	}
}

// TestEveryProfileIsClosedUnderItsPrerequisites is the structural half.
//
// A tool declares what it needs through tools.Tool.Requires, and a profile that
// offers the tool must offer what it needs. Declaring it in the registry is
// what keeps this true as tools are added: a new tool that reaches held() says
// so once, and any profile that would strand it fails here rather than in front
// of a model.
func TestEveryProfileIsClosedUnderItsPrerequisites(t *testing.T) {
	f := newFixture(t)
	for _, profile := range []struct {
		label   string
		schemas []llm.ToolSchema
	}{
		{"all tools", f.pipe.Schemas()},
		{"core", f.pipe.CoreSchemas()},
	} {
		for _, gap := range f.pipe.UnsatisfiedIn(profile.schemas) {
			t.Errorf("%s profile: %s", profile.label, gap)
		}
	}
	// And a prerequisite naming a tool that does not exist is a typo that would
	// otherwise be invisible until the profile happened to omit it.
	if gaps := f.pipe.UnsatisfiedIn(f.pipe.Schemas()); len(gaps) != 0 {
		t.Errorf("the full surface cannot be missing anything: %v", gaps)
	}
}
