package workloadid

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type contractFixture struct {
	SchemaVersion int              `json:"schema_version"`
	Kind          string           `json:"kind"`
	Vectors       []contractVector `json:"vectors"`
}

type contractVector struct {
	Name           string `json:"name"`
	Spec           Spec   `json:"spec"`
	Digest         string `json:"digest"`
	WorkloadDigest string `json:"workload_digest"`
}

func TestWorkloadIDContractVectorsV1(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "contracts", "workload_id_v1.json"))
	if err != nil {
		t.Fatalf("read contract fixture: %v", err)
	}
	var fixture contractFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("unmarshal contract fixture: %v", err)
	}
	if fixture.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d, want 1", fixture.SchemaVersion)
	}
	if fixture.Kind != "workload_id_vectors" {
		t.Fatalf("kind = %q, want workload_id_vectors", fixture.Kind)
	}
	if len(fixture.Vectors) == 0 {
		t.Fatal("contract fixture has no vectors")
	}

	for _, vec := range fixture.Vectors {
		t.Run(vec.Name, func(t *testing.T) {
			if got := vec.Spec.Digest(); got != vec.Digest {
				t.Errorf("Digest() = %q, want %q", got, vec.Digest)
			}
			if got := vec.Spec.WorkloadDigest(); got != vec.WorkloadDigest {
				t.Errorf("WorkloadDigest() = %q, want %q", got, vec.WorkloadDigest)
			}
		})
	}
}

func TestDedupeKeyInvariants(t *testing.T) {
	base := Spec{
		Repo:  "Manvi",
		SHA:   "dea33f8f4f30927c87c59035604ed32a8da9bf98",
		Shell: "go test ./...",
	}
	withPg := base
	withPg.Postgres = true
	if base.DedupeKey() == withPg.DedupeKey() {
		t.Fatal("postgres flag must change DedupeKey")
	}

	artA := base
	artA.Artifacts = []string{"dist/app", "coverage.out"}
	artB := base
	artB.Artifacts = []string{"coverage.out", "dist/app", "coverage.out"}
	if artA.DedupeKey() != artB.DedupeKey() {
		t.Fatalf("Artifacts order/duplication changed DedupeKey: %q vs %q", artA.DedupeKey(), artB.DedupeKey())
	}
	if base.DedupeKey() == artA.DedupeKey() {
		t.Fatal("non-empty Artifacts must change DedupeKey")
	}

	// WorkloadDigest must not mutate caller's Siblings map.
	sibs := map[string]string{"Manvi": "AABBCC"}
	sp := base
	sp.Siblings = sibs
	_ = sp.WorkloadDigest()
	if sibs["Manvi"] != "AABBCC" {
		t.Fatalf("WorkloadDigest mutated caller Siblings map: %v", sibs)
	}
}

func initTestGitRepo(t *testing.T, name string) (repoDir, headSHA string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg", "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "sub", "main.go"), []byte("package sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q")
	runGit("add", ".")
	runGit("commit", "-q", "-m", "initial")
	headSHA = strings.ToLower(runGit("rev-parse", "HEAD"))
	return repoDir, headSHA
}

func TestCleanGitCheckoutAndInspectLocalShell(t *testing.T) {
	ctx := context.Background()
	repoDir, headSHA := initTestGitRepo(t, "Manvi")
	subDir := filepath.Join(repoDir, "pkg", "sub")

	// Clean checkout at repo root.
	idRoot := InspectLocalShell(ctx, repoDir, "go test ./...")
	wantRootKey := Spec{Repo: "Manvi", SHA: headSHA, Shell: "go test ./..."}.WorkloadDigest()
	if idRoot.Repo != "Manvi" || idRoot.SHA != headSHA || idRoot.Subdir != "" || idRoot.DedupeKey != wantRootKey {
		t.Fatalf("root identity = %+v, want repo=Manvi sha=%s subdir='' key=%s", idRoot, headSHA, wantRootKey)
	}

	// Clean checkout inside a subdirectory.
	idSub := InspectLocalShell(ctx, subDir, "go test ./...")
	wantSubKey := Spec{Repo: "Manvi", SHA: headSHA, Subdir: "pkg/sub", Shell: "go test ./..."}.WorkloadDigest()
	if idSub.Repo != "Manvi" || idSub.SHA != headSHA || idSub.Subdir != "pkg/sub" || idSub.DedupeKey != wantSubKey {
		t.Fatalf("subdir identity = %+v, want repo=Manvi sha=%s subdir='pkg/sub' key=%s", idSub, headSHA, wantSubKey)
	}
	if idRoot.DedupeKey == idSub.DedupeKey {
		t.Fatal("root and subdir dedupe keys must differ")
	}

	// Count git objects before inspecting a dirty tree to verify read-only behavior.
	countObjects := func() string {
		t.Helper()
		cmd := exec.Command("git", "rev-list", "--all", "--objects")
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git rev-list failed: %v\n%s", err, out)
		}
		return string(out)
	}
	beforeObjects := countObjects()

	// Dirty checkout: repo is still resolved, but SHA, Subdir, and DedupeKey are omitted.
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "sub", "main.go"), []byte("package sub\n// dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	idDirty := InspectLocalShell(ctx, subDir, "go test ./...")
	if idDirty.Repo != "Manvi" || idDirty.SHA != "" || idDirty.Subdir != "" || idDirty.DedupeKey != "" {
		t.Fatalf("dirty identity = %+v, want repo=Manvi with empty sha/subdir/dedupe_key", idDirty)
	}
	if afterObjects := countObjects(); afterObjects != beforeObjects {
		t.Fatalf("dirty inspection mutated git objects:\nbefore:\n%s\nafter:\n%s", beforeObjects, afterObjects)
	}

	// Non-git directory returns empty identity.
	nonGit := t.TempDir()
	idNonGit := InspectLocalShell(ctx, nonGit, "go test ./...")
	if idNonGit != (Identity{}) {
		t.Fatalf("non-git identity = %+v, want zero Identity", idNonGit)
	}
}

