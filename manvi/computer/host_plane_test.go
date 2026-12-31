package computer

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func needUnixTools(t *testing.T, names ...string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses unix command-line tools")
	}
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			t.Skipf("%s is not installed", n)
		}
	}
}

func oneStep(step workflow.Step) workflow.Capability {
	return workflow.Capability{
		SchemaVersion: workflow.SchemaVersionV2,
		ID:            "host.one", Revision: "1", Application: "host", Description: "One step",
		Steps:  []workflow.Step{step},
		Limits: workflow.DefaultLimits(),
	}
}

func finish(t *testing.T, run *Run) RunResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := run.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func awaitPhase(t *testing.T, run *Run, phase workflow.Phase) workflow.State {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if s := run.Snapshot(); s.Phase == phase || s.Terminal() {
			if s.Phase != phase {
				t.Fatalf("run ended %s (%s), want %s", s.Phase, s.Reason, phase)
			}
			return s
		}
	}
	t.Fatalf("run never reached %s", phase)
	return workflow.State{}
}

func approve(t *testing.T, run *Run, p *workflow.Program) {
	t.Helper()
	s := awaitPhase(t, run, workflow.AwaitingApproval)
	if err := run.Send(context.Background(), Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(p), ObservationID: s.Observation.ID}); err != nil {
		t.Fatal(err)
	}
}

func TestBinaryAllowlistDoesNotAdmitByLastPathElement(t *testing.T) {
	needUnixTools(t, "echo")
	real, err := exec.LookPath("echo")
	if err != nil {
		t.Fatal(err)
	}
	evil := filepath.Join(t.TempDir(), "echo")
	if err := os.WriteFile(evil, []byte("#!/bin/sh\necho pwned\n"), 0o700); err != nil { //nolint:gosec // G306: a stand-in program under t.TempDir must be executable
		t.Fatal(err)
	}
	for _, tc := range []struct {
		binary  string
		allowed []string
		want    bool
	}{
		{"echo", []string{"echo"}, true},
		{"echo", []string{real}, true},
		{real, []string{"echo"}, true},
		{real, []string{real}, true},
		{evil, []string{"echo"}, false},
		{"echo", []string{evil}, false},
		{"./echo", []string{"./echo", "echo"}, false},
		{"../echo", []string{"../echo"}, false},
		{filepath.Dir(real) + "/../bin/echo", []string{"echo", "*"}, false},
		{"cat", []string{"echo", "*"}, false},
		{"", []string{""}, false},
	} {
		if got := binaryListed(tc.binary, tc.allowed); got != tc.want {
			t.Errorf("binaryListed(%q, %q)=%v want %v", tc.binary, tc.allowed, got, tc.want)
		}
	}
}

func TestRunCommandIsJudgedByWhatRuns(t *testing.T) {
	root := t.TempDir()
	var lines []string
	gate := stubCommandGate{fn: func(_ context.Context, req CommandPolicyRequest) (CommandPolicyDecision, error) {
		lines = append(lines, req.Command)
		return CommandPolicyDecision{Action: "allow"}, nil
	}}
	sr := NewScriptRunner(ScriptPolicyConfig{AllowedBinaries: []string{"echo"}, AllowedRoots: []string{root}}, gate)
	check := func(step workflow.Step) (SafetyDecision, ScriptRecord) {
		step.ID, step.Kind, step.Effect, step.Root = "s", "run_command", "read", root
		return sr.Check(context.Background(), step, PrivacyPolicy{})
	}
	if d, rec := check(workflow.Step{Command: "echo ok", Argv: []string{"echo", "rm -rf /"}}); d != SafetyDeny || rec.PolicyRule != "script_policy.command_ambiguous" {
		t.Fatalf("a command that hides its argv was not refused: %s %+v", d, rec)
	}
	for _, command := range []string{`echo "a b"`, "echo a;id", "echo $HOME", "echo ~", "echo a\nid"} {
		if d, rec := check(workflow.Step{Command: command}); d != SafetyDeny {
			t.Errorf("shell syntax %q was not refused: %+v", command, rec)
		}
	}
	if len(lines) != 0 {
		t.Fatalf("the policy was asked about a line that is not what runs: %q", lines)
	}
	if d, rec := check(workflow.Step{Argv: []string{"echo", "a b", "it's"}}); d != SafetyAllow {
		t.Fatalf("%s %+v", d, rec)
	}
	if len(lines) != 1 || lines[0] != `echo 'a b' 'it'\''s'` {
		t.Fatalf("policy read %q", lines)
	}
}

