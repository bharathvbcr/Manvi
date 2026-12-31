package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
)

// RepoSpec pins a public git repository by URL and commit SHA for reproducible
// benchmark episodes.
type RepoSpec struct {
	URL    string `json:"url"`
	Commit string `json:"commit"`
	Subdir string `json:"subdir,omitempty"`
}

// TaskMeta is the JSON schema of bench/tasks/<name>/task.json or an entry in a
// public-repo task manifest.
type TaskMeta struct {
	Name          string    `json:"name"`
	Kind          string    `json:"kind"`
	Hidden        string    `json:"hidden"`
	Protect       []string  `json:"protect"`
	Timeout       int       `json:"timeout"`
	Blurb         string    `json:"blurb"`
	AllowNew      []string  `json:"allow_new"`
	Repo          *RepoSpec `json:"repo,omitempty"`
	VerifyCommand []string  `json:"verify_command,omitempty"`
	Prompt        string    `json:"prompt,omitempty"`
	// Language and RegressionCommands describe multi-language fixtures:
	// mh.bench verify runs each regression command after the hidden test.
	Language           string   `json:"language,omitempty"`
	RegressionCommands []string `json:"regression_commands,omitempty"`
	// Tier classifies tasks in a tiered manifest (e.g. "local-calibration" or "public-fixed").
	Tier string `json:"tier,omitempty"`
	// LocalTask references an existing canonical task under bench/tasks/<name>
	// without duplicating or modifying the canonical task directory.
	LocalTask string `json:"local_task,omitempty"`
	// SetupDir points to a local task directory relative to the manifest file
	// for self-contained local calibration tasks (no network clone required).
	SetupDir string `json:"setup_dir,omitempty"`
}

// ExternalSuiteProvenance identifies the external benchmark suite, version,
// and pinned task split loaded from a --manifest file.
type ExternalSuiteProvenance struct {
	Suite        string
	SuiteVersion string
	SplitID      string
}

// TaskManifest is the JSON schema for a standalone public-repo or tiered local
// task manifest passed via --manifest.
type TaskManifest struct {
	ExternalSuite        string            `json:"external_suite,omitempty"`
	ExternalSuiteVersion string            `json:"external_suite_version,omitempty"`
	ExternalSplitID      string            `json:"external_split_id,omitempty"`
	Tiers                map[string]string `json:"tiers,omitempty"`
	Tasks                []TaskMeta        `json:"tasks"`
}

// Task is one coding benchmark task loaded from bench/tasks/<name>/ or a
// public-repo manifest.
type Task struct {
	Meta        TaskMeta
	Dir         string
	SetupDir    string
	Instruction string
}

// IsRepoTask reports whether this task materializes from a pinned git
// repository rather than a local setup/ directory.
func (t Task) IsRepoTask() bool {
	return t.Meta.Repo != nil && strings.TrimSpace(t.Meta.Repo.URL) != ""
}

// LoadTasksFromManifest loads pinned public-repo (or local) tasks from a JSON
// manifest file, optionally filtered by task name.
func LoadTasksFromManifest(manifestPath string, names []string) ([]Task, error) {
	tasks, _, err := LoadManifest(manifestPath, names)
	return tasks, err
}

// LoadManifest loads tasks and external suite provenance from a JSON manifest
// file, optionally filtered by task name.
func LoadManifest(manifestPath string, names []string) ([]Task, ExternalSuiteProvenance, error) {
	return LoadManifestTier(manifestPath, names, "")
}

