package serve

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/verify"
)

// maxPRGeneratedDiffBytes is what every file marked generated or vendored may
// take of the review's diff, together. A regenerated file changes many symbols
// at once, so ranked with the rest it was packed ahead of the code people
// wrote.
const maxPRGeneratedDiffBytes = 32 << 10

// Bounds on one check-attr call's path list, so a pull request of many files
// cannot build an argument list the system refuses.
const (
	maxPRAttrPathsPerCall = 256
	maxPRAttrBytesPerCall = 64 << 10
)

// prGeneratedAttrs are the attributes that mark a file as not hand-written.
var prGeneratedAttrs = []string{"linguist-generated", "linguist-vendored"}

// prGeneratedPaths is which of paths the repository marks as generated or
// vendored, read from the merge base's .gitattributes. The head's own are never
// read: the pull request writes those.
//
// The mark is about a path, not about what is in it. New code put under a path
// the base already marks is marked too, so a caller may give these files less
// room but must report every byte it leaves out as unread.
//
// A file DevCouncil calls sensitive (workflows, .gitattributes itself) or a
// dependency manifest is never marked, whatever the base says. On an error, or
// output that is not what was asked for, nothing is marked: every file is then
// ordinary source.
func prGeneratedPaths(ctx context.Context, root, mergeBase string, paths []string) (map[string]bool, error) {
	// git answers an all-zero --attr-source from the working tree, which is the
	// head's word, not the base's.
	if !isPRReviewSHA40(mergeBase) || strings.Trim(mergeBase, "0") == "" {
		return nil, fmt.Errorf("read generated-file attributes: %q is not a commit", mergeBase)
	}
	marked := map[string]bool{}
	for len(paths) > 0 {
		n, size := 0, 0
		for n < len(paths) && n < maxPRAttrPathsPerCall && (n == 0 || size+len(paths[n]) <= maxPRAttrBytesPerCall) {
			size += len(paths[n])
			n++
		}
		chunk := paths[:n]
		paths = paths[n:]

		args := append([]string{"--attr-source=" + mergeBase, "check-attr", "-z"}, prGeneratedAttrs...)
		out, err := scanGit(ctx, root, append(append(args, "--"), chunk...)...)
		if err != nil {
			return nil, fmt.Errorf("read generated-file attributes at %s: %w", mergeBase, err)
		}
		if err := parsePRGeneratedAttrs(out, chunk, marked); err != nil {
			return nil, fmt.Errorf("read generated-file attributes at %s: %w", mergeBase, err)
		}
	}
	return marked, nil
}

// parsePRGeneratedAttrs reads `git check-attr -z` output, a path, attribute and
// value for each attribute of each path in the order asked, into marked.
func parsePRGeneratedAttrs(out []byte, paths []string, marked map[string]bool) error {
	fields := bytes.Split(out, []byte{0})
	if want := len(paths)*len(prGeneratedAttrs)*3 + 1; len(fields) != want || len(fields[want-1]) != 0 {
		return fmt.Errorf("git check-attr answered %d field(s) for %d path(s), want %d", len(fields)-1, len(paths), want-1)
	}
	for _, p := range paths {
		generated, known := false, true
		for _, attr := range prGeneratedAttrs {
			if string(fields[0]) != p || string(fields[1]) != attr {
				return fmt.Errorf("git check-attr answered %q for %q, want %q for %q", fields[1], fields[0], attr, p)
			}
			switch string(fields[2]) {
			case "set", "true":
				generated = true
			case "unset", "false", "unspecified":
			default:
				known = false
			}
			fields = fields[3:]
		}
		if generated && known && !verify.IsSensitivePRPath(p) && !verify.IsDependencyManifestPath(p) {
			marked[p] = true
		}
	}
	return nil
}
