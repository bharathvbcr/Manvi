package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session/sessiontest"
)

func runReviewWithProgress(t *testing.T, repoDir, base, head, progressPath string) (stdout, notes string, code int) {
	t.Helper()
	t.Setenv(reviewProgressFileEnv, progressPath)
	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			NewProvider: func(context.Context) (llm.Provider, string, error) {
				return &fakeReviewCLIProvider{reply: `{"summary":"ok","findings":[]}`}, "fake-model", nil
			},
			AllowBuiltinRedaction: true,
			NewSessionLog:         newSessionLog,
			SessionStore:          sessiontest.NewStore(t, t.TempDir()),
		},
	}
	var out, noteBuf bytes.Buffer
	err := reviewCommandWithModule(t.Context(), &out, &noteBuf, nil, []string{
		"--checkout", repoDir, "--base", base, "--head", head,
		"--allow-egress", serve.PRReviewEndpointAnthropicAPI, "--json",
	}, mod)
	if _, set := os.LookupEnv(reviewProgressFileEnv); set {
		t.Errorf("%s is still set for the review's child processes", reviewProgressFileEnv)
	}
	return out.String(), noteBuf.String(), statusFor(err, &noteBuf)
}

func TestReviewCommandWritesProgressLines(t *testing.T) {
	repoDir, base, head := initReviewTestRepo(t)
	path := filepath.Join(t.TempDir(), "progress.ndjson")
	// What is already there is kept: the file is only ever appended to.
	if err := os.WriteFile(path, []byte("earlier\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, _, code := runReviewWithProgress(t, repoDir, base, head, path)
	if code != 11 || !json.Valid([]byte(stdout)) {
		t.Fatalf("exit = %d, stdout = %q", code, stdout)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: a path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		`earlier`,
		`{"schema":"manvi.review_progress/v1","phase":"scope","reviewers_done":0,"reviewers_total":0,"findings":0}`,
		`{"schema":"manvi.review_progress/v1","phase":"gate","reviewers_done":0,"reviewers_total":0,"findings":0}`,
		`{"schema":"manvi.review_progress/v1","phase":"triage","reviewers_done":0,"reviewers_total":0,"findings":0}`,
		`{"schema":"manvi.review_progress/v1","phase":"context","reviewers_done":0,"reviewers_total":2,"findings":0}`,
		`{"schema":"manvi.review_progress/v1","phase":"reviewing","reviewers_done":0,"reviewers_total":2,"findings":0}`,
		`{"schema":"manvi.review_progress/v1","phase":"reviewing","reviewers_done":1,"reviewers_total":2,"findings":0}`,
		`{"schema":"manvi.review_progress/v1","phase":"reviewing","reviewers_done":2,"reviewers_total":2,"findings":0}`,
		`{"schema":"manvi.review_progress/v1","phase":"placing","reviewers_done":2,"reviewers_total":2,"findings":0}`,
		`{"schema":"manvi.review_progress/v1","phase":"signing","reviewers_done":2,"reviewers_total":2,"findings":0}`,
	}, "\n") + "\n"
	if string(raw) != want {
		t.Fatalf("progress file =\n%s\nwant\n%s", raw, want)
	}
}

// An unusable progress file costs one note, never the review.
func TestReviewCommandReviewsWithoutAUsableProgressFile(t *testing.T) {
	repoDir, base, head := initReviewTestRepo(t)
	dir := t.TempDir()
	cases := map[string]string{
		"relative":            "progress.ndjson",
		"in the checkout":     filepath.Join(repoDir, "progress.ndjson"),
		"a directory":         dir,
		"in a missing folder": filepath.Join(dir, "missing", "progress.ndjson"),
	}
	if runtime.GOOS != "windows" { // creating a symlink there needs a privilege
		target, link := filepath.Join(dir, "target"), filepath.Join(dir, "link")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		cases["a symlink"] = link
		into := filepath.Join(dir, "into")
		if err := os.Symlink(repoDir, into); err != nil {
			t.Fatal(err)
		}
		cases["in the checkout through a symlink"] = filepath.Join(into, "progress.ndjson")
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			stdout, notes, code := runReviewWithProgress(t, repoDir, base, head, path)
			if code != 11 || !json.Valid([]byte(stdout)) {
				t.Fatalf("exit = %d, stdout = %q", code, stdout)
			}
			if !strings.Contains(notes, reviewProgressFileEnv) {
				t.Fatalf("notes do not say why progress was not written: %q", notes)
			}
		})
	}
	if _, err := os.Lstat(filepath.Join(repoDir, "progress.ndjson")); !os.IsNotExist(err) {
		t.Fatalf("a progress file was made in the checkout (err=%v)", err)
	}
}

// A write that fails is dropped: here, one after the file was closed.
func TestReviewProgressWriteFailureIsIgnored(t *testing.T) {
	file, err := openReviewProgressFile(t.TempDir(), filepath.Join(t.TempDir(), "progress.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	progress := &reviewProgressFile{file: file}
	progress.close()
	progress.write(serve.PRReviewProgress{Phase: serve.PRReviewPhaseScope})
}
