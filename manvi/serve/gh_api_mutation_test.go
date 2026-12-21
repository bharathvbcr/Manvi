package serve

import "testing"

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
		{"gh api -X PATCH repos/o/r/pulls/3 -f state=open", false},
		{"gh api repos/o/r/pulls/3 -f state=closed", true},
		{"gh api -X GET repos/o/r/pulls/3 -f state=closed", false},
		{"gh api repos/o/r/pulls/3/comments -f body=hi", false},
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
