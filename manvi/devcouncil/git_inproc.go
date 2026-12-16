package devcouncil

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1" // #nosec G505 -- git object IDs use SHA-1 by specification
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	gitModeFile       uint32 = 0o100644
	gitModeExec       uint32 = 0o100755
	gitModeSymlink    uint32 = 0o120000
	gitModeGitlink    uint32 = 0o160000
	maxInProcBlobMem         = 8 << 20
	gitBinaryCheckLen        = 8000
	diffContextLines         = 3
	maxMyersEditDist         = 8192
)

var zeroSHA1 [20]byte

// inprocSnapshot holds the working-tree state captured in-process by
// CaptureBaseline so scopedDiff can compute unified diffs without spawning git.
type inprocSnapshot struct {
	root       string
	gitDir     string
	commonDir  string
	objectsDir string
	indexMtime time.Time
	entries    map[string]inprocEntry
	blobs      map[[20]byte][]byte
	blobBytes  int
}

type inprocEntry struct {
	mode      uint32
	sha1      [20]byte
	size      int64
	mtimeSec  int64
	mtimeNsec int64
}

type gitIndexEntry struct {
	mtimeSec  uint32
	mtimeNsec uint32
	mode      uint32
	size      uint32
	sha1      [20]byte
}

// resolveGitDirs locates .git and commonDir (handling linked worktrees) without
// spawning git. Returns ok=false if root is not a direct repository/worktree root.
func resolveGitDirs(root string) (gitDir, commonDir, objectsDir string, ok bool) {
	dotGit := filepath.Join(root, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return "", "", "", false
	}
	if info.IsDir() {
		gitDir = dotGit
		commonDir = dotGit
	} else if info.Mode().IsRegular() {
		raw, err := os.ReadFile(dotGit) // #nosec G304 -- repo .git file
		if err != nil {
			return "", "", "", false
		}
		line := strings.TrimSpace(string(raw))
		if !strings.HasPrefix(line, "gitdir:") {
			return "", "", "", false
		}
		target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
		if target == "" {
			return "", "", "", false
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(root, target)
		}
		gitDir = filepath.Clean(target)
		commonDir = gitDir
		if commRaw, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil { // #nosec G304 -- git worktree commondir
			rel := strings.TrimSpace(string(commRaw))
			if rel != "" {
				if !filepath.IsAbs(rel) {
					commonDir = filepath.Clean(filepath.Join(gitDir, rel))
				} else {
					commonDir = filepath.Clean(rel)
				}
			}
		}
	} else {
		return "", "", "", false
	}
	objectsDir = filepath.Join(commonDir, "objects")
	if st, err := os.Stat(objectsDir); err != nil || !st.IsDir() {
		return "", "", "", false
	}
	return gitDir, commonDir, objectsDir, true
}

// canUseInProcGit rejects repositories configured with exotic features
// (attributes, smudge/clean filters, autocrlf, submodules, sha256 object
// format, custom excludesfile) so those fall back to git CLI.
func canUseInProcGit(root, gitDir, commonDir string) bool {
	if _, err := os.Lstat(filepath.Join(root, ".gitmodules")); err == nil {
		return false
	}
	if hasNonEmptyRules(filepath.Join(root, ".gitattributes")) {
		return false
	}
	if hasNonEmptyRules(filepath.Join(commonDir, "info", "attributes")) {
		return false
	}
	var cfgPaths []string
	if os.Getenv("GIT_CONFIG_NOSYSTEM") != "1" {
		if sysCfg := os.Getenv("GIT_CONFIG_SYSTEM"); sysCfg != "" {
			cfgPaths = append(cfgPaths, sysCfg)
		} else if runtime.GOOS == "windows" {
			if pd := os.Getenv("PROGRAMDATA"); pd != "" {
				cfgPaths = append(cfgPaths, filepath.Join(pd, "Git", "config"))
			}
			if pf := os.Getenv("PROGRAMFILES"); pf != "" {
				cfgPaths = append(cfgPaths, filepath.Join(pf, "Git", "etc", "gitconfig"))
			}
		} else {
			cfgPaths = append(cfgPaths, "/etc/gitconfig")
		}
	}
	if globalCfg := os.Getenv("GIT_CONFIG_GLOBAL"); globalCfg != "" {
		cfgPaths = append(cfgPaths, globalCfg)
	} else {
		if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
			cfgPaths = append(cfgPaths, filepath.Join(xdg, "git", "config"))
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfgPaths = append(cfgPaths, filepath.Join(home, ".config", "git", "config"))
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfgPaths = append(cfgPaths, filepath.Join(home, ".gitconfig"))
		}
	}
	cfgPaths = append(cfgPaths,
		filepath.Join(commonDir, "config"),
		filepath.Join(gitDir, "config.worktree"),
	)

	var (
		objectFormat   string
		autocrlf       string
		eol            string
		excludesFile   string
		attributesFile string
	)
	for _, cfgPath := range cfgPaths {
		raw, err := os.ReadFile(cfgPath) // #nosec G304 -- git configuration file
		if err != nil {
			continue
		}
		if applyGitConfigExotic(string(raw), &objectFormat, &autocrlf, &eol, &excludesFile, &attributesFile) {
			return false
		}
	}
	if objectFormat != "" && objectFormat != "sha1" {
		return false
	}
	if autocrlf != "" && autocrlf != "false" && autocrlf != "0" {
		return false
	}
	if eol != "" || excludesFile != "" || attributesFile != "" {
		return false
	}
	return true
}

func hasNonEmptyRules(p string) bool {
	raw, err := os.ReadFile(p) // #nosec G304 -- git attributes file
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			return true
		}
	}
	return false
}

