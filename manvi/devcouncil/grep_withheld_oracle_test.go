package devcouncil

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
)

// The read gate removes credential files from a grep result. If anything the
// tool reports about those files depends on the pattern, the removal is
// decorative: `^TOKEN=[a-m]` answers "is the first character of the secret in
// a-m" by whether the withheld count is 1 or 0, and bisecting the class
// recovers the value. These tests hold the invariant directly: two patterns
// that differ only in whether they match inside a refused file must produce
// byte-identical output once the pattern echo is set aside.

// grepBytes runs the grep tool and returns the reply with the pattern echo
// removed, which is the one field that legitimately differs between the two
// patterns being compared.
func grepBytes(t *testing.T, f *fixture, args map[string]any) string {
	t.Helper()
	res := f.call("devcouncil_grep", args)
	if res.IsError {
		t.Fatalf("grep %v failed: %s", args, res.Text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("unparseable grep reply: %v (%q)", err, res.Text)
	}
	delete(out, "pattern")
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// requireSameOutput fails when the two patterns, one matching inside the
// refused file and one not, are distinguishable from what the tool printed.
func requireSameOutput(t *testing.T, f *fixture, matching, nonMatching string, extra map[string]any) {
	t.Helper()
	args := func(pattern string) map[string]any {
		out := map[string]any{"pattern": pattern, "include_ignored": true}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	hit := grepBytes(t, f, args(matching))
	miss := grepBytes(t, f, args(nonMatching))
	if hit != miss {
		t.Fatalf("grep output depends on whether the pattern matches inside a withheld file:\n"+
			"  matching:     %s\n  non-matching: %s", hit, miss)
	}
}

func TestGrepOutputDoesNotDependOnMatchesInAWithheldEnvFile(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".env", "TOKEN=abc123\n")
	writeRepoFile(t, f.root, "src/a.go", "package src\n")

	requireSameOutput(t, f, `^TOKEN=[a-m]`, `^TOKEN=[n-z]`, nil)
}

// The reply still has to say that the read gate may have withheld something:
// a result that dropped a file without saying so is the failure the original
// note existed to prevent. What it says is derived from the files, not the
// matches.
func TestGrepStillSaysWhichFilesTheReadGateWithholds(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".env", "TOKEN=abc123\n")
	writeRepoFile(t, f.root, "src/a.go", "package src\n")

	// A pattern matching nothing anywhere: the withheld note must still appear.
	payload := f.payload("devcouncil_grep", map[string]any{"pattern": "zzzzzz_nowhere", "include_ignored": true})
	withheld := jsonObj(t, payload["withheld"], "withheld")
	rules := jsonObj(t, withheld["rules"], "withheld.rules")
	if rules[".env"] != "path.secret_read" {
		t.Errorf("withheld rules = %v, want .env under path.secret_read", rules)
	}
	if _, leaks := withheld["matches"]; leaks {
		t.Errorf("withheld still reports a match count: %v", withheld)
	}
	if note := jsonStr(t, withheld["note"], "withheld.note"); !strings.Contains(note, "does not cover") {
		t.Errorf("note does not say the result is incomplete: %q", note)
	}
}

// A file refused by the hard-link rule is withheld by an inode property, not a
// name, so it is its own rule class to check.
func TestGrepOutputDoesNotDependOnMatchesInAHardLinkedFile(t *testing.T) {
	f := newFixture(t)
	linkSecret(t, f.root, ".env", "notes.txt", "TOKEN=abc123\n")
	writeRepoFile(t, f.root, "src/a.go", "package src\n")

	requireSameOutput(t, f, `^TOKEN=[a-m]`, `^TOKEN=[n-z]`, nil)

	payload := f.payload("devcouncil_grep", map[string]any{"pattern": "TOKEN", "include_ignored": true})
	rules := jsonObj(t, jsonObj(t, payload["withheld"], "withheld")["rules"], "withheld.rules")
	if rules["notes.txt"] != "path.aliased_read" {
		t.Errorf("withheld rules = %v, want notes.txt under path.aliased_read", rules)
	}
}

// dcgrep stops at max_results smallest (path, line) keys, and ".env" sorts
// before "src/". Matches inside the refused file used to occupy the slots, so
// the visible match fell off the end and `count`, `truncated` and `limit`
// changed with the pattern.
func TestGrepTruncationCannotBeInfluencedByWithheldMatches(t *testing.T) {
	f := newFixture(t)
	var env strings.Builder
	for i := range 60 {
		fmt.Fprintf(&env, "TOKEN=a%02d\n", i)
	}
	writeRepoFile(t, f.root, ".env", env.String())
	writeRepoFile(t, f.root, "src/a.go", "package src // marker\n")

	requireSameOutput(t, f, `marker|^TOKEN=[a-m]`, `marker|^TOKEN=[n-z]`, map[string]any{"max_results": 1})

	// And the visible match is still delivered, not crowded out.
	payload := f.payload("devcouncil_grep", map[string]any{
		"pattern": `marker|^TOKEN=`, "include_ignored": true, "max_results": 1,
	})
	if got := grepPaths(t, payload); len(got) != 1 || got[0] != "src/a.go" {
		t.Errorf("matches = %v, want the one visible match src/a.go", got)
	}
	if _, truncated := payload["truncated"]; truncated {
		t.Errorf("a result holding exactly the visible match was reported truncated: %v", payload)
	}
}

// A cap that visible matches really do hit is still reported.
func TestGrepStillReportsATruncationVisibleMatchesCause(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".env", "TOKEN=abc\n")
	writeRepoFile(t, f.root, "src/a.go", "marker one\nmarker two\nmarker three\n")

	payload := f.payload("devcouncil_grep", map[string]any{
		"pattern": "marker", "include_ignored": true, "max_results": 2,
	})
	if payload["truncated"] != true || payload["limit"] != float64(2) {
		t.Errorf("a capped search did not say so: %v", payload)
	}
	if got := grepPaths(t, payload); len(got) != 2 {
		t.Errorf("matches = %v, want 2", got)
	}
}

