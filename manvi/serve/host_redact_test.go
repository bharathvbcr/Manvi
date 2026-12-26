package serve

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// What is said about a dcredact that was not run names no local path.
func TestRedactorRefusalNamesNoPath(t *testing.T) {
	root := hp.Repo(t)
	binary := filepath.Join(hp.NewStandIn(t, filepath.Join(root, "target"), "dcredact").Dir, "dcredact")
	t.Setenv(redact.BinaryEnv, "")
	for name, deps := range map[string]PRReviewDeps{
		"named by path": {RedactBinary: binary, RequireRedactBinary: true},
		"already had":   {RedactScrubber: &redact.Scrubber{Client: &redact.Client{Binary: binary}}},
	} {
		_, err := (&PRReviewModule{Deps: deps}).resolvePRReviewScrubber(root, PRReviewEndpointLoopback)
		if err == nil {
			t.Errorf("%s: taken", name)
			continue
		}
		said := err.Error()
		if !strings.Contains(said, "dcredact: no program to run for this repository") ||
			strings.Contains(said, filepath.Base(filepath.Dir(root))) || strings.Contains(said, binary) {
			t.Errorf("%s: %s", name, said)
		}
	}
}
