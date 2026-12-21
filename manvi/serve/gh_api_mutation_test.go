package serve

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestClauseInvokesRemotePRMutationGhAPI(t *testing.T) {
	cases := []struct {
		command string
		want    bool
	}{
		{"gh -R acme/x pr merge 4", true},
		{"gh --repo acme/x pr close 4", true},
		{"gh pr -R acme/x merge 4", true},
		{"gh pr --repo acme/x close 4", true},
		{"gh pr --repo=acme/x merge 4", true},
		{"gh pr -R acme/x view 4", false},
		{"gh pr --repo=acme/x list", false},
		{"gh pr -- merge 4", true},
		{"gh pr -- view 4", false},
		{"env -u FOO gh pr merge 4", true},
		{"env --unset=FOO gh pr close 4", true},
		{"env -C /tmp gh api -X PUT repos/o/r/pulls/3/merge", true},
		{`env -S "gh pr merge 4"`, true},
		{`env -S "gh pr view 4"`, false},
		{`env -S "$CMD"`, true},
		{`env --split-string=""`, true},
		{"exec -a fake gh pr merge 4", true},
		{"env -u FOO command -p gh pr -R acme/x close 4", true},
		{"GH.EXE pr merge 4", true},
		{"gh pr view 4", false},
		{"gh api -XPUT repos/o/r/pulls/3/merge", true},
		{"gh api --hostname ghe.example.com /api/v3/repos/o/r/pulls/3/merge -X PUT", true},
		{"gh api -X PATCH repos/o/r/pulls/3 -f state=CLOSED", true},
		{"gh api -X PATCH repos/o/r/issues/3 -f state=closed", true},
		{"gh api -X PATCH repos/o/r/pulls/3 -f state=open", true},
		{"gh api repos/o/r/pulls/3 -f state=closed", true},
		{"gh api -X GET repos/o/r/pulls/3 -f state=closed", true},
		{"gh api repos/o/r/pulls/3/comments -f body=hi", true},
		{"gh api graphql -f query='mutation { updatePullRequest(input: {state: CLOSED}) { clientMutationId } }'", true},
		{"gh api graphql -f query='mutation { updatePullRequest(input: {title: \"x\"}) { clientMutationId } }'", true},
		{"gh api graphql -f query='query { viewer { login } }'", false},
		{"gh api graphql --input=body.json", true},
		{"gh api", false},
		{"git api -X PUT repos/o/r/pulls/3/merge", false},

		// V2-27 through V2-33 regression vectors:
		// V2-27: bundled short flag -sX PUT
		{"gh api -sX PUT repos/o/r/pulls/1/merge", true},
		{"gh api -sXPUT repos/o/r/pulls/1/merge", true},
		{"gh api -sX PATCH repos/o/r/pulls/1 -sf state=closed", true},
		// V2-28: bundled short flag -sf with GraphQL mutation
		{`gh api -sf query='mutation { mergePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }' graphql`, true},
		{`gh api -sfquery='mutation { mergePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }' graphql`, true},
		{"gh api -isF query=@mutation.graphql graphql", true},
		// V2-29: GraphQL enqueuePullRequest and expanded PR mutations
		{`gh api graphql -f query='mutation { enqueuePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`, true},
		{`gh api graphql -f query='mutation { reopenPullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`, true},
		{`gh api graphql -f query='mutation { addPullRequestReview(input: {pullRequestId: "PR_1", event: APPROVE}) { clientMutationId } }'`, true},
		{`gh api graphql -f query='mutation { submitPullRequestReview(input: {pullRequestReviewId: "PRR_1", event: APPROVE}) { clientMutationId } }'`, true},
		{`gh api graphql -f query='mutation { markPullRequestReadyForReview(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`, true},
		{`gh api graphql -f query='mutation { convertPullRequestToDraft(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`, true},
		// V2-30: dotless enterprise hostname URL normalization
		{`gh api https://ghe/api/graphql -f query='mutation { enqueuePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`, true},
		{`gh api https://ghe/api/graphql -f query='mutation { mergePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`, true},
		{"gh api https://ghe/api/v3/repos/o/r/pulls/1/merge -X PUT", true},
		{"gh api http://ghe:8080/api/v3/repos/o/r/pulls/1/reviews -f event=APPROVE", true},
		{`gh api https://ghe/api/graphql -f query='query { viewer { login } }'`, false},
		// V2-31, V2-32, V2-33: mutating gh pr and gh issue subcommands
		{"gh pr edit 1 --title x", true},
		{"gh pr -R acme/x edit 1 --base main", true},
		{"gh pr reopen 1", true},
		{"gh pr review 1 --approve", true},
		{"gh pr -R acme/x review 1 --approve", true},
		{"gh pr ready 1", true},
		{"gh issue edit 1 --title x", true},
		{"gh issue reopen 1", true},
		// REST PR reviews endpoint (non-GET/HEAD blocked, GET/HEAD allowed)
		{"gh api -X POST repos/o/r/pulls/1/reviews -f event=APPROVE", true},
		{"gh api repos/o/r/pulls/1/reviews -f event=APPROVE", true},
		{"gh api -X POST repos/o/r/pulls/1/reviews/2/events -f event=APPROVE", true},
		{"gh api repos/o/r/pulls/1/reviews", false},
		{"gh api -X GET repos/o/r/pulls/1/reviews", false},
		{"gh api -X HEAD repos/o/r/pulls/1/reviews", false},
		// Read-only commands and bundled boolean+header GET remain allowed
		{"gh api -iH 'Accept: application/vnd.github+json' repos/o/r/pulls/1", false},
		{"gh pr status", false},
		{"gh pr diff 1", false},
		{"gh pr checks 1", false},
		{"gh issue view 1", false},
		{"gh issue list", false},
	}
	for _, tc := range cases {
		if got := isRemotePRMutationCommand(tc.command); got != tc.want {
			t.Errorf("isRemotePRMutationCommand(%q) = %v, want %v", tc.command, got, tc.want)
		}
	}
}

