package main

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var pinnedCommitRe = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)

// RepoFixtureMeta identifies an external repository fixture pinned to a
// specific commit SHA.
type RepoFixtureMeta struct {
	URL      string `json:"url,omitempty"`
	Commit   string `json:"commit,omitempty"`
	Language string `json:"language,omitempty"`
	License  string `json:"license,omitempty"`
}

// TaskMeta is the JSON schema of bench/tasks/<name>/task.json.
type TaskMeta struct {
	Name               string           `json:"name"`
	Kind               string           `json:"kind"`
	Hidden             string           `json:"hidden"`
	Protect            []string         `json:"protect"`
	Timeout            int              `json:"timeout"`
	Blurb              string           `json:"blurb"`
	AllowNew           []string         `json:"allow_new"`
	Language           string           `json:"language,omitempty"`
	Repo               *RepoFixtureMeta `json:"repo,omitempty"`
	RegressionCommands []string         `json:"regression_commands,omitempty"`
}

// Task is one coding benchmark task loaded from bench/tasks/<name>/.
type Task struct {
	Meta        TaskMeta
	Dir         string
	SetupDir    string
	Instruction string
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
	if meta.Repo != nil && strings.TrimSpace(meta.Repo.Commit) != "" {
		if !pinnedCommitRe.MatchString(strings.TrimSpace(meta.Repo.Commit)) {
			return Task{}, fmt.Errorf("task %s has unpinned repo.commit %q: must be a 7-40 hex commit SHA", meta.Name, meta.Repo.Commit)
		}
	}
	taskMD, err := os.ReadFile(filepath.Join(dir, "TASK.md"))
	if err != nil {
		return Task{}, fmt.Errorf("read %s/TASK.md: %w", dir, err)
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
		Instruction: strings.TrimSpace(string(taskMD)),
	}, nil
}

// Materialise replaces dest with a pristine copy of the task's setup/ tree.
func (t Task) Materialise(dest string) error {
	if err := os.RemoveAll(dest); err != nil {
		return fmt.Errorf("clean sandbox %s: %w", dest, err)
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return fmt.Errorf("create sandbox %s: %w", dest, err)
	}
	return copyTree(t.SetupDir, dest)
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
