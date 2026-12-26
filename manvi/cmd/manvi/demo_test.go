package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/demo/studio"
	"github.com/bharathvbcr/Manvi/manvi/ui/input"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func runDemo(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	var out, notes bytes.Buffer
	err := demoCommand(t.Context(), strings.NewReader(stdin), &out, &notes, args)
	for line := range strings.Lines(notes.String()) {
		// A machine without devmap or dcstore is told which segments it lacks.
		if !strings.Contains(line, "is left out: it needs") {
			t.Errorf("manvi demo %v left a note: %s", args, line)
		}
	}
	return out.String(), err
}

// The real tables, not the studio's fixtures: a slash command added to the
// host fails here until something shows it.
func TestDemoShowsEveryRealFeature(t *testing.T) {
	cat, err := demoCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.HostCommands) == 0 || len(cat.Settings) == 0 {
		t.Fatalf("the catalogue has %d commands and %d settings", len(cat.HostCommands), len(cat.Settings))
	}
	if missing := studio.Uncovered(cat); len(missing) > 0 {
		t.Fatalf("no demo segment shows: %s", strings.Join(missing, ", "))
	}
}

func TestDemoSettingsAreTheShippedDefaults(t *testing.T) {
	t.Setenv("MANVI_HARNESS_POSTURE", "yolo")
	cat, err := demoCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range cat.Settings {
		if s.Origin != "default" || s.Value == "yolo" {
			t.Errorf("%s shows %q from %s, which is this machine's and not the shipped default", s.Key, s.Value, s.Origin)
		}
	}
}

// A release build must not run a program out of a directory the agent can
// write, in the demo workspace as anywhere else.
func TestDemoRefusesPlantedPrograms(t *testing.T) {
	prevExe, prevStamp := toolExecutable, stampedVersion
	t.Cleanup(func() { toolExecutable, stampedVersion = prevExe, prevStamp })
	installed, project := t.TempDir(), t.TempDir()
	toolExecutable = func() (string, error) { return filepath.Join(installed, "manvi"), nil }
	t.Chdir(project)
	t.Setenv("PATH", project)
	for _, key := range []string{"MANVI_STORE_BINARY", "MANVI_MAP_BINARY", dcgrep.BinaryEnv, "MANVI_VERIFY_BINARY"} {
		t.Setenv(key, "")
	}

	stampedVersion = "v9.9.9"
	for _, name := range []string{"git", "dcstore", "devmap", "dcgrep", "dcverify"} {
		plantDemoProgram(t, project, name)
		if path, ok := findDemoProgram(name); ok {
			t.Errorf("%s was taken from the project: %s", name, path)
		}
	}
	// The same program beside the installed binary is fine, so the refusals
	// above are about where it was and not what it was.
	plantDemoProgram(t, installed, "devmap")
	if path, ok := findDemoProgram("devmap"); !ok || filepath.Base(filepath.Dir(path)) != filepath.Base(installed) {
		t.Errorf("the installed devmap was not found: %q", path)
	}
	if _, ok := findDemoProgram("something-else"); ok {
		t.Error("an unlisted program was found")
	}
}

func plantDemoProgram(t *testing.T, dir, name string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // it stands in for a program
		t.Fatal(err)
	}
}

func TestDemoRefusesBadArguments(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"unknown subcommand": {[]string{"attach"}, "unknown subcommand"},
		"no tour":            {[]string{"check"}, "needs a tour"},
		"two tours":          {[]string{"check", "a", "b"}, "unexpected argument"},
		"no destination":     {[]string{"record", "overview"}, "needs --out"},
		"unknown format":     {[]string{"record", "overview", "--out", "x", "--formats", "gif"}, "unknown format"},
		"empty format":       {[]string{"record", "overview", "--out", "x", "--formats", ""}, "unknown format"},
		"size with a tail":   {[]string{"check", "overview", "--size", "120x34x9"}, "COLSxROWS"},
		"size out of range":  {[]string{"check", "overview", "--size", "9999x34"}, "outside"},
		"fps out of range":   {[]string{"check", "overview", "--fps", "0"}, "outside"},
		"unknown theme":      {[]string{"segments", "--theme", "neon"}, "unknown theme"},
		"missing file":       {[]string{"check", "no-such-tour"}, "neither a shipped tour"},
	} {
		t.Run(name, func(t *testing.T) {
			if out, err := runDemo(t, "", tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v (output %q), want an error containing %q", err, out, tc.want)
			}
		})
	}
}

