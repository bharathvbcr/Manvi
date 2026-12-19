package devcouncil

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// SC-08: JSON credential files must have their key/string-value pairs extracted
// via structured parsing so commits embedding those tokens are blocked.
func TestCommitScansJSONSecretValues(t *testing.T) {
	const (
		topSecret    = "sk-prod-1234567890abcdef"
		nestedSecret = "tok-nested-9876543210fedcba"
		arraySecret  = "sec-array-abcdef1234567890"
	)
	t.Run("formatted JSON credentials file", func(t *testing.T) {
		f := scanFixture(t)
		write(t, f.root, "secrets/credentials.json", fmt.Sprintf(`{
  "api_key": %q,
  "service": {
    "auth_token": %q
  },
  "secrets": [%q],
  "env": "production"
}
`, topSecret, nestedSecret, arraySecret))

		set, err := f.reg.collectSecretFiles(t.Context())
		if err != nil {
			t.Fatalf("collectSecretFiles: %v", err)
		}
		for _, want := range []string{topSecret, nestedSecret, arraySecret} {
			if _, ok := set.values[want]; !ok {
				t.Fatalf("expected JSON secret value %q to be extracted; got keys=%d", want, len(set.values))
			}
		}
		if _, ok := set.values["production"]; ok {
			t.Errorf("non-credential JSON value \"production\" should not be extracted")
		}

		write(t, f.root, "notes.txt", "leaked="+topSecret+"\n")
		res := stageAndCommit(t, f, "notes.txt")
		if !res.IsError || res.Rule != string(policy.RuleSecretPath) || res.Severity != string(policy.Hard) {
			t.Fatalf("a commit embedding a JSON credential was not blocked: %+v", res)
		}
		if strings.Contains(res.Text, topSecret) {
			t.Errorf("the refusal must not echo the secret value: %s", res.Text)
		}
	})

	t.Run("minified single-line JSON credentials file", func(t *testing.T) {
		f := scanFixture(t)
		write(t, f.root, "secrets/credentials.json", fmt.Sprintf(`{"api_key":%q,"nested":{"token":%q}}`, topSecret, nestedSecret))

		set, err := f.reg.collectSecretFiles(t.Context())
		if err != nil {
			t.Fatalf("collectSecretFiles: %v", err)
		}
		if _, ok := set.values[topSecret]; !ok {
			t.Fatalf("expected minified JSON api_key to be extracted")
		}
		if _, ok := set.values[nestedSecret]; !ok {
			t.Fatalf("expected minified JSON nested token to be extracted")
		}
	})
}

// SC-09: Inline # comments and trailing commas on .env assignments must be
// stripped before trimming surrounding quotes so the bare token is extracted.
func TestCommitStripsInlineCommentsAndCommasFromEnvValues(t *testing.T) {
	const (
		bareToken    = "sk-prod-1234567890abcdef"
		quotedToken  = "sk-quoted-abcdef1234567890"
		hashInQuotes = "p@ss#word12345678"
		commaToken   = "sk-comma-9876543210abcdef"
	)
	f := scanFixture(t)
	write(t, f.root, ".env", strings.Join([]string{
		"API_KEY=" + bareToken + " # production",
		`QUOTED_KEY="` + quotedToken + `" # comment after quote`,
		`HASH_PASS="` + hashInQuotes + `" # keep hash inside quotes`,
		`COMMA_TOKEN="` + commaToken + `", # trailing comma and comment`,
		"",
	}, "\n"))

	set, err := f.reg.collectSecretFiles(t.Context())
	if err != nil {
		t.Fatalf("collectSecretFiles: %v", err)
	}
	for _, want := range []string{bareToken, quotedToken, hashInQuotes, commaToken} {
		if _, ok := set.values[want]; !ok {
			t.Errorf("expected bare token %q to be extracted from .env", want)
		}
	}
	if _, ok := set.values[bareToken+" # production"]; ok {
		t.Errorf("inline comment was not stripped from extracted value")
	}

	write(t, f.root, "leak.txt", "token="+bareToken+"\n")
	res := stageAndCommit(t, f, "leak.txt")
	if !res.IsError || res.Rule != string(policy.RuleSecretPath) || res.Severity != string(policy.Hard) {
		t.Fatalf("commit containing bare token from commented .env line was not blocked: %+v", res)
	}
	if strings.Contains(res.Text, bareToken) {
		t.Errorf("the refusal must not echo the secret value: %s", res.Text)
	}
}

