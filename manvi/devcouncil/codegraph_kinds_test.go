package devcouncil

import (
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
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
