package serve

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

func resolvedDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func devmapRoot(t *testing.T) string {
	t.Helper()
	return scanRepo(t, map[string]string{"a.go": "package a\n"})
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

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

func TestDevmapRPCsAreRemovedFromServeBoundary(t *testing.T) {
	responses := roundTrip(t, Options{HardRules: true},
		Request{ID: "h", Op: OpHello},
		Request{ID: "s", Op: "devmap.status", Params: json.RawMessage(`{"root":"/tmp"}`)},
		Request{ID: "q", Op: "devmap.query", Params: json.RawMessage(`{"root":"/tmp","kind":"impact","query":"Router","depth":1}`)})
	responses = byID(t, responses, "h", "s", "q")
	if !responses[0].OK {
		t.Fatalf("hello failed: %+v", responses[0].Error)
	}
	if strings.Contains(string(responses[0].Result), "devmap.status") || strings.Contains(string(responses[0].Result), "devmap.query") {
		t.Fatalf("hello still advertises removed devmap RPCs: %s", responses[0].Result)
	}
	for _, resp := range responses[1:] {
		if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
			t.Fatalf("removed devmap op %s = %+v, want %s", resp.ID, resp, ErrBadRequest)
		}
	}
}