// LoadManifestTier loads tasks and suite provenance from a JSON manifest file,
// optionally filtered by task name and/or tier.
func LoadManifestTier(manifestPath string, names []string, tier string) ([]Task, ExternalSuiteProvenance, error) {
	absManifest, err := filepath.Abs(manifestPath)
	if err != nil {
		return nil, ExternalSuiteProvenance{}, fmt.Errorf("resolve manifest %q: %w", manifestPath, err)
	}
	raw, err := os.ReadFile(absManifest)
	if err != nil {
		return nil, ExternalSuiteProvenance{}, fmt.Errorf("read manifest %q: %w", absManifest, err)
	}
	var manifest TaskManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		// Also accept a bare JSON array of TaskMeta for convenience.
		var list []TaskMeta
		if listErr := json.Unmarshal(raw, &list); listErr != nil {
			return nil, ExternalSuiteProvenance{}, fmt.Errorf("parse manifest %q: %w", absManifest, err)
		}
		manifest.Tasks = list
	}

	prov := ExternalSuiteProvenance{
		Suite:        strings.TrimSpace(manifest.ExternalSuite),
		SuiteVersion: strings.TrimSpace(manifest.ExternalSuiteVersion),
		SplitID:      strings.TrimSpace(manifest.ExternalSplitID),
	}
	if prov.Suite == "" {
		prov.Suite = "manifest"
	}
	if prov.SuiteVersion == "" {
		prov.SuiteVersion = "unknown"
	}
	if prov.SplitID == "" {
		prov.SplitID = filepath.Base(absManifest)
	}

	want := map[string]bool{}
	for _, n := range names {
		if trimmed := strings.TrimSpace(n); trimmed != "" {
			want[trimmed] = true
		}
	}
	wantTier := strings.TrimSpace(tier)

	manifestDir := filepath.Dir(absManifest)
	var tasks []Task
	found := map[string]bool{}
	for i, meta := range manifest.Tasks {
		if strings.TrimSpace(meta.Name) == "" {
			return nil, ExternalSuiteProvenance{}, fmt.Errorf("manifest %s: task[%d] missing name", absManifest, i)
		}
		if wantTier != "" && !strings.EqualFold(strings.TrimSpace(meta.Tier), wantTier) {
			continue
		}
		if len(want) > 0 && !want[meta.Name] {
			continue
		}
		if meta.Timeout <= 0 {
			meta.Timeout = 120
		}
		switch {
		case meta.Repo != nil:
			if err := validateRepoSpec(meta.Name, meta.Repo); err != nil {
				return nil, ExternalSuiteProvenance{}, err
			}
			instruction := strings.TrimSpace(meta.Prompt)
			if instruction == "" {
				return nil, ExternalSuiteProvenance{}, fmt.Errorf("manifest %s: task %q missing prompt", absManifest, meta.Name)
			}
			if len(meta.VerifyCommand) == 0 {
				return nil, ExternalSuiteProvenance{}, fmt.Errorf("manifest %s: task %q missing verify_command", absManifest, meta.Name)
			}
			tasks = append(tasks, Task{
				Meta:        meta,
				Dir:         manifestDir,
				Instruction: instruction,
			})
		case strings.TrimSpace(meta.LocalTask) != "":
			ref := filepath.Clean(strings.TrimSpace(meta.LocalTask))
			if filepath.IsAbs(ref) || ref == "." || ref == ".." || strings.Contains(ref, "..") || strings.ContainsRune(ref, filepath.Separator) {
				return nil, ExternalSuiteProvenance{}, fmt.Errorf("manifest %s: task %q has invalid local_task %q", absManifest, meta.Name, meta.LocalTask)
			}
			taskDir := filepath.Join(filepath.Dir(manifestDir), "tasks", ref)
			loaded, err := loadOneTask(taskDir)
			if err != nil {
				return nil, ExternalSuiteProvenance{}, fmt.Errorf("manifest %s: task %q: %w", absManifest, meta.Name, err)
			}
			if loaded.Meta.Name != meta.Name {
				return nil, ExternalSuiteProvenance{}, fmt.Errorf("manifest %s: task %q loads a task named %q", absManifest, meta.Name, loaded.Meta.Name)
			}
			loaded.Meta.Tier = strings.TrimSpace(meta.Tier)
			if meta.Timeout > 0 {
				loaded.Meta.Timeout = meta.Timeout
			}
			tasks = append(tasks, loaded)
		case strings.TrimSpace(meta.SetupDir) != "":
			rel := filepath.Clean(strings.TrimSpace(meta.SetupDir))
			if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return nil, ExternalSuiteProvenance{}, fmt.Errorf("manifest %s: task %q setup_dir %q escapes manifest directory", absManifest, meta.Name, meta.SetupDir)
			}
			taskDir := filepath.Join(manifestDir, rel)
			loaded, err := loadOneTask(taskDir)
			if err != nil {
				return nil, ExternalSuiteProvenance{}, fmt.Errorf("manifest %s: task %q: %w", absManifest, meta.Name, err)
			}
			if loaded.Meta.Name != meta.Name {
				return nil, ExternalSuiteProvenance{}, fmt.Errorf("manifest %s: task %q loads a task named %q", absManifest, meta.Name, loaded.Meta.Name)
			}
			loaded.Meta.Tier = strings.TrimSpace(meta.Tier)
			if meta.Timeout > 0 {
				loaded.Meta.Timeout = meta.Timeout
			}
			tasks = append(tasks, loaded)
		default:
			return nil, ExternalSuiteProvenance{}, fmt.Errorf("manifest %s: task %q missing repo specification", absManifest, meta.Name)
		}
		found[meta.Name] = true
	}

	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].Meta.Name < tasks[j].Meta.Name
	})

	if len(want) > 0 {
		var missing []string
		for name := range want {
			if !found[name] {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return nil, ExternalSuiteProvenance{}, fmt.Errorf("no such task(s) in manifest: %s", strings.Join(missing, ", "))
		}
	}
	return tasks, prov, nil
}

