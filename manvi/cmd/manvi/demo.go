package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/demo/export"
	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/demo/studio"
	"github.com/bharathvbcr/Manvi/manvi/ui/input"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/term"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

const demoUsage = `manvi demo — control and record the app for demos

Usage:
  manvi demo segments [--json]            List everything that can be shown
  manvi demo tours [--json]               List the tours that ship with this build
  manvi demo check TOUR                   Validate a tour and play it without writing anything
  manvi demo play TOUR                    Play a tour in this terminal (space pauses, q quits)
  manvi demo shoot TOUR --out DIR         Write an SVG and a text file for each mark
  manvi demo record TOUR --out DIR        Write an asciicast, an HTML player, stills and text
  manvi demo drive [--out DIR]            Play steps read from stdin, one JSON object per line

TOUR is the id of a shipped tour or the path of a tour file.

Options:
  --out DIR          where files go; created if missing
  --force            replace files that already exist in DIR
  --formats LIST     record: any of cast,html,svg,text (default: all)
  --size COLSxROWS   override the tour's terminal size
  --theme NAME       dark, light, terminal or plain
  --fps N            frames per second of virtual time, 1 to 60 (default 10)
  --still            turn ambient animation off

The TUI shown is the real one, with a fictional host: it reads no session,
credential or setting of yours, runs no model and reaches no network. CLI
segments run this binary for real in a throwaway workspace.

drive reads lines such as
  {"do":"goto","segment":"overlay:palette"}
  {"do":"type","text":"theme"}
  {"read":"screen"}          also: segments, tours, state
  {"save":"my-demo"}         writes everything played so far to --out
and answers each with one JSON object. A step that did not do what it says
answers "ok":false with a code and a message.

For video, record first, then: node scripts/demo/render-video.mjs PLAYER.html --out demo.mp4
`

// maxDriveLine bounds one request. A step is at most spec.MaxStepText of text,
// which JSON escaping can grow sixfold, plus its field names.
const maxDriveLine = 64 << 10

type demoOptions struct {
	verb    string
	target  string
	out     string
	force   bool
	asJSON  bool
	formats map[string]bool
	cols    int
	rows    int
	theme   string
	fps     int
	still   bool
}

var demoFormats = []string{"cast", "html", "svg", "text"}

func parseDemoArgs(args []string) (demoOptions, error) {
	o := demoOptions{verb: args[0], formats: map[string]bool{}}
	takesTour := map[string]bool{"segments": false, "tours": false, "drive": false, "check": true, "play": true, "shoot": true, "record": true}
	wantsTour, known := takesTour[o.verb]
	if !known {
		return o, fmt.Errorf("manvi demo: unknown subcommand %q\n\n%s", o.verb, demoUsage)
	}
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.out, "out", "", "")
	fs.BoolVar(&o.force, "force", false, "")
	fs.BoolVar(&o.asJSON, "json", false, "")
	formats := fs.String("formats", strings.Join(demoFormats, ","), "")
	size := fs.String("size", "", "")
	fs.StringVar(&o.theme, "theme", "", "")
	fs.IntVar(&o.fps, "fps", 10, "")
	fs.BoolVar(&o.still, "still", false, "")
	// The tour may come before the options or after them; flag stops at the
	// first word that is not one.
	rest := args[1:]
	for {
		if err := fs.Parse(rest); err != nil {
			return o, fmt.Errorf("manvi demo %s: %w", o.verb, err)
		}
		if fs.NArg() == 0 {
			break
		}
		if !wantsTour || o.target != "" {
			return o, fmt.Errorf("manvi demo %s: unexpected argument %q", o.verb, fs.Arg(0))
		}
		o.target, rest = fs.Arg(0), fs.Args()[1:]
	}
	if wantsTour && o.target == "" {
		return o, fmt.Errorf("manvi demo %s needs a tour: an id from 'manvi demo tours', or a file", o.verb)
	}
	if (o.verb == "shoot" || o.verb == "record") && o.out == "" {
		return o, fmt.Errorf("manvi demo %s needs --out DIR", o.verb)
	}
	if o.fps < 1 || o.fps > 60 {
		return o, fmt.Errorf("manvi demo: --fps %d is outside 1..60", o.fps)
	}
	for name := range strings.SplitSeq(*formats, ",") {
		name = strings.TrimSpace(name)
		if !strings.Contains(" "+strings.Join(demoFormats, " ")+" ", " "+name+" ") || name == "" {
			return o, fmt.Errorf("manvi demo: unknown format %q (one of %s)", name, strings.Join(demoFormats, ", "))
		}
		o.formats[name] = true
	}
	if *size != "" {
		var extra string
		if n, _ := fmt.Sscanf(*size, "%dx%d%s", &o.cols, &o.rows, &extra); n != 2 {
			return o, fmt.Errorf("manvi demo: --size %q is not COLSxROWS, such as 120x34", *size)
		}
		if err := spec.ValidateSize(o.cols, o.rows); err != nil {
			return o, fmt.Errorf("manvi demo: %w", err)
		}
	}
	return o, nil
}

