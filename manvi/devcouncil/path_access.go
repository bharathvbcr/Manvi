package devcouncil

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// decodeJSONObject unmarshals raw into dst, requiring raw to be a single valid
// JSON object (rejecting null, arrays, primitives, and trailing tokens).
func decodeJSONObject(raw []byte, dst any) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	if err := validateStrictJSONObject(trimmed); err != nil {
		return false
	}
	return json.Unmarshal(trimmed, dst) == nil
}

// canonicalWriteRel resolves a write/patch/delete target path through the same
// policy.NormalizeRepoPath logic used by writeFile, patchFile, and deleteFile.
// Returns ("", false) when the path is empty, escapes the repository root, or
// resolves to the root itself so callers fall back to an opaque barrier.
func (r *Registry) canonicalWriteRel(p string) (string, bool) {
	if r == nil || r.deps.Root == "" || strings.TrimSpace(p) == "" {
		return "", false
	}
	normalized, outside := policy.NormalizeRepoPath(r.deps.Root, p)
	if outside {
		return "", false
	}
	rel := filepath.ToSlash(normalized)
	if rel == "" || rel == "." {
		return "", false
	}
	return rel, true
}

func (r *Registry) readFilePathAccess(raw []byte) tools.PathAccess {
	if r == nil || r.deps.Root == "" {
		return tools.PathAccess{Opaque: true}
	}
	var args struct {
		Path string `json:"path"`
	}
	if !decodeJSONObject(raw, &args) || strings.TrimSpace(args.Path) == "" {
		return tools.PathAccess{Opaque: true}
	}
	rel, ok := r.containedRel(args.Path)
	if !ok || rel == "" {
		return tools.PathAccess{Opaque: true}
	}
	return tools.PathAccess{Read: []string{rel}}
}

func (r *Registry) writeFilePathAccess(raw []byte) tools.PathAccess {
	var args struct {
		Path string `json:"path"`
	}
	if !decodeJSONObject(raw, &args) {
		return tools.PathAccess{Opaque: true}
	}
	rel, ok := r.canonicalWriteRel(args.Path)
	if !ok {
		return tools.PathAccess{Opaque: true}
	}
	return tools.PathAccess{Write: []string{rel}}
}

func (r *Registry) patchFilePathAccess(raw []byte) tools.PathAccess {
	var args struct {
		Path string `json:"path"`
	}
	if !decodeJSONObject(raw, &args) {
		return tools.PathAccess{Opaque: true}
	}
	rel, ok := r.canonicalWriteRel(args.Path)
	if !ok {
		return tools.PathAccess{Opaque: true}
	}
	return tools.PathAccess{Read: []string{rel}, Write: []string{rel}}
}

func (r *Registry) deleteFilePathAccess(raw []byte) tools.PathAccess {
	var args struct {
		Path string `json:"path"`
	}
	if !decodeJSONObject(raw, &args) {
		return tools.PathAccess{Opaque: true}
	}
	rel, ok := r.canonicalWriteRel(args.Path)
	if !ok {
		return tools.PathAccess{Opaque: true}
	}
	return tools.PathAccess{Write: []string{rel}}
}

func (r *Registry) optionalDirReadPathAccess(raw []byte) tools.PathAccess {
	if r == nil || r.deps.Root == "" {
		return tools.PathAccess{Opaque: true}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return tools.PathAccess{Read: []string{"."}}
	}
	var args struct {
		Path string `json:"path"`
	}
	if !decodeJSONObject(trimmed, &args) {
		return tools.PathAccess{Opaque: true}
	}
	if args.Path == "" || args.Path == "." || args.Path == "./" {
		return tools.PathAccess{Read: []string{"."}}
	}
	rel, ok := r.containedRel(args.Path)
	if !ok || rel == "" {
		return tools.PathAccess{Opaque: true}
	}
	return tools.PathAccess{Read: []string{rel}}
}

func (r *Registry) graphContextPathAccess(raw []byte) tools.PathAccess {
	if r == nil || r.deps.Root == "" {
		return tools.PathAccess{Opaque: true}
	}
	var args struct {
		Files []string `json:"files"`
	}
	if !decodeJSONObject(raw, &args) || len(args.Files) == 0 {
		return tools.PathAccess{Opaque: true}
	}
	rels := make([]string, 0, len(args.Files))
	for _, f := range args.Files {
		if strings.TrimSpace(f) == "" {
			return tools.PathAccess{Opaque: true}
		}
		rel, ok := r.containedRel(f)
		if !ok || rel == "" {
			return tools.PathAccess{Opaque: true}
		}
		rels = append(rels, rel)
	}
	return tools.PathAccess{Read: rels}
}
