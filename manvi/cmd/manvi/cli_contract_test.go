package main

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/contract"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	cliVersionSchemaPath = "../../../contracts/cli.version.schema.json"
	cliUseSchemaPath     = "../../../contracts/cli.use.schema.json"
)

func compileDraft202012Schema(t *testing.T, schemaPath string, raw []byte) *jsonschema.Schema {
	t.Helper()
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal %s: %v", schemaPath, err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(schemaPath, doc); err != nil {
		t.Fatalf("add schema resource %s: %v", schemaPath, err)
	}
	compiled, err := c.Compile(schemaPath)
	if err != nil {
		t.Fatalf("compile Draft 2020-12 schema %s: %v", schemaPath, err)
	}
	return compiled
}

func assertValidAgainstSchema(t *testing.T, compiled *jsonschema.Schema, payload []byte) {
	t.Helper()
	var instance any
	if err := json.Unmarshal(payload, &instance); err != nil {
		t.Fatalf("unmarshal CLI JSON output %q: %v", string(payload), err)
	}
	if err := compiled.Validate(instance); err != nil {
		t.Fatalf("CLI JSON output failed schema validation:\noutput: %s\nerror:  %v", string(payload), err)
	}
}

func TestCLIVersionSchemaMatchesGoTypeAndRealOutput(t *testing.T) {
	schema, err := contract.GenerateJSONSchema(reflect.TypeFor[versionReport](), contract.SchemaMetadata{
		ID:          "https://manvi.local/contracts/cli.version.schema.json",
		Title:       "manvi version --json",
		Description: "Generated from versionReport in manvi/cmd/manvi/version.go by TestCLIVersionSchemaMatchesGoTypeAndRealOutput; regenerate with MANVI_UPDATE_CONTRACT=1. Additive-only contract.",
	})
	if err != nil {
		t.Fatal(err)
	}
	want, err := contract.MarshalJSONSchema(schema)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("MANVI_UPDATE_CONTRACT") == "1" {
		if err := os.WriteFile(cliVersionSchemaPath, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(cliVersionSchemaPath)
	if err != nil {
		t.Fatalf("read %s: %v (regenerate with MANVI_UPDATE_CONTRACT=1)", cliVersionSchemaPath, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s no longer matches versionReport in manvi/cmd/manvi/version.go.\n"+
			"Regenerate: MANVI_UPDATE_CONTRACT=1 CGO_ENABLED=0 go test ./cmd/manvi -run TestCLIVersionSchemaMatchesGoTypeAndRealOutput", cliVersionSchemaPath)
	}

	compiled := compileDraft202012Schema(t, cliVersionSchemaPath, got)

	var plain bytes.Buffer
	if err := writeVersionJSON(&plain, nil); err != nil {
		t.Fatalf("writeVersionJSON(nil): %v", err)
	}
	assertValidAgainstSchema(t, compiled, plain.Bytes())

	var withUpdate bytes.Buffer
	if err := writeVersionJSON(&withUpdate, &updateReport{
		Status:      updateUpToDate,
		Current:     "v1.0.0",
		Latest:      "v1.0.0",
		URL:         "https://github.com/bharathvbcr/Manvi/releases/tag/v1.0.0",
		SkippedTags: 1,
		Source:      "github",
	}); err != nil {
		t.Fatalf("writeVersionJSON(update): %v", err)
	}
	assertValidAgainstSchema(t, compiled, withUpdate.Bytes())
}

func TestCLIUseSchemaMatchesGoTypeAndRealOutput(t *testing.T) {
	schema, err := contract.GenerateJSONSchema(reflect.TypeFor[useStatus](), contract.SchemaMetadata{
		ID:          "https://manvi.local/contracts/cli.use.schema.json",
		Title:       "manvi use --json",
		Description: "Generated from useStatus in manvi/cmd/manvi/use.go by TestCLIUseSchemaMatchesGoTypeAndRealOutput; regenerate with MANVI_UPDATE_CONTRACT=1. Additive-only contract.",
	})
	if err != nil {
		t.Fatal(err)
	}
	want, err := contract.MarshalJSONSchema(schema)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("MANVI_UPDATE_CONTRACT") == "1" {
		if err := os.WriteFile(cliUseSchemaPath, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(cliUseSchemaPath)
	if err != nil {
		t.Fatalf("read %s: %v (regenerate with MANVI_UPDATE_CONTRACT=1)", cliUseSchemaPath, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s no longer matches useStatus in manvi/cmd/manvi/use.go.\n"+
			"Regenerate: MANVI_UPDATE_CONTRACT=1 CGO_ENABLED=0 go test ./cmd/manvi -run TestCLIUseSchemaMatchesGoTypeAndRealOutput", cliUseSchemaPath)
	}

	compiled := compileDraft202012Schema(t, cliUseSchemaPath, got)

	h := newUseHarness(t)
	out, err := h.run(t, "--json")
	if err != nil {
		t.Fatalf("manvi use --json: %v", err)
	}
	assertValidAgainstSchema(t, compiled, []byte(out))
}