func TestReadOnlyAllowlistBlocksAdversarialProbesV2_27ToV2_33(t *testing.T) {
	// Probes V2-27 through V2-33 and unknown future subcommands must all be
	// blocked by the read-only allowlist.
	blocked := []struct {
		name    string
		command string
	}{
		// Bundled short flags per spf13/pflag
		{"V2-27 bundled -sX PUT", "gh api -sX PUT repos/o/r/pulls/42/merge"},
		{"V2-27 bundled -iXPUT", "gh api -iXPUT repos/o/r/pulls/42/merge"},
		{"V2-27 bundled -sX PATCH", "gh api -sX PATCH repos/o/r/pulls/42 -f state=closed"},
		{"V2-27 bundled -sf graphql mutation", `gh api -sf query='mutation { mergePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }' graphql`},
		{"V2-27 bundled -sF @file", "gh api -sFquery=@mutation.graphql graphql"},
		// Dotless enterprise GraphQL URLs
		{"V2-28 dotless enterprise graphql", `gh api https://ghe/api/graphql -f query='mutation { closePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`},
		{"V2-28 dotless enterprise graphql with port", `gh api http://ghe:8443/api/graphql -f query='mutation { updatePullRequest(input: {pullRequestId: "PR_1"}) { pullRequest { id } } }'`},
		{"V2-28 protocol-relative dotless graphql", `gh api //ghe/api/graphql -f query='mutation { mergePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`},
		// enqueuePullRequest and arbitrary GraphQL mutations
		{"V2-29 enqueuePullRequest", `gh api graphql -f query='mutation { enqueuePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`},
		{"V2-29 arbitrary graphql mutation", `gh api graphql -f query='mutation { addPullRequestReview(input: {pullRequestId: "PR_1", event: APPROVE}) { clientMutationId } }'`},
		{"V2-29 multi-operation doc with mutation", `gh api graphql -f query='query Read { viewer { login } } mutation Write { enqueuePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`},
		{"V2-29 duplicate query fields hiding mutation", `gh api graphql -f query='mutation { enqueuePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }' -f query='query { viewer { login } }'`},
		// Mutating gh pr subcommands
		{"V2-30 gh pr edit", "gh pr edit 42 --title hacked"},
		{"V2-31 gh pr review", "gh pr review 42 --approve"},
		{"V2-32 gh pr reopen", "gh pr reopen 42"},
		{"V2-33 gh pr comment", "gh pr comment 42 --body lgtm"},
		{"gh pr create", "gh pr create --title t --body b"},
		{"gh pr ready", "gh pr ready 42"},
		{"gh pr lock", "gh pr lock 42"},
		{"gh pr unlock", "gh pr unlock 42"},
		{"gh pr update-branch", "gh pr update-branch 42"},
		{"gh pr revert", "gh pr revert 42"},
		{"unknown future gh pr subcommand", "gh pr future-mutation 42"},
		// Mutating gh issue subcommands
		{"gh issue edit", "gh issue edit 42 --title hacked"},
		{"gh issue reopen", "gh issue reopen 42"},
		{"gh issue comment", "gh issue comment 42 --body hi"},
		{"gh issue create", "gh issue create --title t --body b"},
		{"gh issue delete", "gh issue delete 42"},
		{"unknown future gh issue subcommand", "gh issue future-mutation 42"},
		// Write-capable REST gh api calls
		{"gh api POST review", "gh api -X POST repos/o/r/pulls/42/reviews -f event=APPROVE"},
		{"gh api DELETE issue", "gh api -X DELETE repos/o/r/issues/42"},
		{"gh api GET with field body", "gh api -X GET repos/o/r/pulls/42 -f state=closed"},
		{"gh api HEAD with input", "gh api -X HEAD repos/o/r/pulls/42 --input body.json"},
		{"gh api graphql POST without query", "gh api -X POST graphql -f foo=bar"},
	}
	for _, tc := range blocked {
		if !isRemotePRMutationCommand(tc.command) {
			t.Errorf("%s: isRemotePRMutationCommand(%q) = false, want true", tc.name, tc.command)
		}
	}

	// Read-only gh pr, gh issue, gh api, and out-of-scope gh commands must remain allowed.
	allowed := []string{
		"gh pr view 42",
		"gh pr list",
		"gh pr status",
		"gh pr diff 42",
		"gh pr checks 42",
		"gh pr checkout 42",
		"gh pr -R acme/repo view 42",
		"gh pr --repo=acme/repo diff 42",
		"gh issue view 42",
		"gh issue list",
		"gh issue status",
		"gh issue -R acme/repo list",
		"gh api repos/o/r/pulls/42",
		"gh api -X GET repos/o/r/pulls/42",
		"gh api -X HEAD repos/o/r/pulls/42",
		"gh api --method=get repos/o/r/pulls/42",
		"gh api -is repos/o/r/pulls/42",
		"gh api -iH 'Accept: application/vnd.github+json' repos/o/r/pulls/42",
		"gh api -iq.title repos/o/r/pulls/42",
		`gh api graphql -f query='query { viewer { login } }'`,
		`gh api -X POST graphql -f query='query { repository(owner: "o", name: "r") { pullRequest(number: 42) { title } } }'`,
		`gh api https://ghe/api/graphql -f query='query { viewer { login } }'`,
		"gh auth status",
		"gh repo view acme/repo",
	}
	for _, cmd := range allowed {
		if isRemotePRMutationCommand(cmd) {
			t.Errorf("read-only %q: isRemotePRMutationCommand = true, want false", cmd)
		}
	}
}