func demoCommand(ctx context.Context, in io.Reader, out, notes io.Writer, args []string) error {
	if len(args) == 0 || helpRequested(args) {
		_, err := fmt.Fprint(out, demoUsage)
		return err
	}
	o, err := parseDemoArgs(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	shell, err := newDemoShell(o.theme)
	if err != nil {
		return err
	}
	defer func() {
		if err := shell.Close(); err != nil {
			_, _ = fmt.Fprintf(notes, "manvi demo: removing the throwaway workspace: %v\n", err)
		}
	}()
	catalog, err := demoCatalog()
	if err != nil {
		return err
	}
	base := studio.Options{
		Catalog: catalog, Shell: shell,
		Cols: o.cols, Rows: o.rows, Theme: o.theme, FPS: o.fps, Animate: !o.still,
	}

	if o.verb == "segments" || o.verb == "drive" || o.target == "all" {
		for _, line := range shell.missing {
			_, _ = fmt.Fprintf(notes, "manvi demo: %s\n", line)
		}
	}

	switch o.verb {
	case "segments":
		return demoSegments(out, base, o.asJSON)
	case "tours":
		return demoTours(out, base, o.asJSON)
	case "drive":
		return demoDrive(ctx, in, out, base, o)
	}

	tour, err := loadTour(base, o.target)
	if err != nil {
		return err
	}
	if o.cols != 0 {
		tour.Cols, tour.Rows = o.cols, o.rows
	}
	if o.theme != "" {
		tour.Theme = o.theme
	}
	if o.verb == "play" {
		return demoPlay(ctx, base, tour)
	}
	rec, err := studio.Record(ctx, base, tour)
	if err != nil {
		return fmt.Errorf("manvi demo %s %s: %w", o.verb, tour.ID, err)
	}
	if o.verb == "check" {
		_, err := fmt.Fprintf(out, "%s: %d steps, %d marks, %s, every step did what it says\n",
			tour.ID, len(rec.Receipts), len(rec.Marks), rec.Duration.Round(100*time.Millisecond))
		return err
	}
	formats := o.formats
	if o.verb == "shoot" {
		formats = map[string]bool{"svg": true, "text": true}
	}
	paths, err := writeRecording(rec, tour.ID, o.out, formats, o.force)
	for _, p := range paths {
		_, _ = fmt.Fprintln(out, p)
	}
	return err
}

// demoCatalog is the real command table and the real settings at their shipped
// defaults. The defaults, not the values in force: those are the operator's,
// and a recording is for other people.
func demoCatalog() (studio.Catalog, error) {
	// A bare registry with the definitions in it and no config file or
	// environment applied, so a setting shows what ships.
	reg := flags.New()
	if err := flags.DefineHarnessFlags(reg); err != nil {
		return studio.Catalog{}, fmt.Errorf("manvi demo: %w", err)
	}
	host := hostSlashCommands()
	cat := studio.Catalog{HostCommands: make([]tui.CommandSpec, len(host))}
	for i, c := range host {
		cat.HostCommands[i] = c.spec
	}
	for _, key := range reg.Keys() {
		def, ok := reg.Def(key)
		if !ok {
			continue
		}
		cat.Settings = append(cat.Settings, tui.SettingSpec{
			Key: def.Key, Value: def.Default, Origin: "default", Mutable: string(def.Mutable),
			Safety: def.Safety, AtSafest: !def.Safety || def.Default == safestValue(def),
			Choices: def.Values, Summary: def.Description,
		})
	}
	return cat, nil
}

func demoSegments(out io.Writer, base studio.Options, asJSON bool) error {
	s, err := studio.New(base)
	if err != nil {
		return err
	}
	segments := s.Segments()
	if asJSON {
		return demoJSON(out, segments)
	}
	for _, seg := range segments {
		source := "fictional"
		if !seg.Fictional {
			source = "real"
		}
		if _, err := fmt.Fprintf(out, "%-30s %-10s %s\n", seg.ID, source, seg.Title); err != nil {
			return err
		}
	}
	return nil
}

func demoTours(out io.Writer, base studio.Options, asJSON bool) error {
	tours, err := demoTourList(base)
	if err != nil {
		return err
	}
	if asJSON {
		return demoJSON(out, tours)
	}
	for _, t := range tours {
		if _, err := fmt.Fprintf(out, "%-12s %3d steps  %s\n", t.ID, len(t.Steps), t.Summary); err != nil {
			return err
		}
	}
	return nil
}

// demoTourList asks a studio rather than the embedded files, because the "all"
// tour is generated from the segments this build actually has.
func demoTourList(base studio.Options) ([]spec.Tour, error) {
	s, err := studio.New(base)
	if err != nil {
		return nil, err
	}
	return s.Tours()
}

func demoJSON(out io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("manvi demo: %w", err)
	}
	_, err = out.Write(append(raw, '\n'))
	return err
}