// Windows spells the variable "Path", ignores case in it and in directory names,
// and marks no file executable, so git.exe has to be found by its name.
func TestCleanPATHOnWindowsSkipsTheLeaseShims(t *testing.T) {
	root := t.TempDir()
	shim, real := filepath.Join(root, "Shims"), filepath.Join(root, "Git")
	for _, dir := range []string{shim, real} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "git.exe"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	base := []string{"A=1", "Path=" + shim + string(os.PathListSeparator) + real}
	env, clean := envWithCleanPATH("windows", base, strings.ToLower(shim))
	if clean != real {
		t.Fatalf("clean PATH = %q, want %q", clean, real)
	}
	if got := strings.Join(env, "|"); got != "A=1|PATH="+real {
		t.Fatalf("env = %q", got)
	}
	if got, want := lookPathIn("windows", "git", clean), filepath.Join(real, "git.exe"); got != want {
		t.Fatalf("lookPathIn = %q, want %q", got, want)
	}
}

// With git only in a shim directory there is no git to run: falling back to the
// bare name would find the shim again.
func TestGitOnlyInALeaseShimIsNotRun(t *testing.T) {
	shim := t.TempDir()
	marker := filepath.Join(shim, "ran")
	for _, name := range []string{"git", "git.exe"} {
		// #nosec G306 -- the stand-in has to be executable.
		if err := os.WriteFile(filepath.Join(shim, name), []byte("#!/bin/sh\n: > '"+marker+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", shim)
	t.Setenv("WAYLODE_LEASE_BIN", shim)
	if _, err := gitOut(t.Context(), t.TempDir(), "status"); !errors.Is(err, errGitNotFound) {
		t.Fatalf("gitOut error = %v, want errGitNotFound", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the lease shim was run as git")
	}
}

// A caller that brings its own git gets the same identity, and no other git runs.
func TestInspectLocalShellWithUsesOnlyTheGivenGit(t *testing.T) {
	repoDir, headSHA := initTestGitRepo(t, "Manvi")
	want := InspectLocalShell(t.Context(), repoDir, "go test ./...")
	if want.SHA != headSHA {
		t.Fatalf("identity = %+v, want sha %s", want, headSHA)
	}
	answers := map[string]string{}
	for _, args := range [][]string{
		{"rev-parse", "--path-format=absolute", "--git-common-dir"},
		{"rev-parse", "--show-toplevel"},
		{"status", "--porcelain"},
		{"rev-parse", "HEAD"},
		{"rev-parse", "--show-prefix"},
	} {
		out, err := gitOut(t.Context(), repoDir, args...)
		if err != nil {
			t.Fatal(err)
		}
		answers[strings.Join(args, " ")] = out
	}
	t.Setenv("PATH", t.TempDir()) // a git started any other way is not found
	got := InspectLocalShellWith(t.Context(), repoDir, "go test ./...", func(_ context.Context, dir string, args ...string) (string, error) {
		out, ok := answers[strings.Join(args, " ")]
		if !ok || dir != repoDir {
			return "", errors.New("unexpected git call")
		}
		return out, nil
	})
	if got != want {
		t.Fatalf("identity = %+v, want %+v", got, want)
	}
}