// files_searched is part of the reply too. It has to count the same files
// whatever the pattern did inside a refused one.
func TestGrepFilesSearchedDoesNotDependOnAWithheldFile(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".env", "TOKEN=abc123\n")
	writeRepoFile(t, f.root, "a.txt", "one\n")
	writeRepoFile(t, f.root, "sub/b.txt", "two\n")

	requireSameOutput(t, f, `^TOKEN=[a-m]`, `^TOKEN=[n-z]`, map[string]any{"max_results": 1})
}

// A refused file in a subdirectory, searched from above it, partitions the
// search around it: everything else must still be found.
func TestGrepSearchesAroundAWithheldFileInANestedDirectory(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, "cfg/.env", "TOKEN=abc123 needle\n")
	writeRepoFile(t, f.root, "cfg/app.go", "needle in app\n")
	writeRepoFile(t, f.root, "cfg/deep/x.go", "needle deep\n")
	writeRepoFile(t, f.root, "lib/y.go", "needle lib\n")
	writeRepoFile(t, f.root, "top.go", "needle top\n")

	payload := f.payload("devcouncil_grep", map[string]any{"pattern": "needle", "include_ignored": true})
	got := map[string]bool{}
	for _, p := range grepPaths(t, payload) {
		got[p] = true
	}
	for _, want := range []string{"cfg/app.go", "cfg/deep/x.go", "lib/y.go", "top.go"} {
		if !got[want] {
			t.Errorf("%s was lost when the search was partitioned around cfg/.env: %v", want, got)
		}
	}
	if got["cfg/.env"] {
		t.Error("the refused file's match reached the model")
	}
	if payload["count"] != float64(4) {
		t.Errorf("count = %v, want 4", payload["count"])
	}
}

