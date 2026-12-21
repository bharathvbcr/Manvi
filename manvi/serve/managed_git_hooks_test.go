package serve

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func TestParseManagedGitHooksPath(t *testing.T) {
	if got, err := parseManagedGitHooksPath(nil); err != nil || got != "" {
		t.Fatalf("parseManagedGitHooksPath(nil) = (%q, %v), want (\"\", nil)", got, err)
	}
	if got, err := parseManagedGitHooksPath(json.RawMessage("null")); err != nil || got != "" {
		t.Fatalf("parseManagedGitHooksPath(null) = (%q, %v), want (\"\", nil)", got, err)
	}
	if got, err := parseManagedGitHooksPath(json.RawMessage(`""`)); err != nil || got != "" {
		t.Fatalf("parseManagedGitHooksPath(empty) = (%q, %v), want (\"\", nil)", got, err)
	}

	abs := filepath.Join(t.TempDir(), "waylode-hooks")
	raw, err := json.Marshal(abs)
	if err != nil {
		t.Fatal(err)
	}
	if got, perr := parseManagedGitHooksPath(raw); perr != nil || got != abs {
		t.Fatalf("parseManagedGitHooksPath(%q) = (%q, %v), want (%q, nil)", abs, got, perr, abs)
	}

	badNewline, err := json.Marshal(filepath.Join(t.TempDir(), "bad\nhooks"))
	if err != nil {
		t.Fatal(err)
	}
	badNul, err := json.Marshal(filepath.Join(t.TempDir(), "bad\x00hooks"))
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []json.RawMessage{json.RawMessage(`123`), json.RawMessage(`"relative/hooks"`), badNewline, badNul} {
		if got, perr := parseManagedGitHooksPath(bad); perr == nil {
			t.Fatalf("parseManagedGitHooksPath(%s) = %q, want error", string(bad), got)
		}
	}
}

func TestHelloAdvertisesGitHooksPathCapability(t *testing.T) {
	runner := &ManagedRunner{}
	srv := New(io.Discard, Options{
		Posture: PostureHost,
		Modules: []Module{MaviModule{Managed: runner}},
	})
	if srv.configErr != nil {
		t.Fatalf("server configErr: %v", srv.configErr)
	}
	rawRes, wireErr := srv.hello(json.RawMessage(`{"protocol":1,"host":"waylode"}`))
	if wireErr != nil {
		t.Fatalf("hello failed: %+v", wireErr)
	}
	res, ok := rawRes.(HelloResult)
	if !ok {
		t.Fatalf("hello result type = %T, want HelloResult", rawRes)
	}
	if !slices.Contains(res.ManagedCapabilities, "git_hooks_path") {
		t.Fatalf("hello.managed_capabilities missing git_hooks_path: %v", res.ManagedCapabilities)
	}
}

func TestManagedPrepareParamsGitHooksPathMatchesContractSchema(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatalf("read %s: %v", contractPath, err)
	}
	if got, want := ContractDigest(), contractDigestHex(raw); got != want {
		t.Fatalf("ContractDigest() = %q, want %q", got, want)
	}
	var parsed serveContract
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal %s: %v", contractPath, err)
	}
	wantBytes, err := json.MarshalIndent(describeType(reflect.TypeFor[ManagedPrepareParams]()), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, err := json.MarshalIndent(parsed.Types["ManagedPrepareParams"], "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("ManagedPrepareParams in %s does not match Go type:\ngot:\n%s\nwant:\n%s", contractPath, gotBytes, wantBytes)
	}
}
