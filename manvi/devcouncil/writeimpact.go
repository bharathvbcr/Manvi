package devcouncil

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// What the code index knows about this session's own edits.
//
// The index is built from the tree and is not rebuilt per write, so after the
// agent writes a file it is behind by exactly the paths the agent touched.
// writtenSet remembers which paths were written and under which observed
// generation, in memory without spawning any DevMap subprocess on write, so
// devcouncil_code can say first which paths its answer cannot contain.

const (
	// maxWrittenPaths bounds the set; see writtenSet.record.
	maxWrittenPaths = 1024
	// noticePathsShown is how many written paths a stale-index header names.
	noticePathsShown = 10
)

// writtenSet is the repository paths this registry wrote, each with the index
// generation last observed when it was written (0 when no generation was known).
type writtenSet struct {
	mu      sync.Mutex
	paths   map[string]int
	lastGen int
	dropped int
}

// noteGeneration records the latest index generation observed on a query so
// subsequent in-memory write tracking can associate edits with that generation
// without spawning a status subprocess on every file mutation.
func (s *writtenSet) noteGeneration(generation int) {
	if generation <= 0 {
		return
	}
	s.mu.Lock()
	if generation > s.lastGen {
		s.lastGen = generation
	}
	s.mu.Unlock()
}

// record notes a write. Past maxWrittenPaths a new path is counted, not kept,
// and the notice says so: forgetting here would hide a path the index has not
// seen, which is the one direction this set must not err in.
func (s *writtenSet) record(path string, generation int) {
	if path == "" {
		return
	}
	key := inspectedKey(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation == 0 {
		generation = s.lastGen
	}
	if _, known := s.paths[key]; !known && len(s.paths) >= maxWrittenPaths {
		s.dropped++
		return
	}
	if s.paths == nil {
		s.paths = make(map[string]int)
	}
	s.paths[key] = generation
}

// unseen returns the written paths the index at generation current cannot yet
// contain, and how many written paths the set could not keep. A fresh index has
// seen everything; a path written under an earlier generation than the current
// one was in the tree when that generation was built, so it is forgotten.
func (s *writtenSet) unseen(current int, fresh bool) (paths []string, dropped int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fresh {
		s.paths, s.dropped = nil, 0
		return nil, 0
	}
	for p, gen := range s.paths {
		if gen > 0 && current > gen {
			delete(s.paths, p)
			continue
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, s.dropped
}

// staleIndexNotice is the header devcouncil_code puts first when its answer is
// from an index behind the tree. It returns "" when the index is current and
// holds nothing this session wrote.
func (r *Registry) staleIndexNotice(status *devmap.Status) string {
	if status == nil {
		return ""
	}
	paths, dropped := r.written.unseen(status.GenerationID, status.IsFresh)
	if status.IsFresh && len(paths) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The index (generation %d) is behind the tree", status.GenerationID)
	if len(paths) > 0 || dropped > 0 {
		b.WriteString(": it has not seen what this session wrote to ")
		shown := paths
		if len(shown) > noticePathsShown {
			shown = shown[:noticePathsShown]
		}
		b.WriteString(strings.Join(shown, ", "))
		if more := len(paths) - len(shown) + dropped; more > 0 {
			fmt.Fprintf(&b, " and %d more", more)
		}
	}
	b.WriteString(". An empty or partial answer below is not a negative: a symbol you just added is not in it " +
		"and one you changed may be described as it was. The file wins over this answer; read it.")
	return b.String()
}

// noteWriteImpact records a successfully modified repository-relative path in
// writtenSet in memory without spawning any DevMap subprocess. Callers that
// want caller impact invoke devcouncil_code with kind "impact" or "preview".
func (r *Registry) noteWriteImpact(res tools.Result, target string) tools.Result {
	if res.IsError || target == "" || filepath.IsAbs(target) || strings.HasPrefix(target, "..") {
		return res
	}
	r.written.record(target, 0)
	return res
}

// clipLine folds untrusted text onto one line (see oneLine) of at most max
// bytes, marking a cut.
func clipLine(s string, max int) string {
	s = oneLine(s)
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "") + "..."
}
