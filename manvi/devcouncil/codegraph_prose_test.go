package devcouncil

import (
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

const leakMarker = "ZQ97LEAK_marker"

func refuseSecretsDir(path string) string {
	if strings.HasPrefix(path, "secrets/") {
		return "path.secret_read"
	}
	return ""
}

// A refused receiver's text must be removed by the read gate without rewriting
// any path keys.
func TestCodeGraphNeverRewritesAPathKeyAndStillJudgesIt(t *testing.T) {
	raw := []byte(`{"unresolved_namesakes":{"sites":[` +
		`{"callee_name":"load","receiver":"config","source_file":"secrets/site.go"},` +
		`{"callee_name":"open","receiver":"secrets","source_file":"secrets/site2.go"}]},` +
		`"items":[{"file_path":"src/config.rs","path":"src/config.rs","signature":"fn ok()"},` +
		`{"file_path":"secrets/vault.go","source":"` + leakMarker + `"},` +
		`{"path":"secrets/vault.go","source_span":"` + leakMarker + `"},` +
		`{"source_file":"secrets/vault.go","value":"` + leakMarker + `"}]}`)
	out, withheld, err := withholdGraphSources(raw, refuseSecretsDir)
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if strings.Contains(text, leakMarker) {
		t.Errorf("source from a refused path passed the gate: %s", text)
	}
	// Two refused receivers, plus source, source_span and value.
	if withheld.total() != 5 {
		t.Errorf("withheld %d fields, want 5: %s", withheld, text)
	}
	for _, path := range []string{"src/config.rs", "secrets/vault.go"} {
		if !strings.Contains(text, path) {
			t.Errorf("path %q was rewritten: %s", path, text)
		}
	}
	for _, mangled := range []string{"[withheld]/vault.go", "src/[withheld].rs"} {
		if strings.Contains(text, mangled) {
			t.Errorf("a path key was rewritten into %q: %s", mangled, text)
		}
	}
}

func decodeAny(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// Every key in devmap.ContentBearingKeys is withheld on refused or unattributed
// objects, while evidence.source provenance tokens and structured completeness
// records pass through intact.
func TestCodeGraphEnforcesSharedContentBearingKeysAndPassesCompleteness(t *testing.T) {
	for _, key := range devmap.ContentBearingKeys {
		raw := []byte(`{"items":[{"file_path":"secrets/s.go","` + key + `":"` + leakMarker + `"}]}`)
		out, withheld, err := withholdGraphSources(raw, refuseSecretsDir)
		if err != nil {
			t.Fatalf("key %s: %v", key, err)
		}
		if strings.Contains(string(out), leakMarker) || withheld.total() != 1 {
			t.Errorf("key %s leaked or was not counted (withheld=%d): %s", key, withheld.total(), out)
		}
	}

	// evidence.source provenance passes; structured completeness passes intact.
	raw := []byte(`{"items":[{"file_path":"secrets/s.go","evidence":{"source":"Resolver"}}],` +
		`"completeness":[{"code":"unresolved_call_sites","count":3,"at_least":true,"callee_names":["run"]}]}`)
	out, withheld, err := withholdGraphSources(raw, refuseSecretsDir)
	if err != nil {
		t.Fatal(err)
	}
	if withheld.total() != 0 {
		t.Errorf("withheld = %d, want 0 for provenance and structured completeness: %s", withheld.total(), out)
	}
	if !strings.Contains(string(out), `"unresolved_call_sites"`) || !strings.Contains(string(out), `"Resolver"`) {
		t.Errorf("structured completeness or provenance was altered: %s", out)
	}
}

// A readable definition's identity and content keys pass through untouched.
func TestCodeGraphLeavesIdentityAndContentKeysAlone(t *testing.T) {
	raw := []byte(`{"items":[{"id":"manvi/devcouncil/codegraph.go:codeQuery",` +
		`"symbol_name":"codeQuery","qualified_name":"devcouncil.codeQuery",` +
		`"name":"CallSiteNote","file_path":"src/a.go",` +
		`"signature":"func codeQuery() string",` +
		`"source":"// describes call sites\nfunc f() {}","nodes":["CallSite","the call sites"]}]}`)
	out, withheld, err := withholdGraphSources(raw, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if withheld.total() != 0 {
		t.Errorf("withheld = %d, want 0 for a readable definition: %s", withheld.total(), out)
	}
	if !reflect.DeepEqual(decodeAny(t, out), decodeAny(t, raw)) {
		t.Errorf("answer changed:\n got %s\nwant %s", out, raw)
	}
}

func TestGraphWithheldNotes(t *testing.T) {
	got := strings.Join(graphWithheld{excerpts: 2}.notes(), "|")
	want := "2 source excerpt(s) withheld by the read gate"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if n := (graphWithheld{}).notes(); len(n) != 0 {
		t.Errorf("a clean answer carries a note: %q", n)
	}
}