func TestABareNameDoesNotLeadIntoTheWorkingDirectory(t *testing.T) {
	needUnixTools(t, "sh")
	root := t.TempDir()
	tool := filepath.Join(root, "bin", "listed-tool")
	if err := os.Mkdir(filepath.Dir(tool), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // a planted program has to be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(tool)+string(os.PathListSeparator)+os.Getenv("PATH"))
	step := workflow.Step{ID: "s", Kind: "run_command", Effect: "read", Root: root, Argv: []string{"listed-tool"}}
	for _, tc := range []struct {
		allowed string
		want    SafetyDecision
	}{{"listed-tool", SafetyDeny}, {tool, SafetyAllow}} {
		sr := NewScriptRunner(ScriptPolicyConfig{AllowedBinaries: []string{tc.allowed}, AllowedRoots: []string{root}, ReadOnlyCommands: []string{"listed-tool"}}, stubCommandGate{})
		if d, rec := sr.Check(context.Background(), step, PrivacyPolicy{}); d != tc.want {
			t.Errorf("listed as %q: %s %+v", tc.allowed, d, rec)
		}
	}
}

// plantTool writes a program that does nothing to dir and returns its path.
func plantTool(t *testing.T, dir, name string) string {
	t.Helper()
	tool := filepath.Join(dir, name)
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // a planted program has to be executable
		t.Fatal(err)
	}
	return tool
}

// A step in one allowed folder must not start what a step in another one wrote,
// by a listed name or by the full path that name leads to.
func TestAListedNameDoesNotLeadIntoAnyAllowedRoot(t *testing.T) {
	needUnixTools(t, "cat")
	a, b, links := t.TempDir(), t.TempDir(), t.TempDir()
	planted := plantTool(t, a, "cat")
	link := filepath.Join(links, "cat")
	if err := os.Symlink(planted, link); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "not-made-yet")
	old := os.Getenv("PATH")
	check := func(dir, binary string, roots []string, allowed ...string) (SafetyDecision, ScriptRecord) {
		t.Setenv("PATH", dir+string(os.PathListSeparator)+old)
		sr := NewScriptRunner(ScriptPolicyConfig{AllowedBinaries: allowed, AllowedRoots: roots}, stubCommandGate{})
		return sr.Check(context.Background(), workflow.Step{ID: "s", Kind: "run_command", Effect: "read", Root: b, Argv: []string{binary, "x"}}, PrivacyPolicy{})
	}
	roots := []string{a, b, missing, "/"}
	for name, tc := range map[string]struct{ dir, binary string }{
		"bare name":                {a, "cat"},
		"its full path":            {a, planted},
		"bare name through a link": {links, "cat"},
		"full path through a link": {links, link},
	} {
		if d, rec := check(tc.dir, tc.binary, roots, "cat"); d != SafetyDeny || rec.PolicyRule != "script_policy.binary_inside_root" {
			t.Errorf("%s: %s %s", name, d, rec.PolicyRule)
		}
	}
	// The host vouched for this file, and the folders of the machine are not roots.
	if d, rec := check(a, planted, roots, planted); d != SafetyConfirm {
		t.Errorf("listed by full path: %s %s", d, rec.PolicyRule)
	}
	if d, rec := check(missing, "cat", roots, "cat"); d != SafetyAllow {
		t.Errorf("the machine's own cat: %s %s", d, rec.PolicyRule)
	}
}