// legacyDCGrepWrapper builds a wrapper around the real dcgrep binary that
// omits `exclude_paths` from its `health` capabilities and refuses any search
// request carrying `exclude_paths`, simulating an older analysis-plane binary.
func legacyDCGrepWrapper(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper test requires POSIX sh")
	}
	real := testsupport.DCGrep(t)
	wrapper := filepath.Join(t.TempDir(), "dcgrep-legacy")
	script := fmt.Sprintf(`#!/bin/sh
REAL=%q
if [ "$1" = "health" ]; then
  printf '{"ok":true,"searcher":"dc-grep","schema_version":1,"capabilities":{"fixed_strings":true}}\n'
  exit 0
fi
if [ "$1" = "search" ]; then
  BODY=$(cat)
  case "$BODY" in
    *'"exclude_paths"'*)
      printf '{"ok":false,"error":"legacy binary received exclude_paths"}\n'
      exit 2
      ;;
  esac
  printf '%%s' "$BODY" | "$REAL" "$@"
  exit $?
fi
exec "$REAL" "$@"
`, real)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { //nolint:gosec // test wrapper script
		t.Fatal(err)
	}
	return wrapper
}

// On the partitioned fallback path (an older dcgrep binary without
// exclude_paths), a directory holding one refused file makes each sibling its
// own search, so a large one exceeds the fan-out bound. That is refused
// outright, with the numbers, rather than run as a sample: the message is
// pinned because it is the documented behaviour of the bound.
func TestGrepRefusesAFanOutPastTheSubsearchBound(t *testing.T) {
	f := newFixture(t)
	f.reg.deps.Grep = dcgrep.New(legacyDCGrepWrapper(t), f.root)
	for i := range grepMaxSubsearches + 88 {
		writeRepoFile(t, f.root, fmt.Sprintf("config/f%d.txt", i), "x\n")
	}
	writeRepoFile(t, f.root, "config/.env", "TOKEN=abc\n")

	res := f.call("devcouncil_grep", map[string]any{"pattern": "x", "include_ignored": true})
	if !res.IsError {
		t.Fatalf("a search needing %d sub-searches ran: %s", grepMaxSubsearches+88, res.Text)
	}
	// 600 files in config/ plus the fixture's root-level seed.txt, which is its
	// own target because the root also lies on the way to the refused file.
	want := "working around 1 withheld file(s) would take 601 separate searches, " +
		"over the limit of 512; search a narrower path — this is not a negative result, no search ran"
	if !strings.Contains(res.Text, want) {
		t.Errorf("refusal = %q, want it to contain %q", res.Text, want)
	}
}

// With engine-side exclude_paths support, a wide flat directory holding more
// than grepMaxSubsearches clean siblings beside a withheld .env completes in a
// single search instead of failing with the fan-out bound error.
func TestGrepSucceedsPastTheSubsearchBoundWithPathExclusions(t *testing.T) {
	f := newFixture(t)
	const siblings = grepMaxSubsearches + 88
	for i := range siblings {
		writeRepoFile(t, f.root, fmt.Sprintf("config/f%d.txt", i), fmt.Sprintf("match_%d\n", i))
	}
	writeRepoFile(t, f.root, "config/.env", "match_secret TOKEN=abc\n")

	payload := f.payload("devcouncil_grep", map[string]any{
		"pattern":         "match_",
		"path":            "config",
		"include_ignored": true,
		"max_results":     1000,
	})
	if payload["count"] != float64(siblings) {
		t.Errorf("count = %v, want %d", payload["count"], siblings)
	}
	if payload["files_searched"] != float64(siblings) {
		t.Errorf("files_searched = %v, want %d", payload["files_searched"], siblings)
	}
	for _, p := range grepPaths(t, payload) {
		if p == "config/.env" {
			t.Fatal("withheld file config/.env appeared in matches")
		}
	}
	withheld := jsonObj(t, payload["withheld"], "withheld")
	rules := jsonObj(t, withheld["rules"], "withheld.rules")
	if rules["config/.env"] != "path.secret_read" {
		t.Errorf("withheld rules = %v, want config/.env under path.secret_read", rules)
	}
}