// loadTour finds a shipped tour by id, else reads a file. The id wins, so a
// file that happens to be called "overview" cannot stand in for the tour.
func loadTour(base studio.Options, target string) (spec.Tour, error) {
	tours, err := demoTourList(base)
	if err != nil {
		return spec.Tour{}, err
	}
	for _, t := range tours {
		if t.ID == target {
			return t, nil
		}
	}
	f, err := os.Open(target) //nolint:gosec // the operator named this file on the command line
	if err != nil {
		return spec.Tour{}, fmt.Errorf("manvi demo: %q is neither a shipped tour ('manvi demo tours') nor a readable file: %w", target, err)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, spec.MaxTourBytes+1))
	if err != nil {
		return spec.Tour{}, fmt.Errorf("manvi demo: %w", err)
	}
	t, err := spec.ParseTour(raw)
	if err != nil {
		return spec.Tour{}, fmt.Errorf("manvi demo: %s: %w", target, err)
	}
	return t, nil
}

// artifact is one file of a recording, rendered and not yet written.
type artifact struct {
	name string
	body []byte
}

// writeRecording renders every file in memory first and only then writes, so a
// format that fails to render, or one file in the way, leaves no half set
// behind. It returns the paths that were written, which on an error is what did
// land. more is written with the recording and refused with it.
func writeRecording(rec spec.Recording, name, dir string, formats map[string]bool, force bool, more ...artifact) ([]string, error) {
	files := more
	add := func(file string, render func(io.Writer) error) error {
		var b bytes.Buffer
		if err := render(&b); err != nil {
			return fmt.Errorf("manvi demo: rendering %s: %w", file, err)
		}
		files = append(files, artifact{file, b.Bytes()})
		return nil
	}
	if formats["cast"] {
		if err := add(name+".cast", func(w io.Writer) error { return export.Cast(w, rec) }); err != nil {
			return nil, err
		}
	}
	if formats["html"] {
		if err := add(name+".html", func(w io.Writer) error { return export.HTML(w, rec) }); err != nil {
			return nil, err
		}
	}
	if formats["text"] {
		if err := add(name+".txt", func(w io.Writer) error { return export.Text(w, rec) }); err != nil {
			return nil, err
		}
	}
	if formats["svg"] {
		for _, m := range rec.Marks {
			if err := add(name+"-"+m.Name+".svg", func(w io.Writer) error {
				return export.SVG(w, rec, m.Frame, export.SVGOptions{Title: rec.Tour.Title})
			}); err != nil {
				return nil, err
			}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // demo output is meant to be shared
		return nil, fmt.Errorf("manvi demo: %w", err)
	}
	if !force {
		for _, f := range files {
			if _, err := os.Lstat(filepath.Join(dir, f.name)); err == nil {
				return nil, fmt.Errorf("manvi demo: %s already exists; pass --force to replace it", filepath.Join(dir, f.name))
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("manvi demo: %w", err)
			}
		}
	}
	var written []string
	for _, f := range files {
		path := filepath.Join(dir, f.name)
		if err := replaceFile(path, f.body); err != nil {
			return written, fmt.Errorf("manvi demo: writing %s: %w", path, err)
		}
		written = append(written, path)
	}
	return written, nil
}

// replaceFile writes beside the destination and renames over it, so a reader
// sees the old file or the new one, and a symlink there is replaced and not
// followed.
func replaceFile(path string, body []byte) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".manvi-demo-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Chmod(0o644); err != nil { //nolint:gosec // demo output is meant to be shared
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// driveRequest is one line of drive's input: a step, a read, or a save.
type driveRequest struct {
	spec.Step
	Read string `json:"read,omitzero"`
	Save string `json:"save,omitzero"`
}

type driveReply struct {
	Receipt  *spec.Receipt  `json:"receipt,omitzero"`
	Screen   string         `json:"screen,omitzero"`
	State    *spec.State    `json:"state,omitzero"`
	Segments []spec.Segment `json:"segments,omitzero"`
	Tours    []spec.Tour    `json:"tours,omitzero"`
	Files    []string       `json:"files,omitzero"`
	Error    string         `json:"error,omitzero"`
}

// demoDrive answers every line, including the ones it refuses. A bad line does
// not end the session: an agent that misspelled a field needs the message and
// its place on the screen, not a dead process.
func demoDrive(ctx context.Context, in io.Reader, out io.Writer, base studio.Options, o demoOptions) error {
	s, err := studio.New(base)
	if err != nil {
		return err
	}
	var steps []spec.Step
	lines, scanErr := scanLines(ctx, in)
	for {
		var line []byte
		select {
		case <-ctx.Done():
			return ctx.Err()
		case next, ok := <-lines:
			if !ok {
				if err := <-scanErr; err != nil {
					return fmt.Errorf("manvi demo drive: reading a request (lines are at most %d bytes): %w", maxDriveLine, err)
				}
				return nil
			}
			line = bytes.TrimSpace(next)
		}
		if len(line) == 0 {
			continue
		}
		var reply driveReply
		var req driveRequest
		switch err := json.Unmarshal(line, &req, json.RejectUnknownMembers(true)); {
		case err != nil:
			reply.Error = "not a request: " + err.Error()
		case req.Read != "" && (req.Do != "" || req.Save != ""), req.Save != "" && req.Do != "":
			reply.Error = "one line is one request: a step, a read or a save"
		case req.Read != "":
			switch req.Read {
			case "screen":
				reply.Screen = s.Text()
			case "state":
				state := s.State()
				reply.State = &state
			case "segments":
				reply.Segments = s.Segments()
			case "tours":
				if reply.Tours, err = s.Tours(); err != nil {
					reply.Error = err.Error()
				}
			default:
				reply.Error = fmt.Sprintf("cannot read %q (one of screen, state, segments, tours)", req.Read)
			}
		case req.Save != "":
			reply.Files, err = saveDrive(s, steps, req.Save, o)
			if err != nil {
				reply.Error = err.Error()
			}
		case len(steps) >= spec.MaxSteps:
			// Refused before it plays: a step past the limit would make
			// everything before it impossible to save.
			reply.Error = fmt.Sprintf("this session holds %d steps, the most a tour can; save it and start another", len(steps))
		default:
			receipt := s.Step(ctx, req.Step)
			if receipt.OK {
				steps = append(steps, req.Step)
			}
			reply.Receipt, reply.Screen = &receipt, s.Text()
		}
		if err := demoJSON(out, reply); err != nil {
			return err
		}
	}
}

// scanLines reads lines beside the caller, so that a cancelled context ends a
// drive that is waiting for its next request. A read that is already blocked
// stays blocked until in ends; nothing waits for it. The error is ready once
// the lines are closed.
func scanLines(ctx context.Context, in io.Reader) (<-chan []byte, <-chan error) {
	lines, failed := make(chan []byte), make(chan error, 1)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(in)
		sc.Buffer(make([]byte, 0, 4096), maxDriveLine)
		for sc.Scan() {
			select {
			case lines <- bytes.Clone(sc.Bytes()):
			case <-ctx.Done():
				failed <- ctx.Err()
				return
			}
		}
		failed <- sc.Err()
	}()
	return lines, failed
}