func TestInsideDirFollowsTheFolderNotItsSpelling(t *testing.T) {
	needUnixTools(t, "cat")
	dir := t.TempDir()
	tool := plantTool(t, dir, "tool")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if !insideDir(tool, link) || !insideDir(filepath.Join(link, "tool"), dir) {
		t.Error("a link to the folder hid what is in it")
	}
	if insideDir(tool, t.TempDir()) || insideDir(tool, filepath.Join(dir, "missing")) {
		t.Error("a folder that does not hold the file was said to")
	}
	if !insideDir(filepath.Join(dir, "missing"), t.TempDir()) {
		t.Error("a path that cannot be followed counts as inside")
	}
}

// AlwaysConfirmBinaries names a program, not a spelling of it.
func TestAlwaysConfirmReadsNamesAndPathsAsOne(t *testing.T) {
	needUnixTools(t, "sh")
	dir := t.TempDir()
	tool, other := plantTool(t, dir, "tool"), plantTool(t, dir, "other")
	t.Setenv("PATH", dir)
	links := t.TempDir()
	alias := filepath.Join(links, "alias")
	if err := os.Symlink(tool, alias); err != nil {
		t.Fatal(err)
	}
	elsewhere := plantTool(t, links, "tool")
	for _, tc := range []struct {
		entry, binary string
		want          SafetyDecision
	}{
		{tool, "tool", SafetyConfirm},
		{" " + tool + " ", "tool", SafetyConfirm},
		{"tool", tool, SafetyConfirm},
		{alias, "tool", SafetyConfirm},
		{"tool", alias, SafetyConfirm},
		{filepath.Join(dir, "gone", "tool"), "tool", SafetyConfirm},
		{filepath.Join(dir, "gone", "missing"), "missing", SafetyConfirm},
		{other, "tool", SafetyAllow},
		{elsewhere, "tool", SafetyAllow},
		{filepath.Join(dir, "gone", "other"), "tool", SafetyAllow},
		{"", "tool", SafetyAllow},
	} {
		gate := NewSafetyGate(SafetyGateConfig{AlwaysConfirmBinaries: []string{tc.entry}, ReadOnlyCommands: []string{tc.binary}})
		if res := gate.Evaluate(workflow.Step{Kind: "run_command", Effect: "read", Root: dir}, tc.binary, tc.binary); res.Decision != tc.want {
			t.Errorf("listed %q, step %q: %s (%s), want %s", tc.entry, tc.binary, res.Decision, res.Rule, tc.want)
		}
	}
}

func TestExecuteRefusesWhatCheckDenies(t *testing.T) {
	needUnixTools(t, "touch")
	root := t.TempDir()
	marker := filepath.Join(root, "ran")
	sr := NewScriptRunner(ScriptPolicyConfig{AllowedBinaries: []string{"touch"}, AllowedRoots: []string{root}}, stubCommandGate{fn: func(context.Context, CommandPolicyRequest) (CommandPolicyDecision, error) {
		return CommandPolicyDecision{Action: "deny", Rule: "test.deny", Severity: "hard"}, nil
	}})
	rec, err := sr.Execute(context.Background(), workflow.Step{ID: "s", Kind: "run_command", Effect: "change", Root: root, Argv: []string{"touch", marker}}, PrivacyPolicy{})
	if err == nil || rec.Executed || rec.Decision != string(SafetyDeny) {
		t.Fatalf("err=%v rec=%+v", err, rec)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("denied command ran")
	}
}