// Against an older dcgrep binary without exclude_paths capability, Manvi falls
// back cleanly to partitioned search without sending exclude_paths or reading
// withheld files.
func TestGrepFallsBackToPartitionedSearchForOlderBinary(t *testing.T) {
	f := newFixture(t)
	f.reg.deps.Grep = dcgrep.New(legacyDCGrepWrapper(t), f.root)
	writeRepoFile(t, f.root, "cfg/.env", "TOKEN=abc123 needle\n")
	writeRepoFile(t, f.root, "cfg/app.go", "needle in app\n")
	writeRepoFile(t, f.root, "cfg/deep/x.go", "needle deep\n")
	writeRepoFile(t, f.root, "lib/y.go", "needle lib\n")
	writeRepoFile(t, f.root, "top.go", "needle top\n")

	payload := f.payload("devcouncil_grep", map[string]any{"pattern": "needle", "include_ignored": true})
	got := map[string]bool{}
	for _, p := range grepPaths(t, payload) {
		got[p] = true
	}
	for _, want := range []string{"cfg/app.go", "cfg/deep/x.go", "lib/y.go", "top.go"} {
		if !got[want] {
			t.Errorf("%s missing under legacy fallback: %v", want, got)
		}
	}
	if got["cfg/.env"] {
		t.Error("withheld file cfg/.env leaked under legacy fallback")
	}
	withheld := jsonObj(t, payload["withheld"], "withheld")
	rules := jsonObj(t, withheld["rules"], "withheld.rules")
	if rules["cfg/.env"] != "path.secret_read" {
		t.Errorf("withheld rules = %v, want cfg/.env under path.secret_read", rules)
	}
}

// When exclude_paths is supported, searching a directory with many siblings
// beside a withheld file issues exactly one excluded search subprocess per
// attempt instead of one per sibling target.
func TestGrepUsesSingleExcludedSearchSubprocessWhenWithheld(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper test requires POSIX sh")
	}
	f := newFixture(t)
	for i := range 25 {
		writeRepoFile(t, f.root, fmt.Sprintf("flat/f%d.txt", i), "needle visible\n")
	}
	writeRepoFile(t, f.root, "flat/.env", "needle secret\n")

	dir := t.TempDir()
	logFile := filepath.Join(dir, "excluded.log")
	wrapper := filepath.Join(dir, "dcgrep-count")
	script := fmt.Sprintf(`#!/bin/sh
REAL=%q
LOG=%q
if [ "$1" = "search" ]; then
  BODY=$(cat)
  case "$BODY" in
    *'"exclude_paths"'*) echo x >> "$LOG" ;;
  esac
  printf '%%s' "$BODY" | "$REAL" "$@"
  exit $?
fi
exec "$REAL" "$@"
`, testsupport.DCGrep(t), logFile)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { //nolint:gosec // test wrapper script
		t.Fatal(err)
	}
	f.reg.deps.Grep = dcgrep.New(wrapper, f.root)

	payload := f.payload("devcouncil_grep", map[string]any{
		"pattern":         "needle",
		"path":            "flat",
		"include_ignored": true,
	})
	if payload["count"] != float64(25) {
		t.Fatalf("count = %v, want 25", payload["count"])
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("reading excluded search log: %v", err)
	}
	calls := len(strings.Split(strings.TrimSpace(string(raw)), "\n"))
	if calls != 1 {
		t.Fatalf("excluded search subprocesses = %d, want 1", calls)
	}
}

