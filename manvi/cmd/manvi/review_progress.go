package main

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// reviewProgressFileEnv names the file `manvi review` appends its progress to,
// so the program that started it can say what a long review is doing.
const reviewProgressFileEnv = "MANVI_REVIEW_PROGRESS_FILE"

// reviewProgressLine is one line of that file.
type reviewProgressLine struct {
	Schema string `json:"schema"`
	serve.PRReviewProgress
}

type reviewProgressFile struct{ file *os.File }

// openReviewProgressFromEnv opens the progress file, or returns nil when none
// is asked for or it cannot be used. Progress is a convenience, so an unusable
// file is one line on notes and never an error: the review matters, not this.
func openReviewProgressFromEnv(checkout string, notes io.Writer) *reviewProgressFile {
	path := strings.TrimSpace(os.Getenv(reviewProgressFileEnv))
	if path == "" {
		return nil
	}
	// The review's child processes, which can include tests from the pull
	// request, have no business knowing where its progress is read from.
	_ = os.Unsetenv(reviewProgressFileEnv)
	file, err := openReviewProgressFile(checkout, path)
	if err != nil {
		_, _ = fmt.Fprintf(notes, "review: progress will not be reported: %s: %v\n", reviewProgressFileEnv, err)
		return nil
	}
	return &reviewProgressFile{file: file}
}

// openReviewProgressFile opens path to append to. checkout is the resolved
// checkout under review, which a review never writes in.
func openReviewProgressFile(checkout, path string) (*os.File, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("the path must be absolute")
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("resolve its directory: %w", err)
	}
	if rel, relErr := filepath.Rel(checkout, dir); relErr == nil && filepath.IsLocal(rel) {
		return nil, errors.New("the path must be outside the checkout under review")
	}
	path = filepath.Join(dir, filepath.Base(path))
	// Looked at before it is opened, for a system whose open flags cannot
	// refuse a symlink, and after, for a file swapped in between.
	if info, statErr := os.Lstat(path); statErr == nil && !info.Mode().IsRegular() { //nolint:gosec // G703: as the open below
		return nil, errors.New("not a regular file")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|reviewProgressOpenFlags, 0o600) //nolint:gosec // G304, G703: the operator named this path; it is only appended to
	if err != nil {
		return nil, err
	}
	if info, statErr := file.Stat(); statErr != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, errors.New("not a regular file")
	}
	return file, nil
}

// write appends one line in a single write, so a reader following the file
// never sees two events mixed. A failure is ignored: the reader keeps the last
// line it has.
func (p *reviewProgressFile) write(event serve.PRReviewProgress) {
	raw, err := json.Marshal(reviewProgressLine{Schema: serve.PRReviewProgressSchema, PRReviewProgress: event})
	if err != nil {
		return
	}
	_, _ = p.file.Write(append(raw, '\n'))
}

func (p *reviewProgressFile) close() { _ = p.file.Close() }
