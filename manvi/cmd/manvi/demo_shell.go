package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/bharathvbcr/Manvi/manvi/demo/shell"
	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// demoShell gives the studio its CLI segments: this binary, run for real in a
// throwaway workspace that is made on the first use and shared after it.
//
// A result is kept, so a tour that returns to a segment shows what it showed
// before, and resizing the screen does not run the command again.
type demoShell struct {
	theme  tui.Theme
	binary string
	// missing says which segments this machine cannot show, and why. They are
	// left out of Segments, so whoever prints a list prints these beside it.
	missing []string
	offered []shell.Command
	space   *shell.Workspace
	results map[string]shell.Result
}

// findDemoProgram resolves a program for the demo workspace by the rules every
// other command follows, so a release build never runs one the agent could have
// written. Git goes through the lookup that keeps the PATH entry's own name,
// because a version manager's shim answers to the name it is run under.
func findDemoProgram(name string) (string, bool) {
	var path string
	switch name {
	case "git":
		found, err := lookAWSCLI(name)
		return found, err == nil && filepath.IsAbs(found)
	case "dcstore":
		path = toolBinary("MANVI_STORE_BINARY", name)
	case "devmap":
		path = toolBinary("MANVI_MAP_BINARY", name)
	case "dcgrep":
		path = toolBinary("MANVI_GREP_BINARY", name)
	case "dcverify":
		path = toolBinary("MANVI_VERIFY_BINARY", name)
	default:
		return "", false
	}
	return path, filepath.IsAbs(path) && isExecutableFile(path)
}

func newDemoShell(theme string) (*demoShell, error) {
	if theme == "" {
		theme = "dark"
	}
	th, ok := tui.PickThemeByName(theme, render.TrueColor, true)
	if !ok {
		return nil, fmt.Errorf("manvi demo: unknown theme %q (dark, light, terminal or plain)", theme)
	}
	self := managedWorkerProgram()
	if self == "" {
		return nil, errors.New("manvi demo: this platform cannot name the running binary")
	}
	d := &demoShell{theme: th, binary: self, results: map[string]shell.Result{}}
	for _, c := range shell.Commands() {
		if program := shell.Missing(c, findDemoProgram); program != "" {
			d.missing = append(d.missing, fmt.Sprintf("%s is left out: it needs %s, which is not installed", c.ID, program))
			continue
		}
		d.offered = append(d.offered, c)
	}
	return d, nil
}

func (d *demoShell) Segments() []spec.Segment {
	out := make([]spec.Segment, len(d.offered))
	for i, c := range d.offered {
		out[i] = spec.Segment{ID: c.ID, Kind: spec.SegmentCLI, Title: c.Title, Summary: c.Summary}
	}
	return out
}

func (d *demoShell) Frame(ctx context.Context, id string, cols, rows int) (*render.Buffer, error) {
	res, done := d.results[id]
	if !done {
		c, ok := shell.Lookup(id)
		if !ok {
			return nil, fmt.Errorf("no CLI segment %q", id)
		}
		if d.space == nil {
			space, err := shell.NewWorkspace(ctx, d.binary, findDemoProgram)
			if err != nil {
				return nil, err
			}
			d.space = space
		}
		var err error
		if res, err = d.space.Run(ctx, c); err != nil {
			return nil, err
		}
		d.results[id] = res
	}
	return shell.Render(res, cols, rows, d.theme), nil
}

// Close removes the workspace, if one was made.
func (d *demoShell) Close() error {
	if d.space == nil {
		return nil
	}
	err := d.space.Close()
	d.space = nil
	return err
}