func applyGitConfigExotic(cfg string, objectFormat, autocrlf, eol, excludesFile, attributesFile *string) bool {
	lower := strings.ToLower(cfg)
	for _, line := range strings.Split(lower, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[filter ") || strings.HasPrefix(trimmed, "[diff ") {
			if strings.Contains(trimmed, "filter") {
				return true
			}
		}
		if k, v, ok := strings.Cut(trimmed, "="); ok {
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			switch k {
			case "objectformat":
				*objectFormat = v
			case "autocrlf":
				*autocrlf = v
			case "eol":
				*eol = v
			case "excludesfile":
				*excludesFile = v
			case "attributesfile":
				*attributesFile = v
			case "textconv", "smudge", "clean":
				if v != "" {
					return true
				}
			}
		}
	}
	return false
}

// parseGitIndex decodes a v2/v3 git index file. Returns ok=false for v4,
// unmerged entries, gitlinks, or assume-unchanged/skip-worktree flags.
func parseGitIndex(raw []byte) (map[string]gitIndexEntry, bool) {
	if len(raw) == 0 {
		return map[string]gitIndexEntry{}, true
	}
	if len(raw) < 12 || string(raw[0:4]) != "DIRC" {
		return nil, false
	}
	version := binary.BigEndian.Uint32(raw[4:8])
	if version != 2 && version != 3 {
		return nil, false
	}
	count := binary.BigEndian.Uint32(raw[8:12])
	entries := make(map[string]gitIndexEntry, count)
	off := 12
	for i := uint32(0); i < count; i++ {
		if off+62 > len(raw) {
			return nil, false
		}
		entryStart := off
		mtimeSec := binary.BigEndian.Uint32(raw[off+8 : off+12])
		mtimeNsec := binary.BigEndian.Uint32(raw[off+12 : off+16])
		mode := binary.BigEndian.Uint32(raw[off+24 : off+28])
		size := binary.BigEndian.Uint32(raw[off+36 : off+40])
		var sha [20]byte
		copy(sha[:], raw[off+40:off+60])
		flags := binary.BigEndian.Uint16(raw[off+60 : off+62])
		off += 62

		// assume-valid (0x8000) or non-zero merge stage (0x3000) -> fallback.
		if (flags&0x8000) != 0 || ((flags>>12)&0x3) != 0 {
			return nil, false
		}
		if mode == gitModeGitlink {
			return nil, false
		}
		extended := (flags & 0x4000) != 0
		if extended {
			if version < 3 || off+2 > len(raw) {
				return nil, false
			}
			extFlags := binary.BigEndian.Uint16(raw[off : off+2])
			off += 2
			// skip-worktree (0x4000) or intent-to-add (0x2000) -> fallback.
			if (extFlags & 0x6000) != 0 {
				return nil, false
			}
		}

		nulIdx := bytes.IndexByte(raw[off:], 0)
		if nulIdx < 0 {
			return nil, false
		}
		name := string(raw[off : off+nulIdx])
		off += nulIdx + 1
		// Pad to 8-byte boundary relative to entryStart.
		consumed := off - entryStart
		if rem := consumed % 8; rem != 0 {
			off += 8 - rem
		}
		if off > len(raw) {
			return nil, false
		}
		entries[name] = gitIndexEntry{
			mtimeSec:  mtimeSec,
			mtimeNsec: mtimeNsec,
			mode:      mode,
			size:      size,
			sha1:      sha,
		}
	}
	return entries, true
}

// --- Gitignore matcher ---

type ignoreRule struct {
	baseDir   string // repo-relative dir with no leading/trailing slash, "" for root
	pattern   string
	negated   bool
	dirOnly   bool
	anchored  bool // pattern contains '/' (excluding trailing '/')
	hasDouble bool // pattern contains "**"
}

func parseIgnoreRules(baseDir string, raw []byte) []ignoreRule {
	var rules []ignoreRule
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		// Strip unescaped trailing spaces.
		for len(line) > 0 && line[len(line)-1] == ' ' {
			if len(line) >= 2 && line[len(line)-2] == '\\' {
				line = line[:len(line)-2] + " "
				break
			}
			line = line[:len(line)-1]
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var r ignoreRule
		r.baseDir = baseDir
		if strings.HasPrefix(line, "!") {
			r.negated = true
			line = line[1:]
		} else if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			r.anchored = true
			line = strings.TrimPrefix(line, "/")
		} else if strings.Contains(line, "/") {
			r.anchored = true
		}
		r.pattern = line
		r.hasDouble = strings.Contains(line, "**")
		rules = append(rules, r)
	}
	return rules
}

func isIgnoredPath(relPath string, isDir bool, rules []ignoreRule) bool {
	// Check ancestor directories first: if a parent directory is ignored,
	// everything inside it is ignored too.
	for i := 0; i < len(relPath); i++ {
		if relPath[i] == '/' {
			if isIgnored(relPath[:i], true, rules) {
				return true
			}
		}
	}
	return isIgnored(relPath, isDir, rules)
}

func isIgnored(relPath string, isDir bool, rules []ignoreRule) bool {
	ignored := false
	for _, r := range rules {
		if r.dirOnly && !isDir {
			continue
		}
		sub := relPath
		if r.baseDir != "" {
			prefix := r.baseDir + "/"
			if !strings.HasPrefix(relPath, prefix) {
				continue
			}
			sub = strings.TrimPrefix(relPath, prefix)
		}
		var matched bool
		if r.anchored {
			matched = gitGlobMatch(r.pattern, sub)
		} else {
			base := path.Base(sub)
			matched = gitGlobMatch(r.pattern, base)
			if !matched && r.hasDouble {
				matched = gitGlobMatch(r.pattern, sub)
			}
		}
		if matched {
			ignored = !r.negated
		}
	}
	return ignored
}

// gitGlobMatch implements gitignore glob matching including `**`.
func gitGlobMatch(pattern, name string) bool {
	if !strings.Contains(pattern, "**") {
		ok, err := path.Match(pattern, name)
		return err == nil && ok
	}
	return matchDoubleStar(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func matchDoubleStar(patSegs, nameSegs []string) bool {
	for len(patSegs) > 0 {
		p := patSegs[0]
		if p == "**" {
			patSegs = patSegs[1:]
			if len(patSegs) == 0 {
				return true
			}
			for i := 0; i <= len(nameSegs); i++ {
				if matchDoubleStar(patSegs, nameSegs[i:]) {
					return true
				}
			}
			return false
		}
		if len(nameSegs) == 0 {
			return false
		}
		ok, err := path.Match(p, nameSegs[0])
		if err != nil || !ok {
			return false
		}
		patSegs = patSegs[1:]
		nameSegs = nameSegs[1:]
	}
	return len(nameSegs) == 0
}

// --- Loose & packfile git object I/O ---

func hashGitObject(objType string, data []byte) [20]byte {
	h := sha1.New() // #nosec G401 -- git SHA-1 object format
	_, _ = fmt.Fprintf(h, "%s %d\x00", objType, len(data))
	_, _ = h.Write(data)
	var out [20]byte
	copy(out[:], h.Sum(nil))
	return out
}

func writeLooseGitObject(objectsDir, objType string, data []byte, sha [20]byte) error {
	hexID := hex.EncodeToString(sha[:])
	dir := filepath.Join(objectsDir, hexID[:2])
	dst := filepath.Join(dir, hexID[2:])
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { // #nosec G301 -- standard git objects dir
		return err
	}
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := fmt.Fprintf(zw, "%s %d\x00", objType, len(data)); err != nil {
		_ = zw.Close()
		return err
	}
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "tmp_obj_*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		// Another writer may have raced and created the same content-addressed object.
		if _, stErr := os.Stat(dst); stErr == nil {
			return nil
		}
		return err
	}
	return nil
}

func (s *inprocSnapshot) readBlob(sha [20]byte) ([]byte, error) {
	if s.blobs != nil {
		if b, ok := s.blobs[sha]; ok {
			return b, nil
		}
	}
	if data, ok, err := readLooseGitBlob(s.objectsDir, sha); err != nil {
		return nil, err
	} else if ok {
		return data, nil
	}
	return readPackedGitBlob(s.objectsDir, sha)
}

func readLooseGitBlob(objectsDir string, sha [20]byte) ([]byte, bool, error) {
	hexID := hex.EncodeToString(sha[:])
	p := filepath.Join(objectsDir, hexID[:2], hexID[2:])
	f, err := os.Open(p) // #nosec G304 -- content-addressed git loose object
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	zr, err := zlib.NewReader(f)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = zr.Close() }()
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, false, err
	}
	nul := bytes.IndexByte(raw, 0)
	if nul < 0 || !bytes.HasPrefix(raw[:nul], []byte("blob ")) {
		return nil, false, fmt.Errorf("loose object %s is not a blob", hexID)
	}
	return raw[nul+1:], true, nil
}

