package local

import (
	"context"
	"testing"
	"time"
)

// TestAServerThatListsNoModelsIsReportedAsAServer. Ollama with nothing pulled
// answers /v1/models with {"data":[]}. That is a server answering, and Scan
// used to drop it with the failures, so 'manvi local' and 'manvi doctor' said
// nothing answered an address something was listening on.
func TestAServerThatListsNoModelsIsReportedAsAServer(t *testing.T) {
	srv := listingServer(t) // answers {"data":[]}

	endpoints := []Endpoint{{BaseURL: srv.URL + "/v1", Named: true}}
	if got := Scan(context.Background(), ScanOptions{Endpoints: endpoints, Timeout: 5 * time.Second}); len(got) != 0 {
		t.Fatalf("a default Scan reported %d idle servers; hosts and endpoint resolution rely on it not doing so", len(got))
	}
	servers := Scan(context.Background(), ScanOptions{Endpoints: endpoints, Timeout: 5 * time.Second, IncludeIdle: true})
	if len(servers) != 1 {
		t.Fatalf("Scan found %d servers for one that answered with an empty list, want 1", len(servers))
	}
	if got := servers[0]; got.BaseURL != srv.URL+"/v1" || len(got.Models) != 0 || got.AuthRequired {
		t.Errorf("server = %+v, want the answering address, no models, no auth", got)
	}
	if _, why := SoleUsableModel(servers[0]); why == "" {
		t.Error("SoleUsableModel gave no reason for a server serving nothing")
	}
}

// TestAnIdleServerDoesNotMakeResolutionAmbiguous holds a run's endpoint
// choice where it was: one idle server beside one loaded server resolves to the
// loaded one.
func TestAnIdleServerDoesNotMakeResolutionAmbiguous(t *testing.T) {
	idle := listingServer(t)
	loaded := listingServer(t, "qwen:7b")

	res := ResolveEndpoint(context.Background(), ResolveOptions{
		Endpoints: endpointsOf(idle.URL, loaded.URL), Timeout: 5 * time.Second,
	})
	if res.BaseURL != loaded.URL+"/v1" || len(res.Ambiguous) != 0 {
		t.Fatalf("resolution = %+v, want the loaded server and no ambiguity", res)
	}
}
