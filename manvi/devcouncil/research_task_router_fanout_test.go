//go:build research_task_router

package devcouncil

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agents"
)

type unusedWorkspaces struct{ WorkspaceCoordinator }

// A dispatch that fits the fan-out bound must not be refused because the router
// asked for second candidates, and a task lease admits one child, not two.
func TestSelectiveFanoutDoublesOnlyWhatMayRunTwice(t *testing.T) {
	t.Setenv(agents.ResearchTaskRouterEnv, "1")
	reg := &Registry{deps: Deps{VerifierBinary: "/bin/true", Workspaces: unusedWorkspaces{}}}
	write := func(label string) SubAgentRequest { return SubAgentRequest{Label: label, FanoutN: 2} }

	for _, tc := range []struct {
		name string
		max  int
		reqs []SubAgentRequest
		want []string
	}{
		{"both fit", 4, []SubAgentRequest{write("a"), write("b")}, []string{"a#1", "a#2", "b#1", "b#2"}},
		{"room for one", 3, []SubAgentRequest{write("a"), write("b")}, []string{"a#1", "a#2", "b"}},
		{"no room", 2, []SubAgentRequest{write("a"), write("b")}, []string{"a", "b"}},
		{"task lease", 4, []SubAgentRequest{{Label: "t", FanoutN: 2, TaskID: "T-1"}}, []string{"t"}},
		{"team member", 4, []SubAgentRequest{{Label: "m", FanoutN: 2, Member: "ada"}}, []string{"m"}},
		{"read only", 4, []SubAgentRequest{{Label: "r", FanoutN: 2, ReadOnly: true}}, []string{"r"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := reg.prepareSelectiveFanout(t.Context(), agents.Bounds{MaxDepth: 1, MaxFanout: tc.max}, fanout{requests: tc.reqs})
			var labels []string
			for _, r := range got.requests {
				labels = append(labels, r.Label)
			}
			if len(labels) != len(tc.want) {
				t.Fatalf("children = %q, want %q", labels, tc.want)
			}
			for i := range labels {
				if labels[i] != tc.want[i] {
					t.Fatalf("children = %q, want %q", labels, tc.want)
				}
			}
		})
	}
}

// A candidate whose change could not be checked, or that changed nothing, is
// not a pass and never beats one that is.
func TestFanoutCandidateIsNotPassedWithoutAVerifiedChange(t *testing.T) {
	score := func(value map[string]any, lease *WorkspaceLease) fanoutCandidateScore {
		return scoreFanoutCandidate(context.Background(), &Registry{}, agents.Result{Value: value}, lease)
	}
	nothing := score(map[string]any{"steps": 1}, &WorkspaceLease{Path: t.TempDir()})
	if nothing.verdict != "no_changes" {
		t.Errorf("a candidate that changed nothing scored %q", nothing.verdict)
	}
	unchecked := score(map[string]any{"steps": 1, "wrote": []string{"a.go"}}, &WorkspaceLease{Path: filepath.Join(t.TempDir(), "gone")})
	if unchecked.verdict == VerdictPassed {
		t.Error("a candidate whose worktree cannot be read scored passed")
	}
	verified := fanoutCandidateScore{rank: 5, steps: 9, verdict: VerdictPassed}
	if betterFanoutScore(nothing, verified) || betterFanoutScore(unchecked, verified) {
		t.Error("an unverified candidate beat a verified one")
	}
}