func readPackedGitBlob(objectsDir string, target [20]byte) ([]byte, error) {
	packDir := filepath.Join(objectsDir, "pack")
	entries, err := os.ReadDir(packDir)
	if err != nil {
		return nil, err
	}
	for _, de := range entries {
		if !strings.HasSuffix(de.Name(), ".idx") {
			continue
		}
		idxPath := filepath.Join(packDir, de.Name())
		packPath := strings.TrimSuffix(idxPath, ".idx") + ".pack"
		off, found, err := lookupPackIdxV2(idxPath, target)
		if err != nil || !found {
			continue
		}
		objType, data, err := readPackObjectAt(objectsDir, packPath, off, 0)
		if err != nil {
			return nil, err
		}
		if objType != 3 { // OBJ_BLOB
			return nil, fmt.Errorf("packed object %x is type %d, not blob", target, objType)
		}
		return data, nil
	}
	return nil, fmt.Errorf("git blob %x not found in objects or packs", target)
}

func lookupPackIdxV2(idxPath string, target [20]byte) (int64, bool, error) {
	raw, err := os.ReadFile(idxPath) // #nosec G304 -- git packfile index
	if err != nil {
		return 0, false, err
	}
	if len(raw) < 8+256*4 || !bytes.Equal(raw[0:4], []byte{0xff, 't', 'O', 'c'}) {
		return 0, false, nil
	}
	if binary.BigEndian.Uint32(raw[4:8]) != 2 {
		return 0, false, nil
	}
	fanoutOff := 8
	b0 := int(target[0])
	lo := uint32(0)
	if b0 > 0 {
		lo = binary.BigEndian.Uint32(raw[fanoutOff+(b0-1)*4 : fanoutOff+b0*4])
	}
	hi := binary.BigEndian.Uint32(raw[fanoutOff+b0*4 : fanoutOff+(b0+1)*4])
	total := binary.BigEndian.Uint32(raw[fanoutOff+255*4 : fanoutOff+256*4])

	namesOff := fanoutOff + 256*4
	crcOff := namesOff + int(total)*20
	off32Off := crcOff + int(total)*4
	off64Off := off32Off + int(total)*4
	if off64Off > len(raw) {
		return 0, false, nil
	}

	l, r := int(lo), int(hi)
	for l < r {
		mid := int(uint(l+r) >> 1)
		entry := raw[namesOff+mid*20 : namesOff+(mid+1)*20]
		cmp := bytes.Compare(entry, target[:])
		if cmp == 0 {
			o32 := binary.BigEndian.Uint32(raw[off32Off+mid*4 : off32Off+(mid+1)*4])
			if (o32 & 0x80000000) == 0 {
				return int64(o32), true, nil
			}
			idx64 := int(o32 & 0x7fffffff)
			pos := off64Off + idx64*8
			if pos+8 > len(raw) {
				return 0, false, errors.New("truncated pack idx64 table")
			}
			return int64(binary.BigEndian.Uint64(raw[pos : pos+8])), true, nil // #nosec G115 -- pack offset fits int64
		}
		if cmp < 0 {
			l = mid + 1
		} else {
			r = mid
		}
	}
	return 0, false, nil
}

func readPackObjectAt(objectsDir, packPath string, offset int64, depth int) (int, []byte, error) {
	if depth > 64 {
		return 0, nil, errors.New("git pack delta chain too deep")
	}
	f, err := os.Open(packPath) // #nosec G304 -- git packfile
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, nil, err
	}

	var b [1]byte
	if _, err := io.ReadFull(f, b[:]); err != nil {
		return 0, nil, err
	}
	objType := int((b[0] >> 4) & 0x7)
	size := uint64(b[0] & 0x0f)
	shift := uint(4)
	for (b[0] & 0x80) != 0 {
		if _, err := io.ReadFull(f, b[:]); err != nil {
			return 0, nil, err
		}
		size |= uint64(b[0]&0x7f) << shift
		shift += 7
	}
	_ = size

	switch objType {
	case 1, 2, 3, 4: // commit, tree, blob, tag
		zr, err := zlib.NewReader(f)
		if err != nil {
			return 0, nil, err
		}
		data, readErr := io.ReadAll(zr)
		_ = zr.Close()
		return objType, data, readErr
	case 6: // OBJ_OFS_DELTA
		if _, err := io.ReadFull(f, b[:]); err != nil {
			return 0, nil, err
		}
		negOff := int64(b[0] & 0x7f)
		for (b[0] & 0x80) != 0 {
			if _, err := io.ReadFull(f, b[:]); err != nil {
				return 0, nil, err
			}
			negOff = ((negOff + 1) << 7) | int64(b[0]&0x7f)
		}
		zr, err := zlib.NewReader(f)
		if err != nil {
			return 0, nil, err
		}
		delta, readErr := io.ReadAll(zr)
		_ = zr.Close()
		if readErr != nil {
			return 0, nil, readErr
		}
		baseType, baseData, err := readPackObjectAt(objectsDir, packPath, offset-negOff, depth+1)
		if err != nil {
			return 0, nil, err
		}
		out, err := applyGitDelta(baseData, delta)
		return baseType, out, err
	case 7: // OBJ_REF_DELTA
		var baseSHA [20]byte
		if _, err := io.ReadFull(f, baseSHA[:]); err != nil {
			return 0, nil, err
		}
		zr, err := zlib.NewReader(f)
		if err != nil {
			return 0, nil, err
		}
		delta, readErr := io.ReadAll(zr)
		_ = zr.Close()
		if readErr != nil {
			return 0, nil, readErr
		}
		baseData, ok, err := readLooseGitBlob(objectsDir, baseSHA)
		if err != nil {
			return 0, nil, err
		}
		baseType := 3
		if !ok {
			baseData, err = readPackedGitBlob(objectsDir, baseSHA)
			if err != nil {
				return 0, nil, err
			}
		}
		out, err := applyGitDelta(baseData, delta)
		return baseType, out, err
	default:
		return 0, nil, fmt.Errorf("unsupported pack object type %d", objType)
	}
}