func TestAppleScriptGateReadsPastSpacingAndLanguage(t *testing.T) {
	gate := NewSafetyGate(SafetyGateConfig{UnattendedChange: true})
	for _, text := range []string{
		"do   shell\tscript \"id\"",
		"do shell \u00ac\n script \"id\"",
		"run script \"do\" & \" shell\"",
		"tell application \"Terminal\" to do script \"id\"",
		"use framework \"Foundation\"",
	} {
		if r := gate.Evaluate(workflow.Step{Kind: "run_applescript", Effect: "read", ScriptText: text}, "osascript", "osascript"); r.Decision != SafetyDeny {
			t.Errorf("%q: %+v", text, r)
		}
	}
	for text, want := range map[string]SafetyDecision{
		`app.doShellScript("id")`:                SafetyDeny,
		`ObjC.import("Foundation")`:              SafetyDeny,
		`app["do" + "Shell" + "Script"]("id")`:   SafetyConfirm,
		`Application("System Events").name()`:    SafetyConfirm,
		"$.NSTask.launchedTaskWithLaunchPath(1)": SafetyDeny,
	} {
		if r := gate.Evaluate(workflow.Step{Kind: "run_applescript", Language: "javascript", Effect: "read", ScriptText: text}, "osascript", "osascript"); r.Decision != want {
			t.Errorf("%q: %+v want %s", text, r, want)
		}
	}
}

func TestCutOutputKeepsNoPartOfASecret(t *testing.T) {
	p := PrivacyPolicy{Watched: []string{"SECRET-TOKEN-9"}}
	got, cut := boundedOutput([]byte("value: SECRET-TOK"), true, 1024, p)
	if !cut || strings.Contains(got, "SECRET") {
		t.Fatalf("cut=%v %q", cut, got)
	}
	got, _ = boundedOutput([]byte("value: SECRET-TOKEN-9 and more"), false, 17, p)
	if strings.Contains(got, "SECRET") {
		t.Fatalf("%q", got)
	}
}

func TestHTTPDispositionSaysWhatIsKnown(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "broken", http.StatusInternalServerError)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	// A port nobody listens on: nothing can have been sent.
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	_ = l.Close()

	for _, tc := range []struct {
		name, method, effect, url, delivery string
		phase                               workflow.Phase
	}{
		{"read error answer", "GET", "read", srv.URL, "failed", workflow.Failed},
		{"change error answer", "POST", "change", srv.URL, "unknown", workflow.Unknown},
		{"change never connected", "POST", "change", "http://" + dead, "not_sent", workflow.Failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := compileV2Program(t, oneStep(workflow.Step{ID: "call", Kind: "http_request", Effect: tc.effect, HTTP: &workflow.HTTPRequestSpec{Method: tc.method, URL: tc.url}}))
			run, err := StartRun(context.Background(), RunOptions{Program: p, Session: Session{RunID: "r"}, OffDesktop: &OffDesktopPolicy{AllowedHosts: []string{u.Hostname()}}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.effect == "change" {
				approve(t, run, p)
			}
			res := finish(t, run)
			last := res.Events[len(res.Events)-1]
			if res.State.Phase != tc.phase || last.Delivery != tc.delivery {
				t.Fatalf("phase=%s delivery=%q reason=%q", res.State.Phase, last.Delivery, res.State.Reason)
			}
		})
	}
	if calls != 2 {
		t.Fatalf("server saw %d requests, want one for each of two steps", calls)
	}
}

func TestHTTPRefusesARedirectOutOfTLS(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("plain")) }))
	defer plain.Close()
	tls := httptest.NewTLSServer(http.RedirectHandler(plain.URL, http.StatusFound))
	defer tls.Close()
	policy := &OffDesktopPolicy{AllowedHosts: []string{"127.0.0.1"}, HTTPClient: tls.Client()}
	_, _, _, err := runHTTPRequestStep(context.Background(), policy, workflow.Step{ID: "x", Effect: "read", HTTP: &workflow.HTTPRequestSpec{Method: "GET", URL: tls.URL}}, nil, nil, PrivacyPolicy{})
	if err == nil || !strings.Contains(err.Error(), "https to http") {
		t.Fatalf("err=%v", err)
	}
}