// candidateRefusals is the cheap form of readRefusal for names the walk
// produced. If it were ever more lenient than the full judgement, the grep
// oracle would reopen, so this holds the two exactly equal across every shape of
// name the read gate has a rule for: names, case variants, nested names, hard
// links, directories named like credentials, and symlinks.
func TestCandidateRefusalsAgreeWithTheFullReadJudgement(t *testing.T) {
	f := newFixture(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "id_rsa"), []byte("key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, f.root, ".env", "TOKEN=abc\n")
	writeRepoFile(t, f.root, "cfg/.ENV", "TOKEN=abc\n")
	writeRepoFile(t, f.root, "cfg/.Env", "TOKEN=abc\n")
	writeRepoFile(t, f.root, "cfg/id_rsa", "key\n")
	writeRepoFile(t, f.root, "cfg/credentials.json", "{}\n")
	writeRepoFile(t, f.root, "a/b/c/.env.local", "TOKEN=abc\n")
	writeRepoFile(t, f.root, "a/b/server.pem", "key\n")
	writeRepoFile(t, f.root, "src/a.go", "package src\n")
	writeRepoFile(t, f.root, ".ssh/config", "Host x\n")
	writeRepoFile(t, f.root, ".aws/notes.txt", "n\n")
	writeRepoFile(t, f.root, "realdir/.env", "TOKEN=abc\n")
	writeRepoFile(t, f.root, "realdir/plain.txt", "plain\n")
	linkSecret(t, f.root, "secret.pem", "innocent.txt", "key\n")
	for link, target := range map[string]string{
		"linkdir":    filepath.Join(f.root, "realdir"),
		"linkfile":   filepath.Join(outside, "id_rsa"),
		"linkplain":  filepath.Join(f.root, "src", "a.go"),
		"sshlink":    filepath.Join(f.root, ".ssh"),
		"linkenvdir": filepath.Join(f.root, "realdir", ".env"),
	} {
		if err := os.Symlink(target, filepath.Join(f.root, link)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}

	names := []string{
		".env", "cfg/.ENV", "cfg/.Env", "cfg/id_rsa", "cfg/credentials.json",
		"a/b/c/.env.local", "a/b/server.pem", "src/a.go", ".ssh/config", ".aws/notes.txt",
		"secret.pem", "innocent.txt", "realdir/plain.txt",
		"linkdir/.env", "linkdir/plain.txt", "linkfile", "linkplain", "sshlink/config", "linkenvdir",
	}
	got := f.reg.candidateRefusals(names)
	for _, name := range names {
		want := f.reg.readRefusal(name)
		if got[name] != want {
			t.Errorf("%s: candidateRefusals = %q, readRefusal = %q", name, got[name], want)
		}
	}
}

// The shortcut may be less strict than nothing: for any name at all, built from
// an alphabet chosen to break path handling (dots, spaces, separators, Unicode
// variants, case folds, credential stems), candidateRefusals must refuse
// whatever readRefusal refuses. Where the file exists it must also be equal,
// which is what the fallback to the full judgement guarantees.
func TestCandidateRefusalsAreNeverMoreLenientOnHostileNames(t *testing.T) {
	f := newFixture(t)
	pieces := []string{
		".", "..", " ", "/", "//", "\\", "e", "n", "v", "E", "N", "V", "_", "-",
		"\u00e9", "e\u0301", "\u212a", "\u0131", "\u200b", "\u202e", "\x7f",
		"id_rsa", ".env", ".ENV", "env", "pem", ".pem", "key", "credentials", "secrets",
		".ssh", ".aws", "a", "b", "src", "CON", "nul", "COM1", "~", "%2e", ":",
	}
	rng := rand.New(rand.NewPCG(7, 11)) //nolint:gosec // seeded test-data generator, not a security use of randomness
	names := make([]string, 0, 600)
	for range 600 {
		var b strings.Builder
		for range 1 + rng.IntN(5) {
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}
		names = append(names, b.String())
	}
	created := 0
	for i, name := range names {
		if i%2 == 0 {
			continue
		}
		full := filepath.Join(f.root, filepath.FromSlash(name))
		if os.MkdirAll(filepath.Dir(full), 0o750) == nil && os.WriteFile(full, []byte("x\n"), 0o600) == nil {
			created++
		}
	}
	if created == 0 {
		t.Skip("the filesystem accepted none of the generated names")
	}
	got := f.reg.candidateRefusals(names)
	for _, name := range names {
		want := f.reg.readRefusal(name)
		if want != "" && got[name] == "" {
			t.Errorf("%q: readRefusal = %q but candidateRefusals admits it", name, want)
		}
		if got[name] != want {
			t.Errorf("%q: candidateRefusals = %q, readRefusal = %q", name, got[name], want)
		}
	}
}

func TestCleanNameRejectsEverythingThePlatformMayAlter(t *testing.T) {
	for _, bad := range []string{
		"", "a/", "/a", "a//b", "./a", "a/./b", "a/../b", "id_rsa.", "dir./x", "a b", "a\\b",
		"caf\u00e9", "e\u0301", "a\x00b", "CON", "con.txt", "a/NUL", "COM1.log", "lpt9",
	} {
		if cleanName(bad) {
			t.Errorf("cleanName(%q) = true", bad)
		}
	}
	for _, ok := range []string{".env", "src/a.go", "cfg/.ENV", "a-b_c/d.e.f", "COM10", "console.go"} {
		if !cleanName(ok) {
			t.Errorf("cleanName(%q) = false", ok)
		}
	}
}
