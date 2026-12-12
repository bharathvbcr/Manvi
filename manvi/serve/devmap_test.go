package serve

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

type fakeDevmap struct {
	result mapclient.AdvancedResult
	err    error
	query  mapclient.AdvancedQuery
}

func (f *fakeDevmap) Status(context.Context) (*mapclient.Status, error) {
	return f.result.Index, f.err
}

func (f *fakeDevmap) Advanced(_ context.Context, q mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	f.query = q
	return f.result, f.err
}

// devmapRoot is a canonical git work tree accepted as a repository root.
func devmapRoot(t *testing.T) string {
	t.Helper()
	return scanRepo(t, map[string]string{"a.go": "package a\n"})
}

func TestHelloDoesNotAdvertiseRemovedDevmapOps(t *testing.T) {
	responses := roundTrip(t, Options{HardRules: true},
		Request{ID: "h", Op: OpHello, Params: json.RawMessage(`{"protocol":2}`)},
		Request{ID: "s", Op: "devmap.status", Params: json.RawMessage(`{}`)},
		Request{ID: "q", Op: "devmap.query", Params: json.RawMessage(`{}`)})
	responses = byID(t, responses, "h", "s", "q")
	if !responses[0].OK {
		t.Fatalf("hello failed: %+v", responses[0])
	}
	var hello HelloResult
	if err := json.Unmarshal(responses[0].Result, &hello); err != nil {
		t.Fatalf("decode hello: %v", err)
	}
	for _, removed := range []string{"devmap.status", "devmap.query"} {
		if slices.Contains(hello.Ops, removed) {
			t.Fatalf("hello still advertises removed op %q: %v", removed, hello.Ops)
		}
	}
	for i, name := range []string{"devmap.status", "devmap.query"} {
		resp := responses[i+1]
		if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
			t.Fatalf("%s = %+v, want E_BAD_REQUEST", name, resp)
		}
	}
}
