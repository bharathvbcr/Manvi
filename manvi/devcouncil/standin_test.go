package devcouncil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// A stand-in is this test binary copied under the name of a program the
// package runs (devmap, dcverify), with a sidecar next to it naming how it
// should behave. A #!/bin/sh script did the same job on unix and could not be
// run at all on Windows, where the test then failed on the spawn instead of
// reaching the behaviour it is about.
//
// The caller owns the stand-in's argv and environment (childenv scrubs the
// environment), so the mode cannot ride on either; the sidecar beside the
// executable is the one channel the caller cannot alter. The copy is a copy,
// not a hard link: Windows refuses to delete any name of a file that a
// running process has mapped, so a link to this binary would outlive the test
// and fail TempDir's cleanup.
const standinSidecar = "devcouncil-standin.json"

// standinSpec is the sidecar's content.
type standinSpec struct {
	// Mode is "devmap-failing-deps", "dcverify-slow", "dcverify-reply",
	// "git-listing", or "dcgrep-concurrency".
	Mode string `json:"mode"`
	// FailFile is the path whose deps query devmap-failing-deps fails.
	FailFile string `json:"fail_file,omitempty"`
	// RealGit is the git a git-listing stand-in runs for every command that
	// is not ls-files.
	RealGit string `json:"real_git,omitempty"`
	// Listing is what a git-listing stand-in does for ls-files: it writes
	// Stdout and Stderr, then kills itself when Kill is set and otherwise
	// exits with Exit.
	Listing *standinListing `json:"listing,omitempty"`
	// RealGrep is the dcgrep binary a dcgrep-concurrency stand-in delegates to.
	RealGrep string `json:"real_grep,omitempty"`
	// CoordinatorURL is the local test server URL that dcgrep-concurrency
	// contacts on partitioned subsearches.
	CoordinatorURL string `json:"coordinator_url,omitempty"`
	// FailTarget, if non-empty, makes dcgrep-concurrency exit non-zero when
	// searching that exact target path.
	FailTarget string `json:"fail_target,omitempty"`
	// DisableExcludePaths, when true, rewrites dcgrep's health reply to report
	// capabilities.exclude_paths = false so tests can cover the partitioned
	// subsearch fallback.
	DisableExcludePaths bool `json:"disable_exclude_paths,omitempty"`
	// Reply is what a dcverify-reply stand-in writes before exiting or killing itself.
	Reply *standinReply `json:"reply,omitempty"`
	// RPC configures persistent JSON-RPC stand-in modes ("dcverify-rpc", "devmap-rpc").
	RPC *standinRPC `json:"rpc,omitempty"`
}

type standinRPC struct {
	SpawnLog   string `json:"spawn_log,omitempty"`
	DelayMS    int    `json:"delay_ms,omitempty"`
	CrashAfter int    `json:"crash_after,omitempty"`
	HangOnDiff string `json:"hang_on_diff,omitempty"`
	Generation int    `json:"generation,omitempty"`
	DBPath     string `json:"db_path,omitempty"`
}

type standinReply struct {
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	Exit       int    `json:"exit,omitempty"`
	Kill       bool   `json:"kill,omitempty"`
	MarkerPath string `json:"marker_path,omitempty"`
}

type standinListing struct {
	Stdout string `json:"stdout,omitempty"`
	Stderr string `json:"stderr,omitempty"`
	Exit   int    `json:"exit,omitempty"`
	Kill   bool   `json:"kill,omitempty"`
}

// installStandin copies this test binary into a fresh directory as name (with
// .exe on Windows) beside a sidecar holding spec, and returns its path.
func installStandin(t testing.TB, name string, spec standinSpec) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("locating the test binary: %v", err)
	}
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dst := filepath.Join(dir, name)
	if err := copyExecutable(self, dst); err != nil {
		t.Fatalf("installing the %s stand-in: %v", name, err)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, standinSidecar), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dst
}

