package contract

import (
	"encoding/json"
	"reflect"
	"testing"
)

type testEmbedded struct {
	Flag bool     `json:"flag"`
	Tags []string `json:"tags"`
}

type testNested struct {
	Detail string `json:"detail"`
	Count  int    `json:"count,omitempty"`
}

type testRoot struct {
	Name   string      `json:"name"`
	Note   string      `json:"note,omitempty"`
	Nested *testNested `json:"nested,omitempty"`
	testEmbedded
}

func TestGenerateJSONSchemaDraft202012(t *testing.T) {
	schema, err := GenerateJSONSchema(reflect.TypeFor[testRoot](), SchemaMetadata{
		ID:          "https://manvi.local/contracts/test.schema.json",
		Title:       "Test schema",
		Description: "Test description",
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := MarshalJSONSchema(schema)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["$schema"] != Draft202012 {
		t.Fatalf("$schema = %v, want %s", doc["$schema"], Draft202012)
	}
	if doc["type"] != "object" {
		t.Fatalf("type = %v, want object", doc["type"])
	}
	if doc["additionalProperties"] != false {
		t.Fatalf("additionalProperties = %v, want false", doc["additionalProperties"])
	}
	props := doc["properties"].(map[string]any)
	for _, key := range []string{"name", "note", "nested", "flag", "tags"} {
		if _, ok := props[key]; !ok {
			t.Errorf("missing property %q", key)
		}
	}
	req := doc["required"].([]any)
	wantReq := []string{"flag", "name", "tags"}
	if len(req) != len(wantReq) {
		t.Fatalf("required = %v, want %v", req, wantReq)
	}
	for i, w := range wantReq {
		if req[i] != w {
			t.Fatalf("required[%d] = %v, want %s", i, req[i], w)
		}
	}
}
