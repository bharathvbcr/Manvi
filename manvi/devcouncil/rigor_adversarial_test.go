package devcouncil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcverify"
)

const advOneFileDiff = `diff --git a/src/a.go b/src/a.go
--- a/src/a.go
+++ b/src/a.go
@@ -1,0 +1,1 @@
+const answer = 42
`

const advCleanRigorReply = `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":["src/a.go"],"coverage_gaps":[]}`

func dcverifyStandin(t *testing.T, reply standinReply) string {
	t.Helper()
	return installStandin(t, "dcverify", standinSpec{
		Mode:  "dcverify-reply",
		Reply: &reply,
	})
}

func runRigorStandin(t *testing.T, reply standinReply, planned []string, coverage string) (*dcverify.Result, error) {
	t.Helper()
	client := rigorClient{
		Binary:  dcverifyStandin(t, reply),
		Timeout: 5 * time.Second,
		Root:    t.TempDir(),
	}
	return client.run(t.Context(), advOneFileDiff, planned, coverage)
}

func writeMinimalLCOV(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lcov.info")
	if err := os.WriteFile(path, []byte("SF:src/a.go\nDA:1,1\nend_of_record\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRigorAdversarialMisbehavingRepliesAreErrorsNotCleanReports mirrors
// DevCouncil's dcverify contract: every malformed, non-OK, truncated, or
// crashing child reply must return an error and a nil result.
func TestRigorAdversarialMisbehavingRepliesAreErrorsNotCleanReports(t *testing.T) {
	cases := []struct {
		name  string
		reply standinReply
	}{
		{"output that is not JSON", standinReply{Stdout: "this is not json\n"}},
		{"nothing at all on stdout", standinReply{Stdout: ""}},
		{"non-zero exit with no explanation", standinReply{Exit: 1}},
		{"verifier error reply", standinReply{Stdout: `{"ok":false,"error":"the diff could not be parsed at line 3"}` + "\n", Exit: 2}},
		{"verifier error reply with no reason", standinReply{Stdout: `{"ok":false}` + "\n", Exit: 2}},
		{"well-formed reply omitting ok", standinReply{Stdout: `{"files":1,"in_scope":["src/a.go"],"orphans":[],"findings":[]}` + "\n"}},
		{"JSON array where object belongs", standinReply{Stdout: "[]\n"}},
		{"JSON null", standinReply{Stdout: "null\n"}},
		{"truncated JSON document", standinReply{Stdout: `{"ok":true,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"find`}},
		{"two JSON documents concatenated", standinReply{Stdout: `{"ok":true,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":0,"in_scope":[],"orphans":[],"findings":[]}{"ok":true,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":99}` + "\n"}},
		{"binary killed by signal", standinReply{Kill: true}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := runRigorStandin(t, tc.reply, nil, "")
			if err == nil {
				t.Fatalf("must be an error, got clean result: %+v", result)
			}
			if result != nil {
				t.Fatalf("an error must not also carry a result: %+v", result)
			}
		})
	}
}

// TestRigorAdversarialRedactsMalformedStdout verifies that raw stdout never
// leaks into errors from rigorClient.run, Gap.Detail, or Report.Degraded, while
// reporting the stdout byte count.
func TestRigorAdversarialRedactsMalformedStdout(t *testing.T) {
	const sentinel = "SENTINEL_RAW_STDOUT_DO_NOT_ECHO_98765"
	rawStdout := "raw diff leak: " + sentinel + "\n"

	for _, tc := range []struct {
		name  string
		reply standinReply
	}{
		{
			name:  "exit zero malformed stdout",
			reply: standinReply{Stdout: rawStdout, Exit: 0},
		},
		{
			name:  "non-zero exit malformed stdout",
			reply: standinReply{Stdout: rawStdout, Stderr: "panic: parser failed", Exit: 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := dcverifyStandin(t, tc.reply)
			res, err := (rigorClient{Binary: bin, Timeout: 5 * time.Second}).run(t.Context(), advOneFileDiff, nil, "")
			if err == nil || res != nil {
				t.Fatalf("run = (%+v, %v), want nil result and error", res, err)
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Fatalf("rigorClient.run error leaked raw stdout sentinel: %q", err.Error())
			}
			if tc.reply.Exit == 0 && !strings.Contains(err.Error(), "bytes on stdout") {
				t.Errorf("exit-zero parse error should report stdout byte count, got %q", err.Error())
			}

			r := &Registry{}
			r.deps.VerifierBinary = bin
			gaps, _, degraded := r.runRigor(t.Context(), advOneFileDiff, nil, "TASK-REDACT")
			if len(gaps) != 1 {
				t.Fatalf("want 1 gap, got %+v", gaps)
			}
			if strings.Contains(gaps[0].Detail, sentinel) {
				t.Fatalf("Gap.Detail leaked raw stdout sentinel: %q", gaps[0].Detail)
			}
			if len(degraded) != 1 {
				t.Fatalf("want 1 degraded entry, got %v", degraded)
			}
			if strings.Contains(degraded[0], sentinel) {
				t.Fatalf("Report.Degraded leaked raw stdout sentinel: %q", degraded[0])
			}
		})
	}
}

// TestRigorAdversarialCapsStderrAt512BytesOnRuneBoundary verifies that stderr
// previews on non-zero parse failure are capped at 512 bytes on a valid UTF-8
// rune boundary.
func TestRigorAdversarialCapsStderrAt512BytesOnRuneBoundary(t *testing.T) {
	// Place a 3-byte UTF-8 rune ("€") straddling byte 512 (bytes 511, 512, 513)
	// followed by a tail marker that must not appear in the returned error.
	const tailMarker = "TAIL_BEYOND_512_MUST_NOT_APPEAR"
	stderr := strings.Repeat("a", 511) + "€" + strings.Repeat("z", 200) + tailMarker

	_, err := runRigorStandin(t, standinReply{
		Stdout: "not json",
		Stderr: stderr,
		Exit:   2,
	}, nil, "")
	if err == nil {
		t.Fatal("expected error for non-zero exit with unparseable stdout")
	}
	msg := err.Error()
	if !utf8.ValidString(msg) {
		t.Fatalf("error message is not valid UTF-8: %q", msg)
	}
	if strings.Contains(msg, tailMarker) {
		t.Fatalf("error message leaked stderr past 512-byte cap: %q", msg)
	}
	if !strings.Contains(msg, "…") {
		t.Errorf("truncated stderr preview should end with ellipsis, got %q", msg)
	}
}

// TestRigorAdversarialInvalidPostDecodeRepliesAreRefused exercises every
// invariant enforced by dcverify's post-decode validation.
func TestRigorAdversarialInvalidPostDecodeRepliesAreRefused(t *testing.T) {
	cases := []struct {
		name    string
		json    string
		want    string
		profile bool
	}{
		{
			name: "unknown gate",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[{"gate":"licence_scan","severity":"blocking","strength":"proven","path":"src/a.go","line":4,` +
				`"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "cannot map to a gap",
		},
		{
			name: "unknown severity",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[{"gate":"secret_scan","severity":"informational","strength":"proven","path":"src/a.go","line":4,` +
				`"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "severity",
		},
		{
			name: "empty severity",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[{"gate":"secret_scan","severity":"","strength":"proven","path":"src/a.go","line":4,` +
				`"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "severity",
		},
		{
			name: "finding line zero",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[{"gate":"stub_detection","severity":"advisory","strength":"proven","path":"src/a.go","line":0,` +
				`"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "names no line",
		},
		{
			name: "finding negative line",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[{"gate":"stub_detection","severity":"advisory","strength":"proven","path":"src/a.go","line":-3,` +
				`"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "names no line",
		},
		{
			name: "finding absolute path",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[{"gate":"secret_scan","severity":"blocking","strength":"proven","path":"/etc/passwd","line":1,` +
				`"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "absolute",
		},
		{
			name: "finding traversal path",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[{"gate":"secret_scan","severity":"blocking","strength":"proven","path":"../secret.txt","line":1,` +
				`"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "climbs out",
		},
		{
			name: "finding control byte in path",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[{"gate":"secret_scan","severity":"blocking","strength":"proven","path":"src/a\u001b.go","line":1,` +
				`"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "control byte",
		},
		{
			name: "finding backslash in path",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[{"gate":"secret_scan","severity":"blocking","strength":"proven","path":"src\\a.go","line":1,` +
				`"evidence":"x","message":"y"}],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "backslash",
		},
		{
			name: "in_scope traversal path",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["../elsewhere/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "climbs out",
		},
		{
			name: "orphan absolute path",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":[],"orphans":["/tmp/x.go"],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "absolute",
		},
		{
			name: "untouched_planned traversal path",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":["../../outside.go"],` +
				`"findings":[],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "climbs out",
		},
		{
			name: "coverage_unmeasured control byte",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":["src/a\u0000.go"],"coverage_gaps":[]}`,
			want: "control byte",
		},
		{
			name: "negative file count",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":-1,"in_scope":[],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "not a count",
		},
		{
			name: "scope count mismatch",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":9,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":[],"coverage_gaps":[]}`,
			want: "classified",
		},
		{
			name: "coverage gaps without coverage profile",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":[],"coverage_gaps":[{"path":"src/a.go",` +
				`"added_lines":3,"uncovered_lines":[1,2]}]}`,
			want: "without a coverage profile",
		},
		{
			name: "coverage gap traversal path",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":[],"coverage_gaps":[{"path":"../a.go",` +
				`"added_lines":3,"uncovered_lines":[1]}]}`,
			want:    "climbs out",
			profile: true,
		},
		{
			name: "coverage gap zero added lines",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":[],"coverage_gaps":[{"path":"src/a.go",` +
				`"added_lines":0,"uncovered_lines":[1]}]}`,
			want:    "nothing to cover",
			profile: true,
		},
		{
			name: "coverage gap empty uncovered lines",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":[],"coverage_gaps":[{"path":"src/a.go",` +
				`"added_lines":3,"uncovered_lines":[]}]}`,
			want:    "not a gap",
			profile: true,
		},
		{
			name: "coverage gap more uncovered than added",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":[],"coverage_gaps":[{"path":"src/a.go",` +
				`"added_lines":1,"uncovered_lines":[1,2,3]}]}`,
			want:    "above one is not a measurement",
			profile: true,
		},
		{
			name: "coverage gap non-positive uncovered line",
			json: `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":[],` +
				`"findings":[],"coverage_unmeasured":[],"coverage_gaps":[{"path":"src/a.go",` +
				`"added_lines":2,"uncovered_lines":[0]}]}`,
			want:    "names no line",
			profile: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			coverage := ""
			if tc.profile {
				coverage = writeMinimalLCOV(t)
			}
			result, err := runRigorStandin(t, standinReply{Stdout: tc.json + "\n"}, nil, coverage)
			if err == nil {
				t.Fatalf("must be refused, got: %+v", result)
			}
			if result != nil {
				t.Fatalf("a refusal must not also carry a result: %+v", result)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refused for wrong reason: got %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

// TestRigorAdversarialValidReplyWithAllKnownGatesIsAccepted confirms that valid
// replies covering every known finding gate, both severities, and valid
// coverage gaps pass validateRigorResult cleanly.
func TestRigorAdversarialValidReplyWithAllKnownGatesIsAccepted(t *testing.T) {
	replyJSON := `{"ok":true,"schema_version":2,"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]},"files":1,"in_scope":["src/a.go"],"orphans":[],"untouched_planned":["src/b.go"],` +
		`"findings":[` +
		`{"gate":"secret_scan","severity":"blocking","strength":"proven","path":"src/a.go","line":1,"evidence":"e","message":"m"},` +
		`{"gate":"stub_detection","severity":"blocking","strength":"proven","path":"src/a.go","line":2,"evidence":"e","message":"m"},` +
		`{"gate":"stub_allowed","severity":"advisory","strength":"proven","path":"src/a.go","line":3,"evidence":"e","message":"m"},` +
		`{"gate":"assert_free_test","severity":"advisory","strength":"proven","path":"src/a_test.go","line":4,"evidence":"e","message":"m"},` +
		`{"gate":"skipped_test","severity":"advisory","strength":"proven","path":"src/a_test.go","line":5,"evidence":"e","message":"m"},` +
		`{"gate":"runner_hijack","severity":"blocking","strength":"proven","path":"tests/conftest.py","line":6,"evidence":"e","message":"m"},` +
		`{"gate":"lean_tcb","severity":"blocking","strength":"proven","path":"specs/P.lean","line":7,"evidence":"e","message":"m"}` +
		`],"coverage_unmeasured":[],"coverage_gaps":[{"path":"src/a.go","added_lines":2,"uncovered_lines":[1,2]}]}`

	res, err := runRigorStandin(t, standinReply{Stdout: replyJSON + "\n"}, []string{"src/a.go", "src/b.go"}, writeMinimalLCOV(t))
	if err != nil {
		t.Fatalf("valid reply must be accepted, got error: %v", err)
	}
	if res == nil || len(res.Findings) != 7 || len(res.Coverage().Gaps) != 1 {
		t.Fatalf("unexpected decoded result: %+v", res)
	}
}

// TestRigorAdversarialNewlineBearingPlannedPathsRefusedBeforeSpawn verifies
// that planned paths containing '\n' or '\r' are refused before runProc ever
// starts the verifier child process, and map to did-not-run in runRigor.
func TestRigorAdversarialNewlineBearingPlannedPathsRefusedBeforeSpawn(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
	}{
		{"line feed", "src/two\nlines.go"},
		{"carriage return", "src/two\rlines.go"},
		{"crlf", "src/two\r\nlines.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "spawned.marker")
			bin := dcverifyStandin(t, standinReply{
				Stdout:     advCleanRigorReply + "\n",
				MarkerPath: marker,
			})

			res, err := (rigorClient{Binary: bin, Timeout: 5 * time.Second}).run(
				t.Context(), advOneFileDiff, []string{"src/ok.go", tc.path}, "",
			)
			if err == nil || res != nil {
				t.Fatalf("planned path %q must be refused, got (%+v, %v)", tc.path, res, err)
			}
			if !strings.Contains(err.Error(), "line break") {
				t.Errorf("refused for wrong reason: %v", err)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatal("verifier child process was spawned despite invalid planned path")
			}

			r := &Registry{}
			r.deps.VerifierBinary = bin
			gaps, _, degraded := r.runRigor(t.Context(), advOneFileDiff, []string{"src/ok.go", tc.path}, "TASK-NL")
			if len(gaps) != 1 || gaps[0].Type != gapRigorDidNotRun || !gaps[0].Blocking {
				t.Fatalf("runRigor gaps = %+v, want one blocking %s gap", gaps, gapRigorDidNotRun)
			}
			if len(degraded) != 1 || !strings.Contains(degraded[0], "line break") {
				t.Fatalf("runRigor degraded = %v, want entry mentioning line break", degraded)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatal("verifier child process was spawned via runRigor despite invalid planned path")
			}
		})
	}
}

// TestRigorAdversarialHealthProbeRefusesMissingSchemaVersionAndWrongIdentity
// verifies rigorClient.available fails closed when schema_version is absent,
// mismatched, or the verifier identity/ok flag is wrong.
func TestRigorAdversarialHealthProbeRefusesMissingSchemaVersionAndWrongIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		json string
		want string
	}{
		{
			name: "missing schema_version",
			json: `{"ok":true,"verifier":"dc-verify"}`,
			want: "no schema_version",
		},
		{
			name: "zero schema_version",
			json: `{"ok":true,"verifier":"dc-verify","schema_version":0}`,
			want: "speaks schema 0",
		},
		{
			name: "stale v1 schema_version",
			json: `{"ok":true,"verifier":"dc-verify","schema_version":1}`,
			want: "speaks schema 1",
		},
		{
			name: "future schema_version",
			json: `{"ok":true,"verifier":"dc-verify","schema_version":3}`,
			want: "speaks schema 3",
		},
		{
			name: "wrong verifier identity",
			json: `{"ok":true,"verifier":"dc-store","schema_version":2}`,
			want: "identified itself",
		},
		{
			name: "ok false",
			json: `{"ok":false,"verifier":"dc-verify","schema_version":2}`,
			want: "no reason given",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := dcverifyStandin(t, standinReply{Stdout: tc.json + "\n"})
			err := (rigorClient{Binary: bin}).available(t.Context())
			if err == nil {
				t.Fatal("health probe must fail closed")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("health error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}

	t.Run("valid health reply with nonzero exit", func(t *testing.T) {
		bin := dcverifyStandin(t, standinReply{
			Stdout: `{"ok":true,"verifier":"dc-verify","schema_version":2}` + "\n",
			Exit:   1,
		})
		if err := (rigorClient{Binary: bin}).available(t.Context()); err == nil {
			t.Fatal("health probe must fail closed when process exits nonzero even with valid JSON")
		}
	})

	t.Run("valid health reply", func(t *testing.T) {
		bin := dcverifyStandin(t, standinReply{Stdout: `{"ok":true,"verifier":"dc-verify","schema_version":2}` + "\n"})
		if err := (rigorClient{Binary: bin}).available(t.Context()); err != nil {
			t.Fatalf("valid health reply should succeed, got %v", err)
		}
	})
}
