package tools

import (
	"path"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
)

// PathAccess describes the canonical workspace-relative paths a tool call
// reads or writes so the agent scheduler can determine read-write dependencies
// between concurrent tool calls.
//
// Every entry in Read and Write must be a canonical workspace-relative
// slash-separated path (such as "pkg/foo.go" or "." for the workspace root).
// A directory path (e.g. "pkg" or ".") covers itself and all paths beneath it.
//
// When Opaque is true, the scheduler treats the call as a full serial barrier.
type PathAccess struct {
	Read   []string
	Write  []string
	Opaque bool
}

// ConflictsWith reports whether a and b cannot safely overlap in flight.
//
// Two accesses conflict when either is Opaque, when a writes a path that b
// reads or writes, or when b writes a path that a reads. Pure read-read
// accesses and disjoint read-write or write-write accesses do not conflict.
func (a PathAccess) ConflictsWith(b PathAccess) bool {
	if a.Opaque || b.Opaque {
		return true
	}
	for _, wa := range a.Write {
		for _, wb := range b.Write {
			if PathsOverlap(wa, wb) {
				return true
			}
		}
		for _, rb := range b.Read {
			if PathsOverlap(wa, rb) {
				return true
			}
		}
	}
	for _, ra := range a.Read {
		for _, wb := range b.Write {
			if PathsOverlap(ra, wb) {
				return true
			}
		}
	}
	return false
}

// PathsOverlap reports whether two canonical workspace-relative paths refer to
// the same path or have an ancestor/descendant relationship.
//
// Empty or unnormalized escaping paths conservatively overlap everything.
func PathsOverlap(a, b string) bool {
	na, okA := cleanRelPath(a)
	nb, okB := cleanRelPath(b)
	if !okA || !okB {
		return true
	}
	return winpath.FoldPathOverlap(na, nb)
}

func cleanRelPath(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	if winpath.IsDriveRelative(p) {
		return "", false
	}
	if _, _, hasDrive := winpath.SplitDrivePrefix(p); hasDrive {
		return "", false
	}
	cleaned := path.Clean(strings.ReplaceAll(p, "\\", "/"))
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" {
		cleaned = "."
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") || winpath.IsDriveRelative(cleaned) {
		return "", false
	}
	if _, _, hasDrive := winpath.SplitDrivePrefix(cleaned); hasDrive {
		return "", false
	}
	return cleaned, true
}
