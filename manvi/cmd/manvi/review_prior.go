package main

import (
	json "encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// maxPriorReviewBytes bounds the file --prior-review names. The GitHub Action
// keeps no more than this of a review's JSON.
const maxPriorReviewBytes = 2 << 20

// readPriorReview reads the parts of an earlier `manvi review --json` that a
// later review can build on. checkout is the resolved checkout under review: a
// file in it is the pull request's to write. Nothing here trusts the content,
// which the review checks against its own signing key. The errors are shown to
// people and say nothing of the path.
func readPriorReview(checkout, path string) (*serve.PRPriorReview, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, errors.New("the file's path could not be resolved")
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, errors.New("the file is not there, or could not be read")
	}
	if rel, relErr := filepath.Rel(checkout, resolved); relErr == nil && filepath.IsLocal(rel) {
		return nil, errors.New("the file is inside the checkout under review")
	}
	// Looked at before it is opened, because opening a named pipe waits for a
	// writer, and after, for a file swapped in between.
	if info, statErr := os.Lstat(resolved); statErr != nil || !info.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file")
	}
	file, err := os.OpenFile(resolved, os.O_RDONLY|reviewProgressOpenFlags, 0) //nolint:gosec // G304: the operator named this path, and it is only read
	if err != nil {
		return nil, errors.New("the file is not there, or could not be read")
	}
	defer func() { _ = file.Close() }()
	if info, statErr := file.Stat(); statErr != nil || !info.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxPriorReviewBytes+1))
	switch {
	case err != nil:
		return nil, errors.New("the file is not there, or could not be read")
	case len(raw) > maxPriorReviewBytes:
		return nil, errors.New("the file is over 2 MiB")
	}
	var prior serve.PRPriorReview
	if err := json.Unmarshal(raw, &prior); err != nil {
		return nil, errors.New("the file is not the JSON output of a review")
	}
	return &prior, nil
}
