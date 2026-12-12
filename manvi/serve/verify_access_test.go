package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

type accessScriptedDevmap struct {
	status       *mapclient.Status
	affectedData string
	accessByPath map[string]string
}

func (d *accessScriptedDevmap) Status(context.Context) (*mapclient.Status, error) {
	return d.status, nil
}

func (d *accessScriptedDevmap) Advanced(_ context.Context, q mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	switch q.Kind {
	case mapclient.QueryAffected:
		return mapclient.AdvancedResult{Data: json.RawMessage(d.affectedData), Index: d.status}, nil
	case mapclient.QueryAccess:
		body, ok := d.accessByPath[q.Query]
		if !ok {
			return mapclient.AdvancedResult{}, fmt.Errorf("no scripted access response for %s", q.Query)
		}
		return mapclient.AdvancedResult{Data: json.RawMessage(body), Index: d.status}, nil
	default:
		return mapclient.AdvancedResult{}, fmt.Errorf("unexpected query kind %q", q.Kind)
	}
}

func TestVerifyRunnerAccessProvenanceAndOlderBinaryFallback(t *testing.T) {
	affectedOK := `{"targets":[],"blast_radius":{"layers":{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"truncated":false,"tokens_used":1},"unmatched_targets":[]},"tests":` + devmapOneTest + `}`

	t.Run("separates_mutating_readonly_and_degrades_on_unrecorded_sites", func(t *testing.T) {
		status := freshDevmapStatus()
		status.Capabilities["access"] = true
		dm := &accessScriptedDevmap{
			status:       status,
			affectedData: affectedOK,
			accessByPath: map[string]string{
				"pkg/mut.go": `{"items":[{"source_file":"pkg/mut.go","source_symbol":"pkg/mut.go::Write","access_kind":"write"}],"resolution":"Available","shown":1,"total":1,"hidden":0,"truncated":false,"tokens_used":10,"walk_incomplete":"","unrecorded_sites":0}`,
				"pkg/ro.go":  `{"items":[{"source_file":"pkg/ro.go","source_symbol":"pkg/ro.go::Read","access_kind":"read_only"}],"resolution":"Available","shown":1,"total":1,"hidden":0,"truncated":false,"tokens_used":10,"walk_incomplete":"","unrecorded_sites":0}`,
				"pkg/gap.go": `{"items":[],"resolution":"Available","shown":0,"total":0,"hidden":0,"truncated":false,"tokens_used":10,"walk_incomplete":"","unrecorded_sites":2}`,
			},
		}
		r := &VerifyRunner{deps: VerifyDeps{Devmap: func(string) DevmapClient { return dm }}}
		rec := &VerifyRecord{Worktree: "/tmp/wt"}
		var degraded []string
		degrade := func(format string, args ...any) {
			degraded = append(degraded, fmt.Sprintf(format, args...))
		}
		r.runAffectedTests(context.Background(), rec, []string{"pkg/mut.go", "pkg/ro.go", "pkg/gap.go"}, degrade)

		if !rec.Tests.AccessProvenanceChecked || rec.Tests.AccessProvenanceUnavailable {
			t.Fatalf("expected AccessProvenanceChecked=true, got %+v", rec.Tests)
		}
		if rec.Tests.MutatingTargets != 1 || rec.Tests.ReadOnlyTargets != 1 || rec.Tests.UnrecordedWriteSites != 2 {
			t.Fatalf("unexpected counts (gap.go with unrecorded sites must not be read-only): %+v", rec.Tests)
		}
		if len(degraded) == 0 || !strings.Contains(strings.Join(degraded, "\n"), "unrecorded write site(s)") {
			t.Fatalf("expected unrecorded write-site caveat in degraded, got %v", degraded)
		}
	})

	t.Run("older_binary_without_access_capability_stays_healthy_and_never_marks_readonly", func(t *testing.T) {
		status := freshDevmapStatus() // only "affected": true
		dm := &accessScriptedDevmap{
			status:       status,
			affectedData: affectedOK,
		}
		r := &VerifyRunner{deps: VerifyDeps{Devmap: func(string) DevmapClient { return dm }}}
		rec := &VerifyRecord{Worktree: "/tmp/wt"}
		var degraded []string
		degrade := func(format string, args ...any) {
			degraded = append(degraded, fmt.Sprintf(format, args...))
		}
		r.runAffectedTests(context.Background(), rec, []string{"pkg/a.go"}, degrade)

		if !rec.Tests.AccessProvenanceUnavailable || rec.Tests.AccessProvenanceChecked {
			t.Fatalf("expected AccessProvenanceUnavailable=true on older binary, got %+v", rec.Tests)
		}
		if rec.Tests.ReadOnlyTargets != 0 || rec.Tests.MutatingTargets != 0 {
			t.Fatalf("older binary must never mark targets read-only: %+v", rec.Tests)
		}
		if len(degraded) != 0 {
			t.Fatalf("older binary should continue Affected cleanly without degrading, got %v", degraded)
		}
	})
}