// LoadTasks loads all tasks (or the requested subset) from tasksDir in sorted
// order.
func LoadTasks(tasksDir string, names []string) ([]Task, error) {
	realDir, err := filepath.EvalSymlinks(tasksDir)
	if err != nil {
		realDir, err = filepath.Abs(tasksDir)
		if err != nil {
			return nil, fmt.Errorf("resolve tasks dir %q: %w", tasksDir, err)
		}
	}
	entries, err := os.ReadDir(realDir)
	if err != nil {
		return nil, fmt.Errorf("read tasks dir %q: %w", realDir, err)
	}
	want := map[string]bool{}
	for _, n := range names {
		trimmed := strings.TrimSpace(n)
		if trimmed != "" {
			want[trimmed] = true
		}
	}

	var tasks []Task
	found := map[string]bool{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(realDir, entry.Name())
		metaPath := filepath.Join(dir, "task.json")
		if _, err := os.Stat(metaPath); err != nil {
			continue
		}
		if len(want) > 0 && !want[entry.Name()] {
			continue
		}
		t, err := loadOneTask(dir)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
		found[t.Meta.Name] = true
		found[entry.Name()] = true
	}
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].Meta.Name < tasks[j].Meta.Name
	})

	if len(want) > 0 {
		var missing []string
		for name := range want {
			if !found[name] {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return nil, fmt.Errorf("no such task(s): %s", strings.Join(missing, ", "))
		}
	}
	return tasks, nil
}

func loadOneTask(dir string) (Task, error) {
	metaBytes, err := os.ReadFile(filepath.Join(dir, "task.json"))
	if err != nil {
		return Task{}, fmt.Errorf("read %s/task.json: %w", dir, err)
	}
	var meta TaskMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return Task{}, fmt.Errorf("parse %s/task.json: %w", dir, err)
	}
	if meta.Name == "" {
		meta.Name = filepath.Base(dir)
	}
	if meta.Timeout <= 0 {
		meta.Timeout = 120
	}

	var instruction string
	if taskMD, err := os.ReadFile(filepath.Join(dir, "TASK.md")); err == nil {
		instruction = strings.TrimSpace(string(taskMD))
	} else if strings.TrimSpace(meta.Prompt) != "" {
		instruction = strings.TrimSpace(meta.Prompt)
	} else {
		return Task{}, fmt.Errorf("read %s/TASK.md: %w", dir, err)
	}

	if meta.Repo != nil {
		// A repo task clones over the network; it is accepted only from an
		// explicit --manifest, never picked up from a tasks directory.
		return Task{}, fmt.Errorf("task %s: %s/task.json declares a repo; repository tasks load only from --manifest", meta.Name, dir)
	}

	setupDir := filepath.Join(dir, "setup")
	info, err := os.Stat(setupDir)
	if err != nil || !info.IsDir() {
		return Task{}, fmt.Errorf("task %s missing setup/ directory", meta.Name)
	}
	return Task{
		Meta:        meta,
		Dir:         dir,
		SetupDir:    setupDir,
		Instruction: instruction,
	}, nil
}

// Materialise replaces dest with a pristine copy of the task's setup/ tree or
// a clean checkout of its pinned git repository.
func (t Task) Materialise(dest string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	return t.MaterialiseContext(ctx, dest)
}

// MaterialiseContext replaces dest with a pristine sandbox for this task,
// respecting ctx cancellation during git clone/checkout.
func (t Task) MaterialiseContext(ctx context.Context, dest string) error {
	if err := os.RemoveAll(dest); err != nil {
		return fmt.Errorf("clean sandbox %s: %w", dest, err)
	}
	if t.IsRepoTask() {
		return materializeGitRepo(ctx, t.Meta.Name, t.Meta.Repo, dest)
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return fmt.Errorf("create sandbox %s: %w", dest, err)
	}
	return copyTree(t.SetupDir, dest)
}

