package main

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type logsJSON struct {
	Dir       string `json:"dir"`
	Enabled   bool   `json:"enabled"`
	Retention struct {
		Days         int   `json:"days"`
		MaxDirBytes  int64 `json:"max_dir_bytes"`
		MaxFileBytes int64 `json:"max_file_bytes"`
	} `json:"retention"`
	Files []struct {
		Name  string `json:"name"`
		Stem  string `json:"stem"`
		Live  bool   `json:"live"`
		Bytes int64  `json:"bytes"`
	} `json:"files"`
	Tail *struct {
		Stem  string   `json:"stem"`
		Lines []string `json:"lines"`
	} `json:"tail"`
}

func seedLog(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(logDirEnv, dir)
	t.Setenv(logDisableEnv, "1")
	if err := os.WriteFile(filepath.Join(dir, "manvi.log"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// Another product's file in the same folder is not listed.
	if err := os.WriteFile(filepath.Join(dir, "devcouncil.log"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLogsJSONShape(t *testing.T) {
	dir := seedLog(t, "one\ntwo\nthree\n")
	var out, notes bytes.Buffer
	if code := exitStatus(&out, &notes, []string{"logs", "--tail", "2", "--json"}); code != 0 {
		t.Fatalf("exit %d: %s", code, notes.String())
	}
	var got logsJSON
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out.String())
	}
	if got.Dir != dir || !got.Enabled {
		t.Errorf("dir/enabled = %q/%v", got.Dir, got.Enabled)
	}
	if got.Retention.Days != 7 || got.Retention.MaxDirBytes != 64<<20 || got.Retention.MaxFileBytes != 2<<20 {
		t.Errorf("retention = %+v", got.Retention)
	}
	if len(got.Files) != 1 || got.Files[0].Name != "manvi.log" || got.Files[0].Stem != "manvi" || !got.Files[0].Live || got.Files[0].Bytes != 14 {
		t.Errorf("files = %+v", got.Files)
	}
	if got.Tail == nil || got.Tail.Stem != "manvi" || strings.Join(got.Tail.Lines, "|") != "two|three" {
		t.Errorf("tail = %+v", got.Tail)
	}
}

func TestLogsWithoutTailOmitsTailAndReportsAnEmptyDirectory(t *testing.T) {
	t.Setenv(logDirEnv, filepath.Join(t.TempDir(), "never-created"))
	t.Setenv(logDisableEnv, "0")
	var out bytes.Buffer
	if code := exitStatus(&out, &bytes.Buffer{}, []string{"logs", "--json"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var raw map[string]any
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, has := raw["tail"]; has {
		t.Error("tail present without --tail")
	}
	if files, ok := raw["files"].([]any); !ok || len(files) != 0 {
		t.Errorf("files = %v, want an empty array (not null)", raw["files"])
	}
	if raw["enabled"] != false {
		t.Errorf("enabled = %v, want false under MANVI_FILE_LOG=0", raw["enabled"])
	}
}

func TestLogsPathAndText(t *testing.T) {
	dir := seedLog(t, "a\n")
	var out bytes.Buffer
	if code := exitStatus(&out, &bytes.Buffer{}, []string{"logs", "--path"}); code != 0 || strings.TrimSpace(out.String()) != dir {
		t.Errorf("--path = %q (exit %d), want %q", out.String(), code, dir)
	}
	out.Reset()
	if code := exitStatus(&out, &bytes.Buffer{}, []string{"logs", "--tail", "5"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{"dir: " + dir, "retention: 7 days, 64 MiB", "manvi.log"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("text output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestLogsRefusesBadArgumentsAndNeverWritesToStdout(t *testing.T) {
	seedLog(t, "a\n")
	for _, args := range [][]string{{"logs", "--tail", "-1"}, {"logs", "extra"}, {"logs", "--bogus"}} {
		var out, notes bytes.Buffer
		if code := exitStatus(&out, &notes, args); code != 1 || out.Len() != 0 || !strings.Contains(notes.String(), "manvi logs") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out.String(), notes.String())
		}
	}
	var out bytes.Buffer
	if code := exitStatus(&out, &bytes.Buffer{}, []string{"logs", "--help"}); code != 0 || !strings.Contains(out.String(), "manvi logs") {
		t.Errorf("--help: exit %d, %q", code, out.String())
	}
}

// A relative directory is refused, never resolved against the repository.
func TestLogsRefusesARelativeLogDirectory(t *testing.T) {
	t.Setenv(logDirEnv, "relative/dir")
	var out, notes bytes.Buffer
	if code := exitStatus(&out, &notes, []string{"logs", "--path"}); code != 1 || !strings.Contains(notes.String(), "not an absolute path") {
		t.Errorf("exit %d, stderr %q", code, notes.String())
	}
}

// doctor reports where the log goes and does not create it.
func TestDoctorNamesTheLogDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "doctor-log")
	t.Setenv(logDirEnv, dir)
	t.Setenv(logDisableEnv, "1")
	var out bytes.Buffer
	reg, err := newRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	_ = doctor(t.Context(), &out, reg)
	if !strings.Contains(out.String(), "  log             "+dir+" (manvi serve") {
		t.Errorf("doctor does not name the log directory:\n%s", out.String())
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("doctor created the log directory")
	}
	t.Setenv(logDisableEnv, "0")
	out.Reset()
	_ = doctor(t.Context(), &out, reg)
	if !strings.Contains(out.String(), "log             off (MANVI_FILE_LOG)") {
		t.Errorf("doctor does not say file logging is off:\n%s", out.String())
	}
}