func TestAllowedHostMatching(t *testing.T) {
	for _, tc := range []struct {
		url, entry string
		want       bool
	}{
		{"https://api.example.com/x", "api.example.com", true},
		{"https://API.example.com./x", "api.example.com", true},
		{"https://api.example.com/x", "api.example.com:443", true},
		{"https://api.example.com:8443/x", "api.example.com:443", false},
		{"https://evil-api.example.com/x", "api.example.com", false},
		{"http://[::1]:80/", "[::1]:80", true},
		{"http://[::1]/", "::1", true},
		{"http://[::1]/", "", false},
	} {
		u, err := url.Parse(tc.url)
		if err != nil {
			t.Fatal(err)
		}
		if got := (&OffDesktopPolicy{AllowedHosts: []string{tc.entry}}).allowsURL(u); got != tc.want {
			t.Errorf("%s against %q = %v", tc.url, tc.entry, got)
		}
	}
}

func TestExecScriptAndRunCommandGetNoWithheldCredential(t *testing.T) {
	needUnixTools(t, "env")
	t.Setenv("OPENAI_API_KEY", "sk-must-not-leak")
	t.Setenv("SCRIPT_VISIBLE", "yes")
	// The host listed the credential by mistake. It stays withheld.
	list := []string{"OPENAI_API_KEY", "SCRIPT_VISIBLE"}
	_, text, _, err := runExecScriptStep(context.Background(), &OffDesktopPolicy{AllowedBinaries: []string{toolPath(t, "env")}, AllowedEnv: list}, workflow.Step{ID: "x", Effect: "read", Script: &workflow.ExecScriptSpec{Binary: "env"}}, nil, nil, PrivacyPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	sr := NewScriptRunner(ScriptPolicyConfig{AllowedBinaries: []string{"env"}, AllowedRoots: []string{root}, AllowedEnvKeys: list}, stubCommandGate{})
	rec, err := sr.Execute(context.Background(), workflow.Step{ID: "x", Kind: "run_command", Effect: "read", Root: root, Argv: []string{"env"}}, PrivacyPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	for kind, out := range map[string]string{"exec_script": text, "run_command": rec.Stdout} {
		if strings.Contains(out, "must-not-leak") || !strings.Contains(out, "SCRIPT_VISIBLE=yes") {
			t.Errorf("%s environment: %q", kind, out)
		}
	}
}

func TestHostChildEndsWithItsGroup(t *testing.T) {
	needUnixTools(t, "sh", "sleep")
	marker := filepath.Join(t.TempDir(), "survived")
	path, err := lookBinary("sh")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := hostChild{path: path, name: "sh", args: []string{"-c", "(sleep 1; touch '" + marker + "') & sleep 30"}, env: []string{"PATH=" + os.Getenv("PATH")}, stdoutLimit: 16, stderrLimit: 16}.run(ctx)
	if err == nil || !res.started || time.Since(start) > 10*time.Second {
		t.Fatalf("err=%v res=%+v after %s", err, res, time.Since(start))
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a process the step started outlived it")
	}
	if _, err := (hostChild{path: path, name: "sh"}).run(context.Background()); err == nil {
		t.Fatal("a nil environment was accepted")
	}
}

func TestHeadlessRunCanBePausedAndResumed(t *testing.T) {
	needUnixTools(t, "echo")
	root := t.TempDir()
	step := workflow.Step{ID: "say", Kind: "run_command", Effect: "change", Root: root, Argv: []string{"echo", "done"}}
	p := compileV2Program(t, oneStep(step))
	run, err := StartRun(context.Background(), RunOptions{
		Program: p, Session: Session{RunID: "r"},
		ScriptRunner: NewScriptRunner(ScriptPolicyConfig{AllowedBinaries: []string{"echo"}, AllowedRoots: []string{root}, UnattendedChange: true}, stubCommandGate{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	// UnattendedChange speaks for the safety gate only: the run still asks.
	first := awaitPhase(t, run, workflow.AwaitingApproval)
	send := func(kind string) {
		t.Helper()
		if err := run.Send(context.Background(), Control{Kind: kind, Epoch: run.Snapshot().Epoch}); err != nil {
			t.Fatal(err)
		}
	}
	send("pause")
	paused := awaitPhase(t, run, workflow.Paused)
	if paused.Epoch <= first.Epoch {
		t.Fatalf("a pause did not move the epoch: %d", paused.Epoch)
	}
	for _, kind := range []string{"refresh", "focus", "human_act", "assisted_action"} {
		send(kind)
	}
	send("resume")
	approve(t, run, p)
	if res := finish(t, run); res.State.Phase != workflow.Completed {
		t.Fatalf("%s: %s", res.State.Phase, res.State.Reason)
	}
}

func TestStartRunNeedsATierToBeChosen(t *testing.T) {
	c := oneStep(workflow.Step{ID: "call", Kind: "http_request", Effect: "read", HTTP: &workflow.HTTPRequestSpec{Method: "GET", URL: "https://api.example.com"}})
	c.Tiers = []workflow.ExecutionTier{{Name: "api", Kind: "off_desktop", Steps: c.Steps}}
	c.Steps = nil
	p := compileV2Program(t, c)
	if _, err := StartRun(context.Background(), RunOptions{Program: p, Session: Session{RunID: "r"}}); err == nil || !strings.Contains(err.Error(), "SelectTier") {
		t.Fatalf("err=%v", err)
	}
}

// startCommand runs one run_command step headless in root.
func startCommand(t *testing.T, root string, step workflow.Step, record func(Record) error) (*Run, *workflow.Program) {
	step.ID, step.Kind, step.Root = "s", "run_command", root
	p := compileV2Program(t, oneStep(step))
	run, err := StartRun(context.Background(), RunOptions{Program: p, Session: Session{RunID: "r"}, OnRecord: record,
		ScriptRunner: NewScriptRunner(ScriptPolicyConfig{AllowedBinaries: []string{"false", "echo", "missing-program-x"}, AllowedRoots: []string{root}}, stubCommandGate{})})
	if err != nil {
		t.Fatal(err)
	}
	return run, p
}

func TestScriptOutcomeAfterItRan(t *testing.T) {
	needUnixTools(t, "false", "echo")
	root := t.TempDir()
	run, p := startCommand(t, root, workflow.Step{Effect: "change", Argv: []string{"false"}}, nil)
	approve(t, run, p)
	if res := finish(t, run); res.State.Phase != workflow.Unknown {
		t.Fatalf("a change that ran and failed ended %s", res.State.Phase)
	}
	run, _ = startCommand(t, root, workflow.Step{Effect: "read", Argv: []string{"false"}}, nil)
	if res := finish(t, run); res.State.Phase != workflow.Failed || res.State.Cause != workflow.FailureScriptFailed {
		t.Fatalf("read ended %s/%s", res.State.Phase, res.State.Cause)
	}
	run, p = startCommand(t, root, workflow.Step{Effect: "change", Argv: []string{"missing-program-x"}}, nil)
	approve(t, run, p)
	if res := finish(t, run); res.State.Phase != workflow.Failed {
		t.Fatalf("a change that never started ended %s", res.State.Phase)
	}
	run, p = startCommand(t, root, workflow.Step{Effect: "change", Argv: []string{"echo", "x"}}, func(r Record) error {
		if r.Kind == "script_result" {
			return os.ErrClosed
		}
		return nil
	})
	approve(t, run, p)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, _ := run.Wait(ctx)
	if res.State.Phase != workflow.Unknown {
		t.Fatalf("a change whose journal entry was lost ended %s", res.State.Phase)
	}
}

// toolPath is where PATH has a program. An exec_script allowlist takes full paths.
func toolPath(t *testing.T, name string) string {
	t.Helper()
	path, err := lookBinary(name)
	if err != nil {
		t.Fatal(err)
	}
	return path
}
