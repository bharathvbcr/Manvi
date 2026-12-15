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
		{"gh api graphql -f query='mutation { updatePullRequest(input: {title: \"x\"}) { clientMutationId } }'", false},
		{"gh api graphql -f query='query { viewer { login } }'", false},
		{"gh api graphql --input=body.json", true},
		{"gh api", false},
		{"git api -X PUT repos/o/r/pulls/3/merge", false},
	}
	for _, tc := range cases {
		if got := isRemotePRMutationCommand(tc.command); got != tc.want {
			t.Errorf("isRemotePRMutationCommand(%q) = %v, want %v", tc.command, got, tc.want)
		}
	}
}