func copyExecutable(src, dst string) (err error) {
	in, err := os.Open(src) // #nosec G304 -- the running test binary
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700) // #nosec G302 G304 -- an executable test double in a temp dir
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// runStandinIfAsked runs the stand-in behaviour when this process is a copy
// installStandin made, and reports whether it did. TestMain calls it before
// anything else, so a stand-in never parses test flags or runs a test.
func runStandinIfAsked() (int, bool) {
	self, err := os.Executable()
	if err != nil {
		return 0, false
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(self), standinSidecar)) // #nosec G304 -- beside this executable
	if err != nil {
		return 0, false
	}
	var spec standinSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		fmt.Fprintf(os.Stderr, "stand-in sidecar unreadable: %v\n", err)
		return 2, true
	}
	switch spec.Mode {
	case "dcverify-slow":
		// Never answers within any bound the tests set.
		time.Sleep(30 * time.Second)
		return 0, true
	case "dcverify-reply":
		return dcverifyReply(spec.Reply), true
	case "devmap-failing-deps":
		return devmapFailingDeps(os.Args[1:], spec.FailFile), true
	case "git-listing":
		return gitListing(os.Args[1:], spec), true
	case "dcgrep-concurrency":
		return dcgrepConcurrency(os.Args[1:], spec), true
	case "dcverify-rpc":
		return dcverifyRPCStandin(os.Args[1:], spec.RPC), true
	case "devmap-rpc":
		return devmapRPCStandin(os.Args[1:], spec.RPC), true
	default:
		fmt.Fprintf(os.Stderr, "stand-in mode %q unknown\n", spec.Mode)
		return 2, true
	}
}

