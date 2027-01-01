package devcouncil

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// artifactRequest is what a caller wants back from an offloaded job.
type artifactRequest struct {
	patterns []string // passed cleanArtifactPatterns
	// admit returns why a file that came back may not be written at rel, or
	// nil. A pattern cannot be judged for that: a glob or a directory matches
	// paths it does not name.
	admit func(rel string) error
}

// artifactOutcome is what became of the files a job sent back.
type artifactOutcome struct {
	retrieved []string // repo-relative paths written
	withheld  []string // "path: reason" for each that was not
	// artifactsFailed is set when one was withheld because it could not be
	// written, and not because a rule refuses it.
	artifactsFailed bool
}

// add merges the outcome of another phase of the same command.
func (o *artifactOutcome) add(other artifactOutcome) {
	for _, p := range other.retrieved {
		if !slices.Contains(o.retrieved, p) {
			o.retrieved = append(o.retrieved, p)
		}
	}
	o.withheld = append(o.withheld, other.withheld...)
	o.artifactsFailed = o.artifactsFailed || other.artifactsFailed
}

// installArtifacts copies the regular files under staged into root, asking
// admit about each path first.
func installArtifacts(root, staged string, admit func(rel string) error) artifactOutcome {
	var out artifactOutcome
	fail := func(rel string, err error) {
		out.withheld = append(out.withheld, sanitizeAdvisoryLine(fmt.Sprintf("%s: %v", rel, err)))
		out.artifactsFailed = true
	}
	err := filepath.WalkDir(staged, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(staged, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !d.Type().IsRegular() {
			fail(rel, fmt.Errorf("not a regular file"))
			return nil
		}
		// Pinned before it is judged, so that what is written is what was judged.
		pinned, err := pinWriteTarget(root, rel)
		if err != nil {
			fail(rel, err)
			return nil
		}
		if err := admit(rel); err != nil {
			out.withheld = append(out.withheld, sanitizeAdvisoryLine(fmt.Sprintf("%s: %v", rel, err)))
			return nil
		}
		if err := installArtifact(pinned, name); err != nil {
			fail(rel, err)
			return nil
		}
		out.retrieved = append(out.retrieved, rel)
		return nil
	})
	if err != nil {
		fail("artifacts", err)
	}
	return out
}

func installArtifact(pinned *pinnedTarget, name string) error {
	src, err := os.Open(name) // #nosec G304 -- a regular file WalkDir found in this call's own temporary directory
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	return pinned.Install(src, openedMode(src))
}