const tinyTour = `{"version":1,"id":"tiny","title":"Tiny","summary":"s","cols":100,"rows":30,"steps":[
{"do":"goto","segment":"overlay:palette"},{"do":"mark","name":"palette"},{"do":"wait","ms":300}]}`

func TestDemoRecordWritesAndNeverReplacesUnasked(t *testing.T) {
	dir := t.TempDir()
	tour := filepath.Join(dir, "tiny.json")
	if err := os.WriteFile(tour, []byte(tinyTour), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	if _, err := runDemo(t, "", "record", tour, "--out", out); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tiny.cast", "tiny.html", "tiny.txt", "tiny-palette.svg"} {
		if info, err := os.Stat(filepath.Join(out, name)); err != nil || info.Size() == 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	// One file in the way is enough to refuse all of them.
	for _, name := range []string{"tiny.html", "tiny.txt", "tiny-palette.svg"} {
		if err := os.Remove(filepath.Join(out, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runDemo(t, "", "record", tour, "--out", out); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("a second recording over the first gave %v", err)
	}
	if left, err := filepath.Glob(filepath.Join(out, "*")); err != nil || len(left) != 1 {
		t.Fatalf("a refused recording left %v (%v)", left, err)
	}
	if _, err := runDemo(t, "", "record", tour, "--out", out, "--force"); err != nil {
		t.Fatal(err)
	}
}

func TestReplaceFileDoesNotFollowASymlink(t *testing.T) {
	dir := t.TempDir()
	victim, link := filepath.Join(dir, "victim"), filepath.Join(dir, "a.svg")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, link); err != nil {
		t.Skipf("this filesystem makes no symlinks: %v", err)
	}
	if err := replaceFile(link, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(victim); err != nil || string(got) != "keep" { // #nosec G304 -- a file this test wrote.
		t.Fatalf("the symlink's target now holds %q (%v)", got, err)
	}
}

func TestDemoDriveAnswersEveryLine(t *testing.T) {
	dir := t.TempDir()
	requests := []string{
		`{"do":"goto","segment":"overlay:palette"}`,
		`{"do":"goto","segment":"nope:nope"}`,
		`{"do":"key","key":"f1","typo":1}`,
		`not json`,
		`{"do":"wait","ms":5,"read":"screen"}`,
		`{"read":"nothing"}`,
		`{"read":"state"}`,
		`{"save":"../escape"}`,
		`{"do":"mark","name":"m"}`,
		`{"save":"made"}`,
	}
	out, err := runDemo(t, strings.Join(requests, "\n")+"\n", "drive", "--out", dir)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != len(requests) {
		t.Fatalf("%d requests got %d answers:\n%s", len(requests), len(lines), out)
	}
	replies := make([]driveReply, len(lines))
	for i, line := range lines {
		if err := json.Unmarshal([]byte(line), &replies[i]); err != nil {
			t.Fatalf("answer %d: %v", i, err)
		}
	}
	if r := replies[0]; r.Receipt == nil || !r.Receipt.OK || r.Screen == "" {
		t.Errorf("goto palette: %+v", r)
	}
	if r := replies[1]; r.Receipt == nil || r.Receipt.OK || r.Receipt.Code != spec.CodeUnknownSegment {
		t.Errorf("an unknown segment: %+v", r)
	}
	for _, i := range []int{2, 3, 4, 5, 7} {
		if replies[i].Error == "" {
			t.Errorf("%s was not refused: %s", requests[i], lines[i])
		}
	}
	if r := replies[6]; r.State == nil || r.State.Overlay == "" {
		t.Errorf("the state after goto palette: %s", lines[6])
	}
	if r := replies[9]; r.Error != "" || len(r.Files) == 0 {
		t.Fatalf("save: %s", lines[9])
	}
	// What was improvised plays again from its own tour file.
	if _, err := runDemo(t, "", "check", filepath.Join(dir, "made.tour.json")); err != nil {
		t.Fatalf("the saved tour does not play: %v", err)
	}
}

func TestDemoDriveStopsWhileWaitingForALine(t *testing.T) {
	in, hold := io.Pipe()
	defer func() { _ = hold.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- demoCommand(ctx, in, io.Discard, io.Discard, []string{"drive"}) }()
	time.AfterFunc(50*time.Millisecond, cancel)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled drive gave %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a cancelled drive kept waiting for a line")
	}
}

func TestDemoDriveSavesTheSizeItBeganAt(t *testing.T) {
	dir := t.TempDir()
	in := `{"do":"caption","text":"wide"}
{"do":"resize","cols":80,"rows":24}
{"do":"wait","ms":200}
{"save":"sized"}
`
	if _, err := runDemo(t, in, "drive", "--out", dir); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "sized.tour.json")) // #nosec G304 -- the tour this test saved.
	if err != nil {
		t.Fatal(err)
	}
	tour, err := spec.ParseTour(raw)
	if err != nil || tour.Cols != studio.DefaultCols || tour.Rows != studio.DefaultRows {
		t.Fatalf("saved at %dx%d (%v), want the size before the resize", tour.Cols, tour.Rows, err)
	}
}

