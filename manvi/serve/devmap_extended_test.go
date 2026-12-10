package serve

import (
	"encoding/json"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

func TestDevmapModuleRoutesAllExtendedKindsAndValidatesParams(t *testing.T) {
	status := &mapclient.Status{
		DBPath: "db", HostContractVersion: mapclient.HostContractVersion, SchemaVersion: 29, ExpectedSchemaVersion: 29,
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
		{"blast", `"kind":"blast","since":"HEAD~1","depth":2`, mapclient.QueryBlast},
		{"suspects", `"kind":"suspects","query":"Router","since":"HEAD~3"`, mapclient.QuerySuspects},
		{"skeleton", `"kind":"skeleton","file":"src/app.go","budget":1500`, mapclient.QuerySkeleton},
		{"literals", `"kind":"literals","query":"--sky-time","exact":true`, mapclient.QueryLiterals},
		{"doc_drift", `"kind":"doc_drift","targets":["docs/"],"budget":2000`, mapclient.QueryDocDrift},
		{"routes", `"kind":"routes","filter":"/api/v1"`, mapclient.QueryRoutes},
		{"api_impact", `"kind":"api_impact","route":"GET /health"`, mapclient.QueryAPIImpact},
		{"cypher", `"kind":"cypher","query":"MATCH (a)-[:calls]->(b) RETURN a, b","limit":10`, mapclient.QueryCypher},
		{"preview", `"kind":"preview","file":"src/app.go","content":"package app\n","min_confidence":0.7`, mapclient.QueryPreview},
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
