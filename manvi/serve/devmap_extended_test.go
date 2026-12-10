package serve

import (
	"encoding/json"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

func TestDevmapModuleRoutesAllExtendedKindsAndValidatesParams(t *testing.T) {
	status := &mapclient.Status{
		DBPath: "db", HostContractVersion: 1, SchemaVersion: 29, ExpectedSchemaVersion: 29,
		SchemaRelation: "current", ReaderReady: true, QueryReady: true, GenerationID: 7, IsFresh: true,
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
			fake := &fakeDevmap{result: mapclient.AdvancedResult{
				Data:  json.RawMessage(`{"items":[],"truncated":false}`),
				Index: status,
			}}
			resp := roundTrip(t, Options{Modules: []Module{DevmapModule{ForRoot: func(string) DevmapClient { return fake }}}},
				Request{ID: "q", Op: OpDevmapQuery, Params: rootParams(t, tc.params)})[0]
			if !resp.OK {
				t.Fatalf("%s failed: %+v", tc.name, resp.Error)
			}
			if fake.query.Kind != tc.kind {
				t.Fatalf("got kind %q, want %q", fake.query.Kind, tc.kind)
			}
		})
	}

	// Missing required parameters are refused as E_BAD_REQUEST before touching the adapter.
	for _, bad := range []string{
		`"kind":"blast"`,
		`"kind":"suspects","query":"Router"`,
		`"kind":"preview","file":"a.go"`,
		`"kind":"blast","since":"--evil-flag"`,
	} {
		fake := &fakeDevmap{}
		resp := roundTrip(t, Options{Modules: []Module{DevmapModule{ForRoot: func(string) DevmapClient { return fake }}}},
			Request{ID: "bad", Op: OpDevmapQuery, Params: rootParams(t, bad)})[0]
		if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
			t.Errorf("params %s: got %+v, want E_BAD_REQUEST", bad, resp)
		}
	}
}