func TestDemoDriveRefusedSaveWritesNothing(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.tour.json"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runDemo(t, `{"do":"wait","ms":200}`+"\n"+`{"save":"x"}`+"\n", "drive", "--out", dir)
	if err != nil || !strings.Contains(out, "--force") {
		t.Fatalf("saving over a tour file: %v\n%s", err, out)
	}
	if left, err := filepath.Glob(filepath.Join(dir, "*")); err != nil || len(left) != 1 {
		t.Fatalf("a refused save left %v (%v)", left, err)
	}
}

func TestDemoDriveCanAlwaysBeSaved(t *testing.T) {
	dir := t.TempDir()
	in := strings.Repeat(`{"do":"caption","text":"again"}`+"\n", spec.MaxSteps+1) + `{"save":"long"}` + "\n"
	out, err := runDemo(t, in, "drive", "--out", dir, "--formats", "text")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if n := len(lines); n != spec.MaxSteps+2 || !strings.Contains(lines[n-2], "save it and start another") {
		t.Fatalf("%d answers; the step past the limit gave %.200s", n, lines[max(n-2, 0)])
	}
	if last := lines[len(lines)-1]; !strings.Contains(last, "long.tour.json") {
		t.Fatalf("a full session could not be saved: %.300s", last)
	}
}

func TestDemoDriveRefusesAnEndlessLine(t *testing.T) {
	if _, err := runDemo(t, strings.Repeat("x", maxDriveLine+1), "drive"); err == nil {
		t.Fatal("a line past the limit was accepted")
	}
}

// quitAfterPaint presses q when the first frame is written.
type quitAfterPaint struct {
	bytes.Buffer
	keys chan<- input.Event
	once sync.Once
}

func (w *quitAfterPaint) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	w.once.Do(func() { w.keys <- input.Key{Type: input.KeyRunes, Runes: []rune("q")} })
	return n, err
}

func TestPlayFramesPaintsCaptionsAndQuits(t *testing.T) {
	frame := func(at time.Duration, text string) spec.Frame {
		b := render.NewBuffer(40, 12)
		b.SetString(0, 0, text, render.Plain)
		return spec.Frame{At: at, Buffer: b, Caption: "a caption"}
	}
	rec := spec.Recording{Frames: []spec.Frame{frame(0, "first"), frame(time.Hour, "second")}, Duration: time.Hour}
	keys := make(chan input.Event, 1)
	// q is pressed once the first frame is out: before that, quitting with
	// nothing painted is also right.
	out := &quitAfterPaint{keys: keys}
	done := make(chan error, 1)
	go func() { done <- playFrames(context.Background(), out, render.TrueColor, rec, keys) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("q did not end playback")
	}
	if s := out.String(); !strings.Contains(s, "a caption") || strings.Contains(s, "second") {
		t.Fatalf("painted %q", s)
	}
}