// saveDrive writes what an agent improvised, and the steps as a tour file, so
// the same demo can be edited and played again.
func saveDrive(s *studio.Studio, steps []spec.Step, name string, o demoOptions) ([]string, error) {
	if o.out == "" {
		return nil, errors.New("save needs 'manvi demo drive --out DIR'")
	}
	if !spec.ValidName(name) {
		return nil, fmt.Errorf("%q must be lowercase letters, digits and dashes, because it names files", name)
	}
	if len(steps) == 0 {
		return nil, errors.New("nothing has been played yet")
	}
	// The size the session began at. A resize along the way is one of the steps.
	cols, rows := studio.DefaultCols, studio.DefaultRows
	if o.cols != 0 {
		cols, rows = o.cols, o.rows
	}
	tour := spec.Tour{
		Version: spec.Version, ID: name, Title: name, Summary: "Recorded with manvi demo drive.",
		Cols: cols, Rows: rows, Theme: o.theme, Steps: steps,
	}
	if err := tour.Validate(nil); err != nil {
		return nil, fmt.Errorf("the steps do not make a valid tour: %w", err)
	}
	raw, err := json.Marshal(tour)
	if err != nil {
		return nil, err
	}
	return writeRecording(s.Recording(tour), name, o.out, o.formats, o.force, artifact{name + ".tour.json", append(raw, '\n')})
}