// devmapFailingDeps is a devmap whose index is healthy but whose `deps` fails
// for one file. args are what devmap.Client passes: "--json", the subcommand,
// then its arguments, with the queried file last.
func devmapFailingDeps(args []string, failFile string) int {
	if slices.Contains(args, "--help") {
		fmt.Println("      --graph-output <PATH>")
		return 0
	}
	sub := ""
	if len(args) > 1 {
		sub = args[1]
	}
	switch sub {
	case "status":
		fmt.Println(stubHealthy)
	case "deps":
		last := args[len(args)-1]
		if last == failFile {
			fmt.Fprintln(os.Stderr, "no such file in the index")
			return 3
		}
		item, err := json.Marshal(map[string]any{
			"items":  []map[string]string{{"source_file": last, "target_file": "dep-of-" + last}},
			"hidden": 0,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		fmt.Println(string(item))
	default:
		fmt.Println(`{"items":[],"hidden":0}`)
	}
	return 0
}

// gitListing is a git that answers ls-files with spec.Listing and hands every
// other command to the real git unchanged.
func gitListing(args []string, spec standinSpec) int {
	if !slices.Contains(args, "ls-files") || spec.Listing == nil {
		// A stand-in is a process of its own with nothing to cancel it but
		// its caller, which kills it; Background is the honest context.
		cmd := exec.CommandContext(context.Background(), spec.RealGit, args...) // #nosec G204 -- the git this test found on PATH, with the caller's arguments
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		err := cmd.Run()
		var exit *exec.ExitError
		switch {
		case err == nil:
			return 0
		case errors.As(err, &exit) && exit.ExitCode() > 0:
			return exit.ExitCode()
		default:
			fmt.Fprintf(os.Stderr, "git stand-in: running %s: %v\n", spec.RealGit, err)
			return 128
		}
	}
	l := spec.Listing
	_, _ = os.Stdout.WriteString(l.Stdout)
	_, _ = os.Stderr.WriteString(l.Stderr)
	if l.Kill {
		// A git that dies mid-listing: SIGKILL on unix, TerminateProcess on
		// Windows. Kill does not return when it works; a failed kill still
		// ends the stand-in as a killed process would, without exit 0.
		if self, err := os.FindProcess(os.Getpid()); err == nil {
			_ = self.Kill()
		}
		return 137
	}
	return l.Exit
}

// dcgrepConcurrency wraps the real dcgrep binary so tests can observe
// concurrent partitioned subsearches and simulate a failing target across
// platforms without shell scripts.
func dcgrepConcurrency(args []string, spec standinSpec) int {
	body, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dcgrep stand-in: reading stdin: %v\n", err)
		return 2
	}
	if spec.DisableExcludePaths && len(args) > 0 && args[0] == "health" {
		cmd := exec.CommandContext(context.Background(), spec.RealGrep, args...) // #nosec G204 G702 -- real dcgrep binary from test fixture
		cmd.Stdin = bytes.NewReader(body)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = os.Stderr
		if runErr := cmd.Run(); runErr != nil {
			var exit *exec.ExitError
			if errors.As(runErr, &exit) && exit.ExitCode() > 0 {
				return exit.ExitCode()
			}
			fmt.Fprintf(os.Stderr, "dcgrep stand-in: running %s health: %v\n", spec.RealGrep, runErr)
			return 128
		}
		var payload map[string]any
		if unmarshalErr := json.Unmarshal(out.Bytes(), &payload); unmarshalErr != nil {
			_, _ = os.Stdout.Write(out.Bytes())
			return 0
		}
		if caps, ok := payload["capabilities"].(map[string]any); ok {
			caps["exclude_paths"] = false
		}
		rewritten, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			_, _ = os.Stdout.Write(out.Bytes())
			return 0
		}
		_, _ = os.Stdout.Write(append(rewritten, '\n'))
		return 0
	}
	if len(args) > 0 && args[0] == "search" {
		var req struct {
			Path         string   `json:"path"`
			ExcludePaths []string `json:"exclude_paths"`
		}
		if json.Unmarshal(body, &req) == nil {
			isPartitioned := req.Path != "" && req.Path != "."
			isExcluded := len(req.ExcludePaths) > 0
			if spec.CoordinatorURL != "" && (isPartitioned || isExcluded) {
				endpoint := spec.CoordinatorURL + "/enter?target=" + url.QueryEscape(req.Path) +
					"&exclude=" + url.QueryEscape(strings.Join(req.ExcludePaths, ","))
				httpReq, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, endpoint, nil)
				if reqErr != nil {
					fmt.Fprintf(os.Stderr, "dcgrep stand-in: building coordinator request %s: %v\n", endpoint, reqErr)
					return 2
				}
				resp, reqErr := http.DefaultClient.Do(httpReq) // #nosec G107 G704 -- test stand-in talking to local httptest server
				if reqErr != nil {
					fmt.Fprintf(os.Stderr, "dcgrep stand-in: coordinator %s: %v\n", endpoint, reqErr)
					return 2
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			if isPartitioned && spec.FailTarget != "" && req.Path == spec.FailTarget {
				fmt.Fprintf(os.Stderr, "simulated subsearch failure on %s\n", req.Path)
				return 2
			}
		}
	}
	cmd := exec.CommandContext(context.Background(), spec.RealGrep, args...) // #nosec G204 G702 -- real dcgrep binary from test fixture
	cmd.Stdin = bytes.NewReader(body)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	runErr := cmd.Run()
	var exit *exec.ExitError
	switch {
	case runErr == nil:
		return 0
	case errors.As(runErr, &exit) && exit.ExitCode() > 0:
		return exit.ExitCode()
	default:
		fmt.Fprintf(os.Stderr, "dcgrep stand-in: running %s: %v\n", spec.RealGrep, runErr)
		return 128
	}
}

// dcverifyReply drains stdin, optionally records a marker file proving the
// child was spawned, emits configured stdout/stderr, and exits or kills itself.
func dcverifyReply(r *standinReply) int {
	_, _ = io.Copy(io.Discard, os.Stdin)
	if r == nil {
		return 0
	}
	if r.MarkerPath != "" {
		_ = os.WriteFile(r.MarkerPath, []byte("ran"), 0o600)
	}
	_, _ = os.Stdout.WriteString(r.Stdout)
	_, _ = os.Stderr.WriteString(r.Stderr)
	if r.Kill {
		if self, err := os.FindProcess(os.Getpid()); err == nil {
			_ = self.Kill()
		}
		return 137
	}
	return r.Exit
}
