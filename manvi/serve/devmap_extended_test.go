package serve

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

type fakeExtendedDevmap struct {
	fakeDevmap
	extQuery ExtendedDevmapQuery
}

func (f *fakeExtendedDevmap) ExtendedQuery(_ context.Context, q ExtendedDevmapQuery) (mapclient.AdvancedResult, error) {
	f.extQuery = q
	return f.result, f.err
}

func TestDevmapModuleRoutesAllExtendedKindsAndValidatesParams(t *testing.T) {
	status := &mapclient.Status{
		DBPath: "db", HostContractVersion: 1, SchemaVersion: 30, ExpectedSchemaVersion: 30,
		SchemaRelation: "current", ReaderReady: true, QueryReady: true, GenerationID: 7, IsFresh: true,
		Capabilities: map[string]any{
			"blast": true, "suspects": true, "skeleton": true, "literals": true,
			"doc_drift": true, "routes": true, "api_impact": true, "cypher": true, "preview": true,
		},
	}
	cases := []struct {
		name   string
		params string
		kind   mapclient.QueryKind
	}{
		{"blast", `"kind":"blast","since":"HEAD~1","depth":2`, QueryBlast},
		{"suspects", `"kind":"suspects","query":"Router","since":"HEAD~3"`, QuerySuspects},
		{"skeleton", `"kind":"skeleton","file":"src/app.go","budget":1500`, QuerySkeleton},
		{"literals", `"kind":"literals","query":"--sky-time","exact":true`, QueryLiterals},
		{"doc_drift", `"kind":"doc_drift","targets":["docs/"],"budget":2000`, QueryDocDrift},
		{"routes", `"kind":"routes","filter":"/api/v1"`, QueryRoutes},
		{"api_impact", `"kind":"api_impact","route":"GET /health"`, QueryAPIImpact},
		{"cypher", `"kind":"cypher","query":"MATCH (a)-[:calls]->(b) RETURN a, b","limit":10`, QueryCypher},
		{"preview", `"kind":"preview","file":"src/app.go","content":"package app\n","min_confidence":0.7`, QueryPreview},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeExtendedDevmap{fakeDevmap: fakeDevmap{result: mapclient.AdvancedResult{
				Data:  json.RawMessage(`{"items":[],"truncated":false}`),
				Index: status,
			}}}
			resp := roundTrip(t, Options{Modules: []Module{DevmapModule{ForRoot: func(string) DevmapClient { return fake }}}},
				Request{ID: "q", Op: OpDevmapQuery, Params: rootParams(t, tc.params)})[0]
			if !resp.OK {
				t.Fatalf("%s failed: %+v", tc.name, resp.Error)
			}
			if fake.extQuery.Kind != tc.kind {
				t.Fatalf("got kind %q, want %q", fake.extQuery.Kind, tc.kind)
			}
			args, _, err := mapclient.ExtendedQueryArgs(fake.extQuery)
			if err != nil || len(args) == 0 {
				t.Fatalf("unexpected cli args for %s: %q (err=%v)", tc.name, args, err)
			}
		})
	}

	// Missing capability in status is refused as E_DEPENDENCY.
	missingCapStatus := *status
	missingCapStatus.Capabilities = map[string]any{"blast": false}
	missingCapFake := &fakeExtendedDevmap{fakeDevmap: fakeDevmap{result: mapclient.AdvancedResult{
		Data:  json.RawMessage(`{"complete":true}`),
		Index: &missingCapStatus,
	}}}
	missingResp := roundTrip(t, Options{Modules: []Module{DevmapModule{ForRoot: func(string) DevmapClient { return missingCapFake }}}},
		Request{ID: "nocap", Op: OpDevmapQuery, Params: rootParams(t, `"kind":"blast","since":"HEAD~1"`)})[0]
	if missingResp.OK || missingResp.Error == nil || missingResp.Error.Code != ErrDependency || !strings.Contains(missingResp.Error.Message, `capability "blast"`) {
		t.Errorf("missing capability: got %+v, want E_DEPENDENCY naming capability", missingResp)
	}

	// Missing required parameters are refused as E_BAD_REQUEST before touching the adapter.
	for _, bad := range []string{
		`"kind":"blast"`,
		`"kind":"suspects","query":"Router"`,
		`"kind":"preview","file":"a.go"`,
		`"kind":"blast","since":"--evil-flag"`,
	} {
		fake := &fakeExtendedDevmap{}
		resp := roundTrip(t, Options{Modules: []Module{DevmapModule{ForRoot: func(string) DevmapClient { return fake }}}},
			Request{ID: "bad", Op: OpDevmapQuery, Params: rootParams(t, bad)})[0]
		if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
			t.Errorf("params %s: got %+v, want E_BAD_REQUEST", bad, resp)
		}
	}
}