func validateRepoSpec(taskName string, repo *RepoSpec) error {
	if repo == nil {
		return fmt.Errorf("task %s: nil repo spec", taskName)
	}
	url := strings.TrimSpace(repo.URL)
	commit := strings.TrimSpace(repo.Commit)
	if url == "" {
		return fmt.Errorf("task %s: repo.url is required", taskName)
	}
	if strings.HasPrefix(url, "-") {
		return fmt.Errorf("task %s: repo.url must not start with '-'", taskName)
	}
	if commit == "" {
		return fmt.Errorf("task %s: repo.commit is required", taskName)
	}
	if strings.HasPrefix(commit, "-") || !isValidCommitRef(commit) {
		return fmt.Errorf("task %s: invalid pinned repo.commit %q (must be a full 40- or 64-character hex commit SHA)", taskName, commit)
	}
	if repo.Subdir != "" {
		cleaned := filepath.Clean(repo.Subdir)
		if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			return fmt.Errorf("task %s: repo.subdir %q escapes repository root", taskName, repo.Subdir)
		}
	}
	return nil
}

// isValidCommitRef accepts only a full SHA-1 (40) or SHA-256 (64) object
// name: an abbreviation can become ambiguous, so it does not pin a commit.
func isValidCommitRef(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func materializeGitRepo(ctx context.Context, taskName string, repo *RepoSpec, dest string) error {
	if err := validateRepoSpec(taskName, repo); err != nil {
		return err
	}
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create sandbox parent %s: %w", parent, err)
	}

	url := strings.TrimSpace(repo.URL)
	commit := strings.TrimSpace(repo.Commit)

	if err := runGit(ctx, "", "clone", "--no-checkout", "--", url, dest); err != nil {
		return fmt.Errorf("task %s: git clone %s: %w", taskName, url, err)
	}
	// If the pinned commit is not already present locally (e.g. non-default ref),
	// fetch it explicitly by SHA.
	if err := runGit(ctx, dest, "cat-file", "-e", commit+"^{commit}"); err != nil {
		if fetchErr := runGit(ctx, dest, "fetch", "--depth=1", "origin", commit); fetchErr != nil {
			return fmt.Errorf("task %s: git fetch %s: %w", taskName, commit, fetchErr)
		}
	}
	if err := runGit(ctx, dest, "checkout", "--detach", commit); err != nil {
		return fmt.Errorf("task %s: git checkout %s: %w", taskName, commit, err)
	}
	head, err := gitOutput(ctx, dest, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("task %s: git rev-parse HEAD: %w", taskName, err)
	}
	if !strings.EqualFold(head, commit) {
		return fmt.Errorf("task %s: checked-out commit %s is not the pinned repo.commit %s", taskName, head, commit)
	}
	// Strip the remote so the sandbox cannot push or leak host remote paths.
	_ = runGit(ctx, dest, "remote", "remove", "origin")

	if repo.Subdir != "" {
		sub := filepath.Join(dest, filepath.Clean(repo.Subdir))
		info, err := os.Stat(sub)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("task %s: repo.subdir %q does not exist at commit %s", taskName, repo.Subdir, commit)
		}
	}
	return nil
}

// gitHardened prefixes args with the same pins serve/git.go uses for every git
// it starts: core.hooksPath at the null device, so no hook a task repository
// tracks (.husky, .githooks) or a user config names can run, and
// core.fsmonitor=false, so no configured fsmonitor command runs either. The
// runner drives git inside cloned third-party task repositories.
func gitHardened(args []string) []string {
	return append([]string{"--no-pager", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}, args...)
}

// benchGit is git started in dir, or in this process's folder when dir is empty,
// and found outside the repository there.
func benchGit(ctx context.Context, dir string, env []string, args ...string) (*exec.Cmd, error) {
	root := dir
	if root == "" {
		var err error
		if root, err = os.Getwd(); err != nil {
			return nil, err
		}
	}
	return hostprogram.Git(ctx, root, env, args...)
}

// gitOutput runs git like runGit and returns its trimmed stdout.
func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd, err := benchGit(ctx, dir, childenv.Git("GIT_TERMINAL_PROMPT=0"), gitHardened(args)...)
	if err != nil {
		return "", err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			return "", fmt.Errorf("%w: %s", err, detail)
		}
		return "", err
	}
	return strings.TrimSpace(stdout.String()), nil
}

func runGit(ctx context.Context, dir string, args ...string) error {
	cmd, err := benchGit(ctx, dir, childenv.Git("GIT_TERMINAL_PROMPT=0"), gitHardened(args)...)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(out.String())
		if detail != "" {
			return fmt.Errorf("%w: %s", err, detail)
		}
		return err
	}
	return nil
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.Type()&fs.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		}
		if d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			return os.MkdirAll(target, info.Mode().Perm())
		}
		return copyFile(path, target)
	})
}

func copyFile(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