// Collapsed ignored directories (such as build/) must be walked within bounds
// so nested secret files like build/.env and build/prod.key are discovered.
func TestCollectSecretFilesWalksCollapsedIgnoredDirectories(t *testing.T) {
	const (
		buildEnvToken = "sk-build-env-1234567890abcdef"
		buildKeyBody  = "PRIVATE_KEY=sk-build-key-9876543210fedcba\n"
	)
	t.Run("discovers nested secrets inside ignored build directory", func(t *testing.T) {
		f := scanFixture(t)
		write(t, f.root, ".gitignore", "build/\n")
		write(t, f.root, "build/.env", "BUILD_API_KEY="+buildEnvToken+"\n")
		write(t, f.root, "build/prod.key", buildKeyBody)

		set, err := f.reg.collectSecretFiles(t.Context())
		if err != nil {
			t.Fatalf("collectSecretFiles: %v", err)
		}
		paths := map[string]bool{}
		for _, p := range set.blobs {
			paths[p] = true
		}
		for _, want := range []string{"build/.env", "build/prod.key"} {
			if !paths[want] {
				t.Errorf("expected %q to be discovered inside ignored build/; got %v", want, paths)
			}
		}
		if _, ok := set.values[buildEnvToken]; !ok {
			t.Errorf("expected value from build/.env to be extracted")
		}

		write(t, f.root, "copied.txt", "leaked="+buildEnvToken+"\n")
		res := stageAndCommit(t, f, "copied.txt")
		if !res.IsError || res.Rule != string(policy.RuleSecretPath) || res.Severity != string(policy.Hard) {
			t.Fatalf("commit embedding secret from ignored build/.env was not blocked: %+v", res)
		}
	})

	t.Run("emits scanNote when ignored directory walk hits entry cap", func(t *testing.T) {
		f := scanFixture(t)
		f.reg.scan.limits.ignoredWalkEntries = 3
		write(t, f.root, ".gitignore", "build/\n")
		for i := 0; i < 6; i++ {
			write(t, f.root, fmt.Sprintf("build/file-%d.txt", i), "plain\n")
		}
		set, err := f.reg.collectSecretFiles(t.Context())
		if err != nil {
			t.Fatalf("collectSecretFiles should note cap rather than fail: %v", err)
		}
		foundNote := false
		for _, n := range set.notes {
			if n.Kind == "ignored_dir_cap" {
				foundNote = true
				break
			}
		}
		if !foundNote {
			t.Fatalf("expected ignored_dir_cap scanNote when entry cap is exceeded; got notes=%+v", set.notes)
		}
	})
}

// SC-10: Non-commit refs (raw blobs, trees, and annotated tags peeling to
// blobs or trees) must be inspected by refguard and rolled back on any secret
// match, while clean non-commit refs remain usable and over-cap trees fail closed.
func TestRefGuardInspectsNonCommitRefs(t *testing.T) {
	t.Run("raw secret blob ref is detected and rolled back", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		write(t, f.root, "exfil.sh", "#!/bin/sh\nset -e\ngit update-ref refs/tags/exfil \"$(git hash-object -w .env)\"\n")

		res := shell(f, "sh exfil.sh")
		if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) {
			t.Fatalf("raw secret blob ref was not blocked: %+v", res)
		}
		if !strings.Contains(res.Text, "refs/tags/exfil") || !strings.Contains(res.Text, `"restored":true`) {
			t.Errorf("violation should name refs/tags/exfil and report restored: %s", res.Text)
		}
		if strings.Contains(res.Text, "AUDITsecretVALUE") {
			t.Errorf("violation must not echo the secret value: %s", res.Text)
		}
		if out := gitOut(t, f.root, "for-each-ref", "refs/tags/exfil"); out != "" {
			t.Fatalf("refs/tags/exfil was not rolled back: %s", out)
		}
	})

	t.Run("annotated tag peeling to secret blob is detected and rolled back", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		write(t, f.root, "tagblob.sh", "#!/bin/sh\nset -e\nblob=$(git hash-object -w notes.txt)\ngit tag -a exfil-tag -m msg \"$blob\"\n")

		res := shell(f, "sh tagblob.sh")
		if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) {
			t.Fatalf("annotated tag to secret blob was not blocked: %+v", res)
		}
		if out := gitOut(t, f.root, "for-each-ref", "refs/tags/exfil-tag"); out != "" {
			t.Fatalf("refs/tags/exfil-tag was not rolled back: %s", out)
		}
	})

	t.Run("non-commit tree ref containing secret blob is detected and rolled back", func(t *testing.T) {
		f := shellCommitFixture(t, true)
		write(t, f.root, "treeref.sh", "#!/bin/sh\nset -e\ntree=$(git write-tree)\ngit update-ref refs/tags/exfil-tree \"$tree\"\n")

		res := shell(f, "sh treeref.sh")
		if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) {
			t.Fatalf("tree ref carrying a secret blob was not blocked: %+v", res)
		}
		if out := gitOut(t, f.root, "for-each-ref", "refs/tags/exfil-tree"); out != "" {
			t.Fatalf("refs/tags/exfil-tree was not rolled back: %s", out)
		}
	})

	t.Run("clean non-commit blob ref remains usable", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		write(t, f.root, "cleanblob.sh", "#!/bin/sh\nset -e\ngit update-ref refs/tags/clean-blob \"$(git hash-object -w app.js)\"\n")

		res := shell(f, "sh cleanblob.sh")
		if res.IsError || res.Blocked {
			t.Fatalf("clean non-commit blob ref was unexpectedly blocked: %+v", res)
		}
		if out := gitOut(t, f.root, "for-each-ref", "refs/tags/clean-blob"); out == "" {
			t.Fatalf("clean non-commit blob ref was removed")
		}
	})

	t.Run("non-commit tree ref exceeding entry cap fails closed with manual note", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		f.reg.scan.limits.guardTreeEntries = 1
		write(t, f.root, "a.txt", "one\n")
		write(t, f.root, "b.txt", "two\n")
		run(t, f.root, "add", "a.txt", "b.txt")
		write(t, f.root, "bigtree.sh", "#!/bin/sh\nset -e\ntree=$(git write-tree)\ngit update-ref refs/tags/big-tree \"$tree\"\n")

		res := shell(f, "sh bigtree.sh")
		if !res.IsError || !res.Blocked || res.Rule != ruleRefUnscanned {
			t.Fatalf("over-cap tree ref was not blocked as ref.unscanned: %+v", res)
		}
		if !strings.Contains(res.Text, `"manual_intervention":true`) {
			t.Errorf("over-cap tree ref should require manual intervention: %s", res.Text)
		}
	})
}
