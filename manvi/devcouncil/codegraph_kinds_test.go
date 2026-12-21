package devcouncil

import (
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

	t.Run("extended kinds sent to devcouncil_code point to devcouncil_code_extended and devcouncil_activate_tools", func(t *testing.T) {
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
				res := reg.Run(t.Context(), tools.Call{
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
				if !strings.Contains(res.Text, "devcouncil_code_extended") {
					t.Errorf("kind %q: error %q missing devcouncil_code_extended hint", kind, res.Text)
				}
				if !strings.Contains(res.Text, "devcouncil_activate_tools") {
					t.Errorf("kind %q: error %q missing devcouncil_activate_tools hint", kind, res.Text)
				}
			})
		}
	})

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
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := reg.Run(t.Context(), tools.Call{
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

func TestCodeToolDescriptionMentionsExtendedWithinBudget(t *testing.T) {
	var r Registry
	coreTool := r.codeTool()
	if !strings.Contains(coreTool.Schema.Description, "devcouncil_code_extended") {
		t.Errorf("devcouncil_code description %q missing devcouncil_code_extended pointer", coreTool.Schema.Description)
	}
	if !strings.Contains(coreTool.Schema.Description, "devcouncil_activate_tools") {
		t.Errorf("devcouncil_code description %q missing devcouncil_activate_tools pointer", coreTool.Schema.Description)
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
	for _, kind := range []string{"routes", "clones", "repo_map", "dead", "no_such_kind"} {
		t.Run(kind, func(t *testing.T) {
			_, err := codeQueryFor(kind, "Foo", "", nil, 0, 0)
			if err == nil {
				t.Fatalf("codeQueryFor(%q) unexpectedly succeeded", kind)
			}
			msg := err.Error()
			if !strings.Contains(msg, wantCoreList) {
				t.Errorf("codeQueryFor(%q) error %q missing canonical core kinds %q", kind, msg, wantCoreList)
			}
			if !strings.Contains(msg, "devcouncil_code_extended") {
				t.Errorf("codeQueryFor(%q) error %q missing devcouncil_code_extended pointer", kind, msg)
			}
			if strings.Contains(msg, "blast, suspects, skeleton") {
				t.Errorf("codeQueryFor(%q) error %q still contains hardcoded 11-kind list", kind, msg)
			}
		})
	}
}