func applyGitDelta(base, delta []byte) ([]byte, error) {
	pos := 0
	readVarInt := func() (uint64, bool) {
		var v uint64
		var shift uint
		for pos < len(delta) {
			c := delta[pos]
			pos++
			v |= uint64(c&0x7f) << shift
			if (c & 0x80) == 0 {
				return v, true
			}
			shift += 7
		}
		return 0, false
	}
	srcSize, ok := readVarInt()
	if !ok || int(srcSize) != len(base) { // #nosec G115 -- checked against len(base)
		return nil, errors.New("git delta source size mismatch")
	}
	dstSize, ok := readVarInt()
	if !ok {
		return nil, errors.New("git delta missing target size")
	}
	out := make([]byte, 0, dstSize)
	for pos < len(delta) {
		cmd := delta[pos]
		pos++
		if (cmd & 0x80) != 0 {
			var cpOff, cpSize uint32
			if (cmd & 0x01) != 0 {
				cpOff |= uint32(delta[pos])
				pos++
			}
			if (cmd & 0x02) != 0 {
				cpOff |= uint32(delta[pos]) << 8
				pos++
			}
			if (cmd & 0x04) != 0 {
				cpOff |= uint32(delta[pos]) << 16
				pos++
			}
			if (cmd & 0x08) != 0 {
				cpOff |= uint32(delta[pos]) << 24
				pos++
			}
			if (cmd & 0x10) != 0 {
				cpSize |= uint32(delta[pos])
				pos++
			}
			if (cmd & 0x20) != 0 {
				cpSize |= uint32(delta[pos]) << 8
				pos++
			}
			if (cmd & 0x40) != 0 {
				cpSize |= uint32(delta[pos]) << 16
				pos++
			}
			if cpSize == 0 {
				cpSize = 0x10000
			}
			if int(cpOff)+int(cpSize) > len(base) {
				return nil, errors.New("git delta copy out of bounds")
			}
			out = append(out, base[cpOff:cpOff+cpSize]...)
		} else if cmd > 0 {
			if pos+int(cmd) > len(delta) {
				return nil, errors.New("git delta insert out of bounds")
			}
			out = append(out, delta[pos:pos+int(cmd)]...)
			pos += int(cmd)
		} else {
			return nil, errors.New("invalid git delta opcode 0")
		}
	}
	if uint64(len(out)) != dstSize {
		return nil, errors.New("git delta target size mismatch")
	}
	return out, nil
}

// --- In-process CaptureBaseline (working-tree walk + tree object writer) ---

