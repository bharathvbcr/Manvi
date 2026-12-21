package devcouncil

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// devcouncil_code_extended's kind enum, its refusal text and the kinds the
// handler accepts are one list (devmapext's, then dead), so a kind added in
// devmapext — #506's repo_map is the next — is advertised and accepted
// without a second edit here that could be missed.
func TestExtendedCodeKindEnumHasOneSource(t *testing.T) {
	var r Registry
	var doc struct {
		Properties struct {
			Kind struct {
				Enum []string `json:"enum"`
			} `json:"kind"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(r.codeExtendedTool().Schema.InputSchema, &doc); err != nil {
		t.Fatalf("decoding the devcouncil_code_extended schema: %v", err)
	}
	var want []string
	for _, k := range devmapext.ExtendedKinds() {
		want = append(want, string(k))
	}
	want = append(want, codeDeadKind)
	if !slices.Equal(doc.Properties.Kind.Enum, want) {
		t.Fatalf("schema kind enum = %v, want devmapext.ExtendedKinds() then dead: %v", doc.Properties.Kind.Enum, want)
	}
	for _, k := range devmapext.ExtendedKinds() {
		if !devmapext.IsExtendedKind(k) || !isExtendedCodeKind(string(k)) {
			t.Errorf("kind %q is advertised but not accepted", k)
		}
	}
	res := r.codeExtendedQuery(t.Context(), callOf(t, map[string]any{"kind": "no_such_kind"}))
	if !res.IsError {
		t.Fatalf("an unknown kind was accepted: %s", res.Text)
	}
	if !strings.Contains(res.Text, joinKindsWithOr(want)) {
		t.Errorf("refusal %q does not list the advertised kinds", res.Text)
	}
}

func TestCodeToolValidationRouting(t *testing.T) {
	var r Registry
	reg := tools.NewRegistry(bus.New())
	if err := reg.Register(r.codeTool()); err != nil {
		t.Fatalf("register devcouncil_code: %v", err)
	}
	if err := reg.Register(r.codeExtendedTool()); err != nil {
		t.Fatalf("register devcouncil_code_extended: %v", err)
	}

	// devcouncil_code is core, so its refusal of an extended kind reaches every
	// profile, and the tools it may name are the ones the step offered: #848's
	// hint (activate devcouncil_code_extended via devcouncil_activate_tools)
	// under dynamic loading, the extended tool alone in the full static set,
	// and neither under core_tools_only or from a caller outside the loop
	// (TestCodeGraphRefusalNamesExactlyTheToolsEachProfileOffers drives the
	// same rule through the profiles' real surfaces).
	for _, profile := range []struct {
		name         string
		ctx          func(*testing.T) context.Context
		wantExtended bool
		wantActivate bool
	}{
		{
			name: "dynamic loading",
			ctx: func(t *testing.T) context.Context {
				return tools.WithOffer(t.Context(), tools.NewOffer([]string{"devcouncil_code", tools.ActivateToolName}, func(string) bool { return true }))
			},
			wantExtended: true, wantActivate: true,
		},
		{
			name: "full static",
			ctx: func(t *testing.T) context.Context {
				return tools.WithOffer(t.Context(), tools.NewOffer([]string{"devcouncil_code", "devcouncil_code_extended"}, nil))
			},
			wantExtended: true,
		},
		{
			name: "core_tools_only",
			ctx: func(t *testing.T) context.Context {
				return tools.WithOffer(t.Context(), tools.NewOffer([]string{"devcouncil_code"}, nil))
			},
		},
		{
			name: "no offer",
			ctx:  func(t *testing.T) context.Context { return t.Context() },
		},
	} {
		t.Run("extended kinds sent to devcouncil_code point to the tools "+profile.name+" offers", func(t *testing.T) {
			for _, kind := range extendedCodeToolKinds() {
				t.Run(kind, func(t *testing.T) {
					args := map[string]any{"kind": kind}
					if kind == "clones" {
						args["file"] = "pkg/a.go"
					}
					raw, err := json.Marshal(args)
					if err != nil {
						t.Fatal(err)
					}
					res := reg.Run(profile.ctx(t), tools.Call{
						ID:        llm.CallID("ext-" + kind),
						Name:      "devcouncil_code",
						Arguments: raw,
					})
					if !res.IsError || !res.SchemaError {
						t.Fatalf("kind %q: expected IsError=true SchemaError=true, got %+v", kind, res)
					}
					if res.Blocked || res.Rule != "" {
						t.Fatalf("kind %q: expected Blocked=false Rule=\"\", got %+v", kind, res)
					}
					if !strings.Contains(res.Text, "kind \""+kind+"\" is an extended code-graph operation") ||
						!strings.Contains(res.Text, joinKindsWithOr(coreCodeToolKinds())) {
						t.Errorf("kind %q: error %q does not route: it must call the kind extended and list the core kinds", kind, res.Text)
					}
					if got := strings.Contains(res.Text, "devcouncil_code_extended"); got != profile.wantExtended {
						t.Errorf("kind %q: error %q names devcouncil_code_extended = %v, want %v", kind, res.Text, got, profile.wantExtended)
					}
					if got := strings.Contains(res.Text, "devcouncil_activate_tools"); got != profile.wantActivate {
						t.Errorf("kind %q: error %q names devcouncil_activate_tools = %v, want %v", kind, res.Text, got, profile.wantActivate)
					}
					if !profile.wantExtended && !strings.Contains(res.Text, extendedKindsElsewhere) {
						t.Errorf("kind %q: error %q names no tool and does not say where extended operations run", kind, res.Text)
					}
				})
			}
		})
	}

	t.Run("core kinds sent to devcouncil_code_extended point to devcouncil_code", func(t *testing.T) {
		for _, kind := range []string{"explore", "impact", "trace", "affected", "ask_evidence"} {
			t.Run(kind, func(t *testing.T) {
				args := map[string]any{"kind": kind, "query": "Foo"}
				if kind == "trace" {
					args["to"] = "Bar"
				}
				raw, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				res := reg.Run(t.Context(), tools.Call{
					ID:        llm.CallID("core-" + kind),
					Name:      "devcouncil_code_extended",
					Arguments: raw,
				})
				if !res.IsError || !res.SchemaError {
					t.Fatalf("kind %q: expected IsError=true SchemaError=true, got %+v", kind, res)
				}
				if res.Blocked || res.Rule != "" {
					t.Fatalf("kind %q: expected Blocked=false Rule=\"\", got %+v", kind, res)
				}
				// Ensure the message specifically directs to devcouncil_code (not just mentioning devcouncil_code_extended).
				withoutExt := strings.ReplaceAll(res.Text, "devcouncil_code_extended", "")
				if !strings.Contains(withoutExt, "devcouncil_code") {
					t.Errorf("kind %q: error %q does not direct agent to devcouncil_code", kind, res.Text)
				}
			})
		}
	})

	t.Run("non-kind validation errors preserve standard schema error output", func(t *testing.T) {
		cases := []struct {
			name string
			tool string
			raw  string
		}{
			{"core out-of-range depth", "devcouncil_code", `{"kind":"explore","query":"Foo","depth":99}`},
			{"core out-of-range budget", "devcouncil_code", `{"kind":"explore","query":"Foo","budget":999999}`},
			{"core unknown field", "devcouncil_code", `{"kind":"explore","query":"Foo","bogus":true}`},
			{"core unknown kind", "devcouncil_code", `{"kind":"not_a_real_kind"}`},
			{"core invalid JSON", "devcouncil_code", `{"kind":`},
			{"extended out-of-range depth", "devcouncil_code_extended", `{"kind":"routes","depth":99}`},
			{"extended unknown field", "devcouncil_code_extended", `{"kind":"routes","bogus":true}`},
		}
		// Under dynamic loading, where the activation hint is allowed, it still
		// belongs only to the kind-routing refusal.
		dynamic := tools.NewOffer([]string{"devcouncil_code", tools.ActivateToolName}, func(string) bool { return true })
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := reg.Run(tools.WithOffer(t.Context(), dynamic), tools.Call{
					ID:        llm.CallID(tc.name),
					Name:      tc.tool,
					Arguments: []byte(tc.raw),
				})
				if !res.IsError || !res.SchemaError {
					t.Fatalf("expected IsError=true SchemaError=true, got %+v", res)
				}
				if res.Blocked || res.Rule != "" {
					t.Fatalf("expected Blocked=false Rule=\"\", got %+v", res)
				}
				if strings.Contains(res.Text, "devcouncil_activate_tools") {
					t.Errorf("non-kind error unexpectedly returned activation hint: %q", res.Text)
				}
			})
		}
	})
}

// devcouncil_code's description is built once, at registration, and the same
// bytes reach every profile: only devcouncil_batch's description is projected
// per profile, and in dynamic mode bootstrap schemas are kept byte-stable
// across activations for the prompt cache. So the pointer to the extended
// operations has to hold in the smallest profile, core_tools_only, which
// offers neither devcouncil_code_extended nor devcouncil_activate_tools; it
// names neither, and the refusal of an extended kind (which does see the
// step's offer) is where the tools are named.
func TestCodeToolDescriptionMentionsExtendedWithinBudget(t *testing.T) {
	var r Registry
	coreTool := r.codeTool()
	if !strings.Contains(coreTool.Schema.Description, extendedKindsElsewhere) {
		t.Errorf("devcouncil_code description %q missing the pointer to extended operations", coreTool.Schema.Description)
	}
	for _, absent := range []string{"devcouncil_code_extended", "devcouncil_activate_tools"} {
		if strings.Contains(coreTool.Schema.Description, absent) {
			t.Errorf("devcouncil_code description %q names %s, which the core profile does not offer", coreTool.Schema.Description, absent)
		}
	}
	totalBytes := len(coreTool.Schema.Description) + len(coreTool.Schema.InputSchema)
	if totalBytes >= 2379/2 {
		t.Errorf("devcouncil_code schema size = %d bytes, want < %d bytes", totalBytes, 2379/2)
	}
}

func TestCoreCodeKindEnumHasOneSource(t *testing.T) {
	var r Registry
	var doc struct {
		Properties struct {
			Kind struct {
				Enum []string `json:"enum"`
			} `json:"kind"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(r.codeTool().Schema.InputSchema, &doc); err != nil {
		t.Fatalf("decoding the devcouncil_code schema: %v", err)
	}
	want := coreCodeToolKinds()
	if !slices.Equal(doc.Properties.Kind.Enum, want) {
		t.Fatalf("devcouncil_code schema kind enum = %v, want coreCodeToolKinds(): %v", doc.Properties.Kind.Enum, want)
	}
	for _, k := range want {
		if !isCoreCodeKind(k) {
			t.Errorf("core kind %q is advertised but not recognized by isCoreCodeKind", k)
		}
	}
}

func TestCodeQueryForUsesDynamicCoreKindsWithoutHardcodedExtendedList(t *testing.T) {
	wantCoreList := joinKindsWithOr(coreCodeToolKinds())
	// #848's pointer to devcouncil_code_extended holds wherever the model can
	// reach that tool; where it cannot (core_tools_only, or no offer), the
	// error names neither tool and says only where the operations live.
	for _, route := range []struct {
		name         string
		route        extendedRoute
		wantExtended bool
		wantActivate bool
	}{
		{"dynamic loading", extendedActivatable, true, true},
		{"full static", extendedOffered, true, false},
		{"core_tools_only", extendedUnreachable, false, false},
	} {
		for _, kind := range []string{"routes", "clones", "repo_map", "dead", "no_such_kind"} {
			t.Run(route.name+"/"+kind, func(t *testing.T) {
				_, err := codeQueryFor(route.route, kind, "Foo", "", nil, 0, 0)
				if err == nil {
					t.Fatalf("codeQueryFor(%q) unexpectedly succeeded", kind)
				}
				msg := err.Error()
				if !strings.Contains(msg, wantCoreList) {
					t.Errorf("codeQueryFor(%q) error %q missing canonical core kinds %q", kind, msg, wantCoreList)
				}
				if got := strings.Contains(msg, "devcouncil_code_extended"); got != route.wantExtended {
					t.Errorf("codeQueryFor(%q) error %q names devcouncil_code_extended = %v, want %v", kind, msg, got, route.wantExtended)
				}
				if got := strings.Contains(msg, "devcouncil_activate_tools"); got != route.wantActivate {
					t.Errorf("codeQueryFor(%q) error %q names devcouncil_activate_tools = %v, want %v", kind, msg, got, route.wantActivate)
				}
				if !route.wantExtended && !strings.Contains(msg, extendedKindsElsewhere) {
					t.Errorf("codeQueryFor(%q) error %q names no tool and does not say where extended operations run", kind, msg)
				}
				if strings.Contains(msg, "blast, suspects, skeleton") {
					t.Errorf("codeQueryFor(%q) error %q still contains hardcoded 11-kind list", kind, msg)
				}
			})
		}
	}
}
