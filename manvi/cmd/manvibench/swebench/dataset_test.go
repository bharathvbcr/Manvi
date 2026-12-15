package swebench

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	testDigestGo   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testDigestRust = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	testDigestTS   = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	testDigestPy   = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
)

func TestLoadDatasetSWEBenchAndMultiSWEBench(t *testing.T) {
	tmp := t.TempDir()
	manifest := strings.Join([]string{
		`{"instance_id":"go__calc-1","repo":"org/calc","base_commit":"abc1234","language":"Go","problem_statement":"Fix add","test_patch":"diff --git a/t.go b/t.go","FAIL_TO_PASS":"[\"TestAdd\"]","PASS_TO_PASS":"[\"TestSub\"]","image":"ghcr.io/swebench/go-calc:v1","image_digest":"` + testDigestGo + `"}`,
		`{"instance_id":"rust__parser-2","org":"org","repo":"parser","base":{"sha":"def5678"},"language":"rs","resolved_issues":[{"title":"Bug","body":"Fix parse"}],"test_patch":"diff --git a/t.rs b/t.rs","f2p_tests":{"test_parse":{}},"p2p_tests":{"test_lex":{},"test_fmt":{}},"image":"ghcr.io/swebench/rust-parser:v1@` + testDigestRust + `"}`,
		`{"instance_id":"ts__router-3","repo":"org/router","base_commit":"1122334","language":"typescript","problem_statement":"Fix route","test_patch":"diff --git a/t.ts b/t.ts","FAIL_TO_PASS":["test/route.test.ts"],"PASS_TO_PASS":["test/base.test.ts"],"image":"ghcr.io/swebench/ts-router:v1","image_digest":"` + testDigestTS + `"}`,
		`{"instance_id":"py__math-4","repo":"org/math","base_commit":"5566778","language":"python","problem_statement":"Fix mean","test_patch":"diff --git a/t.py b/t.py","FAIL_TO_PASS":["tests/test_mean.py::test_empty"],"PASS_TO_PASS":["tests/test_mean.py::test_basic"],"image":"ghcr.io/swebench/py-math:v1","image_digest":"` + testDigestPy + `"}`,
	}, "\n") + "\n"

	manifestPath := filepath.Join(tmp, "manifest.jsonl")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	splitPath := filepath.Join(tmp, "split.txt")
	if err := os.WriteFile(splitPath, []byte("# pinned 4-language split\ngo__calc-1\nrust__parser-2\nts__router-3\npy__math-4\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ds, err := LoadDataset(manifestPath, splitPath, FormatAuto, nil)
	if err != nil {
		t.Fatalf("LoadDataset: %v", err)
	}
	if len(ds.Instances) != 4 {
		t.Fatalf("loaded %d instances, want 4", len(ds.Instances))
	}
	if !IsValidSHA256Digest(ds.Digest) || !IsValidSHA256Digest(ds.ImageDigest) {
		t.Fatalf("invalid dataset digests: digest=%q image_digest=%q", ds.Digest, ds.ImageDigest)
	}

	langs := []string{ds.Instances[0].Language, ds.Instances[1].Language, ds.Instances[2].Language, ds.Instances[3].Language}
	wantLangs := []string{"go", "rust", "typescript", "python"}
	if !slices.Equal(langs, wantLangs) {
		t.Fatalf("languages = %v, want %v", langs, wantLangs)
	}
	if ds.Instances[1].Repo != "org/parser" || ds.Instances[1].BaseCommit != "def5678" {
		t.Fatalf("Multi-SWE-bench fields not normalized: %+v", ds.Instances[1])
	}
	if ds.Instances[1].SourceFormat != FormatMultiSWEBench {
		t.Fatalf("rust instance SourceFormat = %q, want %q", ds.Instances[1].SourceFormat, FormatMultiSWEBench)
	}
	if len(ds.Instances[1].PassToPass) != 2 {
		t.Fatalf("rust p2p_tests = %v, want 2 sorted entries", ds.Instances[1].PassToPass)
	}
}

func TestLoadDatasetRejectsUnpinnedOrMismatchedDigest(t *testing.T) {
	tmp := t.TempDir()
	cases := []struct {
		name string
		line string
	}{
		{
			name: "missing digest",
			line: `{"instance_id":"go__1","repo":"org/r","base_commit":"abc","language":"go","problem_statement":"x","FAIL_TO_PASS":["TestA"],"image":"ghcr.io/org/r:latest"}`,
		},
		{
			name: "malformed digest",
			line: `{"instance_id":"go__1","repo":"org/r","base_commit":"abc","language":"go","problem_statement":"x","FAIL_TO_PASS":["TestA"],"image":"ghcr.io/org/r:latest","image_digest":"sha256:nothex"}`,
		},
		{
			name: "disagreeing embedded and field digest",
			line: `{"instance_id":"go__1","repo":"org/r","base_commit":"abc","language":"go","problem_statement":"x","FAIL_TO_PASS":["TestA"],"image":"ghcr.io/org/r:v1@` + testDigestGo + `","image_digest":"` + testDigestRust + `"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(tmp, strings.ReplaceAll(tc.name, " ", "_")+".jsonl")
			if err := os.WriteFile(p, []byte(tc.line+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadDataset(p, "", FormatAuto, nil); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestBuildAgentRunArgsEnforcesNetworkNonePrivateTmpAndROMounts(t *testing.T) {
	args := BuildAgentRunArgs(AgentContainerOpts{
		InstanceID:    "go__calc-1",
		ImageRef:      "ghcr.io/swebench/go-calc@" + testDigestGo,
		WorkspaceHost: "/tmp/ws",
		WorkDir:       "/testbed",
		ReadOnlyMounts: []ReadOnlyMount{
			{HostPath: "/opt/host-tools", ContainerPath: "/opt/manvibench-tools"},
		},
	})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--network=none",
		"--tmpfs /tmp:rw,nosuid,nodev,size=512m",
		"-v /tmp/ws:/testbed:rw",
		"-v /opt/host-tools:/opt/manvibench-tools:ro",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("agent container args missing %q:\n%s", want, joined)
		}
	}
}

func TestExtractGitDiffExcludesDevMapArtifacts(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	run("init")
	run("config", "user.email", "bench@example.com")
	run("config", "user.name", "Bench")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc Add(a, b int) int { return a - b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "main.go")
	run("commit", "-m", "base")

	baseOut, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	baseCommit := strings.TrimSpace(string(baseOut))

	// Agent edits main.go, creates helper.go, and DevMap writes .devcouncil/index.db
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc Add(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "helper.go"), []byte("package main\nfunc Zero() int { return 0 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".devcouncil"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".devcouncil", "index.db"), []byte("binary-index"), 0o644); err != nil {
		t.Fatal(err)
	}

	diff, err := ExtractGitDiff(context.Background(), dir, baseCommit)
	if err != nil {
		t.Fatalf("ExtractGitDiff: %v", err)
	}
	if !strings.Contains(diff, "main.go") || !strings.Contains(diff, "return a + b") {
		t.Errorf("diff missing edited main.go:\n%s", diff)
	}
	if !strings.Contains(diff, "helper.go") {
		t.Errorf("diff missing newly added helper.go:\n%s", diff)
	}
	if strings.Contains(diff, ".devcouncil") {
		t.Errorf("diff must exclude .devcouncil artifacts:\n%s", diff)
	}
}

func TestBuildTestCommandByLanguage(t *testing.T) {
	cases := []struct {
		inst Instance
		test string
		want string
	}{
		{Instance{Language: "go"}, "./pkg::TestAdd", "go test -v './pkg' -run '^TestAdd$'"},
		{Instance{Language: "rust"}, "parser::test_ok", "cargo test 'parser::test_ok' -- --exact"},
		{Instance{Language: "typescript"}, "test/router.test.ts", "npm test -- 'test/router.test.ts'"},
		{Instance{Language: "python"}, "tests/test_a.py::test_one", "pytest -q 'tests/test_a.py::test_one'"},
		{Instance{Language: "go", TestCmdTemplate: "custom-runner {{test}}"}, "TestX", "custom-runner 'TestX'"},
	}
	for _, tc := range cases {
		got := BuildTestCommand(tc.inst, tc.test)
		if got != tc.want {
			t.Errorf("BuildTestCommand(%s, %q) = %q, want %q", tc.inst.Language, tc.test, got, tc.want)
		}
	}
}