func recordWorktreeInProc(ctx context.Context, root string, keep bool) (string, *inprocSnapshot, []byte, time.Time, bool) {
	if ctx.Err() != nil {
		return "", nil, nil, time.Time{}, false
	}
	gitDir, commonDir, objectsDir, ok := resolveGitDirs(root)
	if !ok || !canUseInProcGit(root, gitDir, commonDir) {
		return "", nil, nil, time.Time{}, false
	}

	var indexEntries map[string]gitIndexEntry
	var rawIndex []byte
	var indexMtime time.Time
	indexPath := filepath.Join(gitDir, "index")
	if info, err := os.Stat(indexPath); err == nil {
		if info.Size() > maxSeedIndexBytes {
			return "", nil, nil, time.Time{}, false
		}
		raw, err := os.ReadFile(indexPath) // #nosec G304 -- repo git index
		if err != nil {
			return "", nil, nil, time.Time{}, false
		}
		var parsedOK bool
		indexEntries, parsedOK = parseGitIndex(raw)
		if !parsedOK {
			return "", nil, nil, time.Time{}, false
		}
		rawIndex = raw
		indexMtime = info.ModTime()
	} else if errors.Is(err, os.ErrNotExist) {
		indexEntries = map[string]gitIndexEntry{}
		rawIndex = []byte{}
	} else {
		return "", nil, nil, time.Time{}, false
	}

	var baseRules []ignoreRule
	if raw, err := os.ReadFile(filepath.Join(commonDir, "info", "exclude")); err == nil { // #nosec G304 -- git info/exclude
		baseRules = append(baseRules, parseIgnoreRules("", raw)...)
	}

	snap := &inprocSnapshot{
		root:       root,
		gitDir:     gitDir,
		commonDir:  commonDir,
		objectsDir: objectsDir,
		indexMtime: indexMtime,
		entries:    make(map[string]inprocEntry, len(indexEntries)+16),
		blobs:      make(map[[20]byte][]byte),
	}

	// Track which directories contain at least one tracked file so we never prune
	// an ignored directory that still holds a tracked file.
	trackedDirs := make(map[string]struct{})
	for p := range indexEntries {
		for dir := path.Dir(p); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if _, seen := trackedDirs[dir]; seen {
				break
			}
			trackedDirs[dir] = struct{}{}
		}
	}

	type fileTask struct {
		rel      string
		absPath  string
		dirEntry fs.DirEntry
		idxEntry gitIndexEntry
		tracked  bool
		mode     uint32
		sha      [20]byte
		size     int64
		mSec     int64
		mNsec    int64
		content  []byte
	}
	type dirRecord struct {
		relDir   string
		name     string
		files    []int // indices into tasks
		subdirs  []*dirRecord
		treeSHA  [20]byte
		nonEmpty bool
	}

	tasks := make([]fileTask, 0, len(indexEntries)+16)
	var walkDir func(absDir, relDir, dirName string, rules []ignoreRule) (*dirRecord, bool)
	walkDir = func(absDir, relDir, dirName string, rules []ignoreRule) (*dirRecord, bool) {
		if ctx.Err() != nil {
			return nil, false
		}
		dirEntries, err := os.ReadDir(absDir)
		if err != nil {
			return nil, false
		}

		// Only open .gitignore if it is actually present in this directory.
		for _, de := range dirEntries {
			if de.Name() == ".gitignore" && !de.IsDir() {
				if raw, err := os.ReadFile(filepath.Join(absDir, ".gitignore")); err == nil { // #nosec G304 -- repo .gitignore
					local := parseIgnoreRules(relDir, raw)
					if len(local) > 0 {
						next := make([]ignoreRule, len(rules)+len(local))
						copy(next, rules)
						copy(next[len(rules):], local)
						rules = next
					}
				}
				break
			}
		}

		rec := &dirRecord{relDir: relDir, name: dirName}
		for _, de := range dirEntries {
			name := de.Name()
			if name == ".git" {
				if relDir == "" {
					continue
				}
				// Nested .git means embedded repository / submodule -> fallback.
				return nil, false
			}
			if name == ".gitattributes" {
				if hasNonEmptyRules(filepath.Join(absDir, name)) {
					return nil, false
				}
			}

			rel := name
			if relDir != "" {
				rel = relDir + "/" + name
			}
			absPath := filepath.Join(absDir, name)
			typ := de.Type()

			if typ.IsDir() {
				_, hasTracked := trackedDirs[rel]
				if !hasTracked && isIgnored(rel, true, rules) {
					continue
				}
				sub, ok := walkDir(absPath, rel, name, rules)
				if !ok {
					return nil, false
				}
				if sub != nil {
					rec.subdirs = append(rec.subdirs, sub)
				}
				continue
			}

			if typ&fs.ModeSymlink == 0 && !typ.IsRegular() {
				// FIFOs, sockets, device nodes -> fallback.
				return nil, false
			}

			idxEntry, isTracked := indexEntries[rel]
			if !isTracked && isIgnored(rel, false, rules) {
				continue
			}

			idx := len(tasks)
			tasks = append(tasks, fileTask{
				rel:      rel,
				absPath:  absPath,
				dirEntry: de,
				idxEntry: idxEntry,
				tracked:  isTracked,
			})
			rec.files = append(rec.files, idx)
		}
		return rec, true
	}

	rootRec, walkOK := walkDir(root, "", "", baseRules)
	if !walkOK {
		return "", nil, nil, time.Time{}, false
	}

	// Process file stat/hash/object-write tasks in parallel across available CPUs.
	var failed atomic.Bool
	processOne := func(i int, hBuf *bytes.Buffer) {
		if failed.Load() || ctx.Err() != nil {
			failed.Store(true)
			return
		}
		t := &tasks[i]
		info, err := t.dirEntry.Info()
		if err != nil {
			failed.Store(true)
			return
		}
		mode := gitModeForFile(info.Mode())
		mtime := info.ModTime()
		mSec := mtime.Unix()
		mNsec := int64(mtime.Nanosecond())
		t.mode = mode
		t.size = info.Size()
		t.mSec = mSec
		t.mNsec = mNsec

		statHit := t.tracked &&
			t.idxEntry.mode == mode &&
			int64(t.idxEntry.size) == t.size &&
			int64(t.idxEntry.mtimeSec) == mSec &&
			(t.idxEntry.mtimeNsec == 0 || int64(t.idxEntry.mtimeNsec) == mNsec) &&
			!indexMtime.IsZero() &&
			mSec < indexMtime.Unix()

		if statHit {
			t.sha = t.idxEntry.sha1
			return
		}

		var content []byte
		if mode == gitModeSymlink {
			target, err := os.Readlink(t.absPath)
			if err != nil {
				failed.Store(true)
				return
			}
			content = []byte(target)
		} else {
			f, err := os.Open(t.absPath) // #nosec G304 -- repo working-tree file
			if err != nil {
				failed.Store(true)
				return
			}
			hBuf.Reset()
			if t.size > 0 && t.size < 1<<20 {
				hBuf.Grow(int(t.size))
			}
			_, readErr := hBuf.ReadFrom(f)
			_ = f.Close()
			if readErr != nil {
				failed.Store(true)
				return
			}
			content = hBuf.Bytes()
		}

		sha := hashGitObject("blob", content)
		t.sha = sha
		// If the file is tracked and its content still matches the index SHA,
		// the blob object is already in .git/objects — skip stat & write!
		if !(t.tracked && sha == t.idxEntry.sha1) {
			if err := writeLooseGitObject(objectsDir, "blob", content, sha); err != nil {
				failed.Store(true)
				return
			}
			if keep && len(content) <= maxInProcBlobMem {
				cp := make([]byte, len(content))
				copy(cp, content)
				t.content = cp
			}
		}
	}

	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers < 1 || len(tasks) < 32 {
		var hBuf bytes.Buffer
		for i := range tasks {
			processOne(i, &hBuf)
		}
	} else {
		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				var hBuf bytes.Buffer
				for {
					start := int(nextIdx.Add(16)) - 16
					if start >= len(tasks) || failed.Load() {
						return
					}
					end := start + 16
					if end > len(tasks) {
						end = len(tasks)
					}
					for i := start; i < end; i++ {
						processOne(i, &hBuf)
					}
				}
			}()
		}
		wg.Wait()
	}
	if failed.Load() {
		return "", nil, nil, time.Time{}, false
	}

	if keep {
		for i := range tasks {
			t := &tasks[i]
			snap.entries[t.rel] = inprocEntry{
				mode:      t.mode,
				sha1:      t.sha,
				size:      t.size,
				mtimeSec:  t.mSec,
				mtimeNsec: t.mNsec,
			}
			if t.content != nil && snap.blobBytes+len(t.content) <= maxInProcBlobMem {
				if _, exists := snap.blobs[t.sha]; !exists {
					snap.blobs[t.sha] = t.content
					snap.blobBytes += len(t.content)
				}
			}
		}
	}

	// Build git tree objects bottom-up.
	type treeNode struct {
		name  string
		mode  string
		isDir bool
		sha   [20]byte
	}
	var buildTree func(rec *dirRecord) bool
	buildTree = func(rec *dirRecord) bool {
		nodes := make([]treeNode, 0, len(rec.files)+len(rec.subdirs))
		for _, sub := range rec.subdirs {
			if !buildTree(sub) {
				return false
			}
			if sub.nonEmpty {
				nodes = append(nodes, treeNode{name: sub.name, mode: "40000", isDir: true, sha: sub.treeSHA})
			}
		}
		for _, idx := range rec.files {
			t := &tasks[idx]
			nodes = append(nodes, treeNode{
				name:  t.dirEntry.Name(),
				mode:  formatGitTreeMode(t.mode),
				isDir: false,
				sha:   t.sha,
			})
		}
		if len(nodes) == 0 && rec.relDir != "" {
			rec.nonEmpty = false
			return true
		}
		sort.Slice(nodes, func(i, j int) bool {
			return gitTreeNameLess(nodes[i].name, nodes[i].isDir, nodes[j].name, nodes[j].isDir)
		})
		var treeBuf bytes.Buffer
		for _, n := range nodes {
			treeBuf.WriteString(n.mode)
			treeBuf.WriteByte(' ')
			treeBuf.WriteString(n.name)
			treeBuf.WriteByte(0)
			treeBuf.Write(n.sha[:])
		}
		treeSHA := hashGitObject("tree", treeBuf.Bytes())
		if err := writeLooseGitObject(objectsDir, "tree", treeBuf.Bytes(), treeSHA); err != nil {
			return false
		}
		rec.treeSHA = treeSHA
		rec.nonEmpty = true
		return true
	}

	if !buildTree(rootRec) {
		return "", nil, nil, time.Time{}, false
	}
	rootSHA := rootRec.treeSHA
	if !keep {
		return hex.EncodeToString(rootSHA[:]), nil, nil, time.Time{}, true
	}
	return hex.EncodeToString(rootSHA[:]), snap, rawIndex, indexMtime, true
}