func TestRemotePRMutationRefusalReasonsAndHostPosture(t *testing.T) {
	cases := []struct {
		name          string
		command       string
		wantReasonSub string
	}{
		{
			name:          "gh pr edit names subcommand",
			command:       "gh pr edit 42 --title x",
			wantReasonSub: "gh pr edit",
		},
		{
			name:          "gh pr review names subcommand",
			command:       "gh pr review 42 --approve",
			wantReasonSub: "gh pr review",
		},
		{
			name:          "gh pr unknown future subcommand names subcommand",
			command:       "gh pr future-verb 42",
			wantReasonSub: "gh pr future-verb",
		},
		{
			name:          "gh issue edit names subcommand",
			command:       "gh issue edit 42 --title x",
			wantReasonSub: "gh issue edit",
		},
		{
			name:          "bundled -sX PUT names HTTP method",
			command:       "gh api -sX PUT repos/o/r/pulls/42/merge",
			wantReasonSub: "PUT",
		},
		{
			name:          "bundled -sX PATCH names HTTP method",
			command:       "gh api -sX PATCH repos/o/r/pulls/42 -f state=closed",
			wantReasonSub: "PATCH",
		},
		{
			name:          "REST POST names HTTP method",
			command:       "gh api -X POST repos/o/r/pulls/42/reviews -f event=APPROVE",
			wantReasonSub: "POST",
		},
		{
			name:          "dotless enterprise GraphQL mutation names mutation",
			command:       `gh api https://ghe/api/graphql -f query='mutation { enqueuePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`,
			wantReasonSub: "mutation",
		},
		{
			name:          "enqueuePullRequest GraphQL mutation names mutation",
			command:       `gh api graphql -f query='mutation { enqueuePullRequest(input: {pullRequestId: "PR_1"}) { clientMutationId } }'`,
			wantReasonSub: "mutation",
		},
	}

	for _, tc := range cases {
		reason, blocked := remotePRMutationReason(tc.command)
		if !blocked {
			t.Errorf("%s: remotePRMutationReason(%q) blocked = false, want true", tc.name, tc.command)
			continue
		}
		if !strings.Contains(reason, tc.wantReasonSub) {
			t.Errorf("%s: remotePRMutationReason(%q) reason = %q, want substring %q", tc.name, tc.command, reason, tc.wantReasonSub)
		}

		// End-to-end check under PostureHost: must return Hard Deny with non-empty reason.
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: tc.command,
		}))[0])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Demoted != "" {
			t.Errorf("%s: host decision = action=%q severity=%q rule=%q demoted=%q, want hard deny",
				tc.name, d.Action, d.Severity, d.Rule, d.Demoted)
		}
		if d.Rule == policy.RuleCommandNotAllowed && !strings.Contains(d.Reason, tc.wantReasonSub) {
			t.Errorf("%s: host decision reason = %q, want substring %q", tc.name, d.Reason, tc.wantReasonSub)
		}
	}
}