// demoPlay records at this terminal's size, then shows the frames in real time.
func demoPlay(ctx context.Context, base studio.Options, tour spec.Tour) (err error) {
	t := term.New(os.Stdin, os.Stdout)
	out := t.Out()
	if out == nil || !t.IsTerminal() {
		return errors.New("manvi demo play needs an interactive terminal; 'manvi demo record' writes files instead")
	}
	cols, rows := t.Size()
	tour.Cols, tour.Rows = min(cols, spec.MaxCols), min(rows, spec.MaxRows)
	rec, err := studio.Record(ctx, base, tour)
	if err != nil {
		return fmt.Errorf("manvi demo play %s: %w", tour.ID, err)
	}
	if err := t.Start(term.Options{AltScreen: true, Title: "manvi demo"}); err != nil {
		return err
	}
	defer func() {
		if stopErr := t.Stop(); err == nil {
			err = stopErr
		}
	}()
	keys := input.NewReader(os.Stdin)
	go keys.Run()
	defer keys.Close()
	return playFrames(ctx, out, t.Profile(), rec, keys.Events())
}

// playFrames repaints each frame through a painter of its own, because the
// recording was painted for true colour and this terminal may have less.
func playFrames(ctx context.Context, out io.Writer, profile render.Profile, rec spec.Recording, keys <-chan input.Event) error {
	var painter *render.Painter
	var shown time.Duration
	for _, f := range rec.Frames {
		if f.Buffer == nil {
			continue
		}
		if err := playWait(ctx, f.At-shown, keys); err != nil {
			if errors.Is(err, errPlayQuit) {
				return nil
			}
			return err
		}
		shown = f.At
		if painter == nil {
			painter = render.NewPainter(f.Buffer.W, f.Buffer.H, profile)
			painter.SetSynchronized(true)
		} else if w, h := painter.Size(); w != f.Buffer.W || h != f.Buffer.H {
			painter.Resize(f.Buffer.W, f.Buffer.H)
			painter.Invalidate()
		}
		b := painter.Buffer()
		for y := range f.Buffer.H {
			for x := range f.Buffer.W {
				c := f.Buffer.Cell(x, y)
				c.LinkID = 0 // the ids belong to the recorded buffer's link table
				b.SetCell(x, y, c)
			}
		}
		cursor := f.Cursor
		if f.Caption != "" && f.Buffer.H > 0 {
			line := render.Rect{X: 0, Y: f.Buffer.H - 1, W: f.Buffer.W, H: 1}
			style := render.Plain.With(render.Reverse)
			b.Fill(line, ' ', style)
			b.SetStringClipped(1, line.Y, f.Caption, line.W-2, style)
			cursor.Visible = false
		}
		if err := painter.Flush(out, cursor); err != nil {
			return err
		}
	}
	if err := playWait(ctx, rec.Duration-shown, keys); err != nil && !errors.Is(err, errPlayQuit) {
		return err
	}
	return nil
}

var errPlayQuit = errors.New("quit")

// playWait sleeps for d of unpaused time while answering keys.
func playWait(ctx context.Context, d time.Duration, keys <-chan input.Event) error {
	timer := time.NewTimer(max(d, 0))
	defer timer.Stop()
	due := time.Now().Add(d)
	paused, left := false, time.Duration(0)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		case ev, ok := <-keys:
			if !ok {
				return errPlayQuit
			}
			key, isKey := ev.(input.Key)
			if !isKey {
				continue
			}
			switch key.String() {
			case "q", "esc", "ctrl+c":
				return errPlayQuit
			case " ", "space":
				if paused = !paused; paused {
					left = time.Until(due)
					timer.Stop()
				} else {
					due = time.Now().Add(left)
					timer.Reset(max(left, 0))
				}
			}
		}
	}
}