func gitModeForFile(m fs.FileMode) uint32 {
	if m&fs.ModeSymlink != 0 {
		return gitModeSymlink
	}
	if m&0o111 != 0 {
		return gitModeExec
	}
	return gitModeFile
}

func formatGitTreeMode(m uint32) string {
	switch m {
	case gitModeExec:
		return "100755"
	case gitModeSymlink:
		return "120000"
	default:
		return "100644"
	}
}

// gitTreeNameLess implements git's base_name_compare: directory names sort as if
// they had a trailing '/'.
func gitTreeNameLess(a string, aDir bool, b string, bDir bool) bool {
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	for i := 0; i < minLen; i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	var ac, bc byte
	if len(a) > minLen {
		ac = a[minLen]
	} else if aDir {
		ac = '/'
	}
	if len(b) > minLen {
		bc = b[minLen]
	} else if bDir {
		bc = '/'
	}
	return ac < bc
}

// --- In-process scopedDiff (Myers unified diff matching git diff) ---

type fileDiffState struct {
	path    string
	exists  bool
	mode    uint32
	sha1    [20]byte
	content []byte
}

func hasPathspecMeta(p string) bool {
	return strings.ContainsAny(p, "*?[") || strings.HasPrefix(p, ":")
}

// scopedDiffInProc computes the unified diff for paths between baseline.inproc
// and the current working tree completely in-process (0 git spawns). Returns
// ok=false if the request cannot be handled in-process and must fall back to git.
func scopedDiffInProc(ctx context.Context, root string, paths []string, baseline Baseline) (string, []string, bool) {
	snap := baseline.inproc
	if snap == nil || snap.root != root || len(paths) == 0 {
		return "", nil, false
	}
	if baseline.seed != nil {
		if baseline.seed.root != root {
			return "", nil, false
		}
		if len(baseline.seed.index) > 0 && !bytes.HasPrefix(baseline.seed.index, []byte("DIRC")) {
			return "", nil, false
		}
	}
	if ctx.Err() != nil {
		return "", nil, false
	}

	// Load gitignore rules lazily.
	var baseIgnoreRules []ignoreRule
	baseIgnoreLoaded := false
	loadIgnoreFor := func(rel string) []ignoreRule {
		if !baseIgnoreLoaded {
			baseIgnoreLoaded = true
			if raw, err := os.ReadFile(filepath.Join(snap.commonDir, "info", "exclude")); err == nil { // #nosec G304
				baseIgnoreRules = append(baseIgnoreRules, parseIgnoreRules("", raw)...)
			}
			if raw, err := os.ReadFile(filepath.Join(root, ".gitignore")); err == nil { // #nosec G304
				baseIgnoreRules = append(baseIgnoreRules, parseIgnoreRules("", raw)...)
			}
		}
		rules := baseIgnoreRules
		dir := path.Dir(rel)
		if dir != "." && dir != "" {
			parts := strings.Split(dir, "/")
			cur := ""
			for _, part := range parts {
				if cur == "" {
					cur = part
				} else {
					cur += "/" + part
				}
				if raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(cur), ".gitignore")); err == nil { // #nosec G304
					rules = append(append([]ignoreRule(nil), rules...), parseIgnoreRules(cur, raw)...)
				}
			}
		}
		return rules
	}

	// Expand paths (supporting literal files, directories, and simple globs like a[1].go).
	uniq := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	addUnique := func(rel string) {
		if _, dup := seen[rel]; !dup {
			seen[rel] = struct{}{}
			uniq = append(uniq, rel)
		}
	}
	var walkSubdir func(relDir string) bool
	walkSubdir = func(relDir string) bool {
		absDir := filepath.Join(root, filepath.FromSlash(relDir))
		des, err := os.ReadDir(absDir)
		if err != nil {
			return false
		}
		for _, de := range des {
			name := de.Name()
			if name == ".git" {
				return false
			}
			rel := relDir + "/" + name
			if de.IsDir() {
				if !walkSubdir(rel) {
					return false
				}
				continue
			}
			addUnique(rel)
		}
		return true
	}

	for _, rawP := range paths {
		p := filepath.ToSlash(filepath.Clean(rawP))
		if p == "" || p == "." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, ":") {
			return "", nil, false
		}
		if hasPathspecMeta(p) {
			// Match against baseline entries and sibling directory entries on disk.
			matchedAny := false
			for k := range snap.entries {
				if k == p || gitGlobMatch(p, k) {
					addUnique(k)
					matchedAny = true
				}
			}
			parent := path.Dir(p)
			scanDir := root
			if parent != "." && parent != "" {
				if hasPathspecMeta(parent) {
					return "", nil, false
				}
				scanDir = filepath.Join(root, filepath.FromSlash(parent))
			}
			if des, err := os.ReadDir(scanDir); err == nil {
				for _, de := range des {
					if de.IsDir() {
						continue
					}
					rel := de.Name()
					if parent != "." && parent != "" {
						rel = parent + "/" + rel
					}
					if rel == p || gitGlobMatch(p, rel) {
						addUnique(rel)
						matchedAny = true
					}
				}
			}
			if !matchedAny {
				addUnique(p)
			}
			continue
		}
		absP := filepath.Join(root, filepath.FromSlash(p))
		if info, err := os.Lstat(absP); err == nil && info.IsDir() {
			prefix := p + "/"
			for k := range snap.entries {
				if strings.HasPrefix(k, prefix) {
					addUnique(k)
				}
			}
			if !walkSubdir(p) {
				return "", nil, false
			}
			continue
		}
		// Also include deleted files under p/ if p used to be a directory in baseline.
		prefix := p + "/"
		hadDirEntries := false
		for k := range snap.entries {
			if strings.HasPrefix(k, prefix) {
				addUnique(k)
				hadDirEntries = true
			}
		}
		if !hadDirEntries {
			addUnique(p)
		}
	}
	sort.Strings(uniq)

	type diffPair struct {
		path    string
		oldPath string
		oldFile fileDiffState
		newFile fileDiffState
		renamed bool
	}

	var pairs []diffPair
	for _, rel := range uniq {
		if ctx.Err() != nil {
			return "", nil, false
		}
		oldEnt, hadOld := snap.entries[rel]
		absPath := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(absPath)

		var newSt fileDiffState
		newSt.path = rel
		if err == nil {
			if info.IsDir() {
				// Directory pathspec -> fall back to git CLI.
				return "", nil, false
			}
			if info.Mode()&fs.ModeSymlink == 0 && !info.Mode().IsRegular() {
				return "", nil, false
			}
			newSt.exists = true
			newSt.mode = gitModeForFile(info.Mode())

			// Fast path: if file was in baseline and stat hasn't changed and isn't racy, skip reading!
			mtime := info.ModTime()
			if hadOld &&
				oldEnt.mode == newSt.mode &&
				oldEnt.size == info.Size() &&
				oldEnt.mtimeSec == mtime.Unix() &&
				oldEnt.mtimeNsec == int64(mtime.Nanosecond()) &&
				!snap.indexMtime.IsZero() &&
				mtime.Unix() < snap.indexMtime.Unix() {
				continue
			}

			var content []byte
			if newSt.mode == gitModeSymlink {
				target, rErr := os.Readlink(absPath)
				if rErr != nil {
					return "", nil, false
				}
				content = []byte(target)
			} else {
				content, err = os.ReadFile(absPath) // #nosec G304 -- repo file
				if err != nil {
					return "", nil, false
				}
			}
			newSt.content = content
			newSt.sha1 = hashGitObject("blob", content)

			// If untracked (not in baseline) and ignored by .gitignore, git add -A skips it!
			if !hadOld {
				if isIgnoredPath(rel, false, loadIgnoreFor(rel)) {
					continue
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", nil, false
		}

		if !hadOld && !newSt.exists {
			continue
		}
		if hadOld && newSt.exists && oldEnt.sha1 == newSt.sha1 && oldEnt.mode == newSt.mode {
			continue
		}

		var oldSt fileDiffState
		oldSt.path = rel
		if hadOld {
			oldSt.exists = true
			oldSt.mode = oldEnt.mode
			oldSt.sha1 = oldEnt.sha1
			oldBytes, rErr := snap.readBlob(oldEnt.sha1)
			if rErr != nil {
				return "", nil, false
			}
			oldSt.content = oldBytes
		}
		pairs = append(pairs, diffPair{
			path:    rel,
			oldPath: rel,
			oldFile: oldSt,
			newFile: newSt,
		})
	}

	// Exact-rename detection (100% SHA-1 match between deleted and added files),
	// matching git diff's default diff.renames=true for exact moves.
	deletedBySHA := make(map[[20]byte][]int)
	for i, p := range pairs {
		if p.oldFile.exists && !p.newFile.exists {
			deletedBySHA[p.oldFile.sha1] = append(deletedBySHA[p.oldFile.sha1], i)
		}
	}
	consumed := make([]bool, len(pairs))
	var finalPairs []diffPair
	for i, p := range pairs {
		if !p.oldFile.exists && p.newFile.exists {
			if idxs := deletedBySHA[p.newFile.sha1]; len(idxs) > 0 {
				delIdx := idxs[0]
				deletedBySHA[p.newFile.sha1] = idxs[1:]
				consumed[delIdx] = true
				consumed[i] = true
				finalPairs = append(finalPairs, diffPair{
					path:    p.path,
					oldPath: pairs[delIdx].path,
					oldFile: pairs[delIdx].oldFile,
					newFile: p.newFile,
					renamed: true,
				})
				continue
			}
		}
	}
	for i, p := range pairs {
		if !consumed[i] {
			finalPairs = append(finalPairs, p)
		}
	}
	sort.Slice(finalPairs, func(i, j int) bool {
		return finalPairs[i].path < finalPairs[j].path
	})

	var out bytes.Buffer
	truncated := false
	for _, p := range finalPairs {
		patch, ok := formatGitFileDiff(p.oldPath, p.path, p.oldFile, p.newFile, p.renamed)
		if !ok {
			return "", nil, false
		}
		if out.Len()+len(patch) > maxGitCaptureBytes {
			remain := maxGitCaptureBytes - out.Len()
			if remain > 0 {
				out.WriteString(patch[:remain])
			}
			truncated = true
			break
		}
		out.WriteString(patch)
	}

	result := out.String()
	var notes []string
	if truncated {
		result = trimPartialLine(result)
		notes = append(notes, fmt.Sprintf(
			"scoped_diff: output exceeded %d bytes; the gates read only the part above that cap, so the "+
				"rest of the change was not covered", maxGitCaptureBytes))
	}
	return result, notes, true
}

func isBinaryContent(b []byte) bool {
	n := len(b)
	if n > gitBinaryCheckLen {
		n = gitBinaryCheckLen
	}
	return bytes.IndexByte(b[:n], 0) >= 0
}

func quoteGitPath(p string) string {
	// Matches git's `-c core.quotepath=false`: UTF-8 bytes >= 0x80 are emitted
	// verbatim; only control chars, DEL, '"' and '\\' trigger C-style quoting.
	needsQuote := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < 0x20 || c == 0x7f || c == '"' || c == '\\' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return p
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\v':
			b.WriteString(`\v`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\%03o`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func gitHeaderPath(prefix, p string) string {
	full := prefix + p
	quoted := quoteGitPath(full)
	return quoted
}

func formatGitFileDiff(oldPath, newPath string, oldF, newF fileDiffState, renamed bool) (string, bool) {
	var b strings.Builder
	aPath := gitHeaderPath("a/", oldPath)
	bPath := gitHeaderPath("b/", newPath)
	fmt.Fprintf(&b, "diff --git %s %s\n", aPath, bPath)

	if renamed {
		if oldF.mode != newF.mode {
			fmt.Fprintf(&b, "old mode %06o\nnew mode %06o\n", oldF.mode, newF.mode)
		}
		b.WriteString("similarity index 100%\n")
		fmt.Fprintf(&b, "rename from %s\nrename to %s\n", quoteGitPath(oldPath), quoteGitPath(newPath))
		return b.String(), true
	}

	oldShort := "0000000"
	if oldF.exists {
		oldShort = hex.EncodeToString(oldF.sha1[:])[:7]
	}
	newShort := "0000000"
	if newF.exists {
		newShort = hex.EncodeToString(newF.sha1[:])[:7]
	}

	switch {
	case !oldF.exists && newF.exists:
		fmt.Fprintf(&b, "new file mode %06o\n", newF.mode)
		fmt.Fprintf(&b, "index %s..%s\n", oldShort, newShort)
	case oldF.exists && !newF.exists:
		fmt.Fprintf(&b, "deleted file mode %06o\n", oldF.mode)
		fmt.Fprintf(&b, "index %s..%s\n", oldShort, newShort)
	default:
		if oldF.mode != newF.mode {
			fmt.Fprintf(&b, "old mode %06o\nnew mode %06o\n", oldF.mode, newF.mode)
			if oldF.sha1 == newF.sha1 {
				return b.String(), true
			}
			fmt.Fprintf(&b, "index %s..%s\n", oldShort, newShort)
		} else {
			fmt.Fprintf(&b, "index %s..%s %06o\n", oldShort, newShort, newF.mode)
		}
	}

	if isBinaryContent(oldF.content) || isBinaryContent(newF.content) {
		lhs := aPath
		if !oldF.exists {
			lhs = "/dev/null"
		}
		rhs := bPath
		if !newF.exists {
			rhs = "/dev/null"
		}
		fmt.Fprintf(&b, "Binary files %s and %s differ\n", lhs, rhs)
		return b.String(), true
	}

	// Empty new or deleted file produces no hunks in git diff.
	if len(oldF.content) == 0 && len(newF.content) == 0 {
		return b.String(), true
	}

	oldLines, oldNoEOL := splitDiffLines(oldF.content)
	newLines, newNoEOL := splitDiffLines(newF.content)

	edits, ok := myersDiff(oldLines, newLines)
	if !ok {
		return "", false
	}
	if oldNoEOL != newNoEOL && len(edits) > 0 && edits[len(edits)-1].op == opEqual {
		last := edits[len(edits)-1]
		edits = append(edits[:len(edits)-1],
			diffEdit{op: opDel, oldIdx: last.oldIdx},
			diffEdit{op: opIns, newIdx: last.newIdx},
		)
	}

	lhs := aPath
	if !oldF.exists {
		lhs = "/dev/null"
	} else if !strings.HasPrefix(lhs, `"`) && strings.ContainsRune(lhs, ' ') {
		lhs += "\t"
	}
	rhs := bPath
	if !newF.exists {
		rhs = "/dev/null"
	} else if !strings.HasPrefix(rhs, `"`) && strings.ContainsRune(rhs, ' ') {
		rhs += "\t"
	}
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", lhs, rhs)

	writeUnifiedHunks(&b, edits, oldLines, newLines, oldNoEOL, newNoEOL)
	return b.String(), true
}

func splitDiffLines(data []byte) ([]string, bool) {
	if len(data) == 0 {
		return nil, false
	}
	noEOL := data[len(data)-1] != '\n'
	s := string(data)
	if !noEOL {
		s = s[:len(s)-1]
	}
	return strings.Split(s, "\n"), noEOL
}

type diffOp byte

const (
	opEqual diffOp = '='
	opDel   diffOp = '-'
	opIns   diffOp = '+'
)

type diffEdit struct {
	op     diffOp
	oldIdx int
	newIdx int
}

// myersDiff computes a shortest edit script between a and b using Myers' O(ND)
// algorithm. Returns ok=false if edit distance exceeds maxMyersEditDist (falls
// back to git CLI for pathological huge diffs).
func myersDiff(a, b []string) ([]diffEdit, bool) {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil, true
	}
	if n == 0 {
		out := make([]diffEdit, m)
		for j := 0; j < m; j++ {
			out[j] = diffEdit{op: opIns, newIdx: j}
		}
		return out, true
	}
	if m == 0 {
		out := make([]diffEdit, n)
		for i := 0; i < n; i++ {
			out[i] = diffEdit{op: opDel, oldIdx: i}
		}
		return out, true
	}

	maxD := n + m
	if maxD > maxMyersEditDist {
		maxD = maxMyersEditDist
	}
	offset := maxD
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, 32)

	foundD := -1
	for d := 0; d <= maxD; d++ {
		snap := make([]int, 2*d+1)
		copy(snap, v[offset-d:offset+d+1])
		trace = append(trace, snap)

		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}
	if foundD < 0 {
		return nil, false
	}

	// Backtrack from (n, m) to (0, 0).
	var rev []diffEdit
	x, y := n, m
	for d := foundD; d > 0; d-- {
		prev := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && prev[d+k-1] < prev[d+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prev[d+prevK]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			rev = append(rev, diffEdit{op: opEqual, oldIdx: x, newIdx: y})
		}
		if x == prevX {
			y--
			rev = append(rev, diffEdit{op: opIns, newIdx: y})
		} else {
			x--
			rev = append(rev, diffEdit{op: opDel, oldIdx: x})
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		rev = append(rev, diffEdit{op: opEqual, oldIdx: x, newIdx: y})
	}

	// Reverse in place.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, true
}

func writeUnifiedHunks(b *strings.Builder, edits []diffEdit, oldLines, newLines []string, oldNoEOL, newNoEOL bool) {
	// Identify changed ranges and group them with diffContextLines context.
	type hunkSpan struct {
		start int
		end   int
	}
	var spans []hunkSpan
	i := 0
	for i < len(edits) {
		if edits[i].op == opEqual {
			i++
			continue
		}
		start := i - diffContextLines
		if start < 0 {
			start = 0
		}
		j := i
		for j < len(edits) && edits[j].op != opEqual {
			j++
		}
		end := j + diffContextLines
		if end > len(edits) {
			end = len(edits)
		}
		if len(spans) > 0 && start <= spans[len(spans)-1].end {
			spans[len(spans)-1].end = end
		} else {
			spans = append(spans, hunkSpan{start: start, end: end})
		}
		i = j
	}

	for _, sp := range spans {
		oldStart, newStart := 0, 0
		oldCount, newCount := 0, 0
		firstOld, firstNew := -1, -1
		for idx := sp.start; idx < sp.end; idx++ {
			e := edits[idx]
			switch e.op {
			case opEqual:
				if firstOld < 0 {
					firstOld = e.oldIdx
				}
				if firstNew < 0 {
					firstNew = e.newIdx
				}
				oldCount++
				newCount++
			case opDel:
				if firstOld < 0 {
					firstOld = e.oldIdx
				}
				oldCount++
			case opIns:
				if firstNew < 0 {
					firstNew = e.newIdx
				}
				newCount++
			}
		}
		if oldCount > 0 {
			oldStart = firstOld + 1
		}
		if newCount > 0 {
			newStart = firstNew + 1
		}
		b.WriteString("@@ -")
		writeHunkRange(b, oldStart, oldCount)
		b.WriteString(" +")
		writeHunkRange(b, newStart, newCount)
		b.WriteString(" @@\n")

		for idx := sp.start; idx < sp.end; idx++ {
			e := edits[idx]
			switch e.op {
			case opEqual:
				b.WriteByte(' ')
				b.WriteString(oldLines[e.oldIdx])
				b.WriteByte('\n')
				if e.oldIdx == len(oldLines)-1 && oldNoEOL && e.newIdx == len(newLines)-1 && newNoEOL {
					b.WriteString("\\ No newline at end of file\n")
				}
			case opDel:
				b.WriteByte('-')
				b.WriteString(oldLines[e.oldIdx])
				b.WriteByte('\n')
				if e.oldIdx == len(oldLines)-1 && oldNoEOL {
					b.WriteString("\\ No newline at end of file\n")
				}
			case opIns:
				b.WriteByte('+')
				b.WriteString(newLines[e.newIdx])
				b.WriteByte('\n')
				if e.newIdx == len(newLines)-1 && newNoEOL {
					b.WriteString("\\ No newline at end of file\n")
				}
			}
		}
	}
}

func writeHunkRange(b *strings.Builder, start, count int) {
	b.WriteString(strconv.Itoa(start))
	if count != 1 {
		b.WriteByte(',')
		b.WriteString(strconv.Itoa(count))
	}
}

// Keep syscall referenced only if needed; avoid unused import.
var _ = syscall.ENOENT
