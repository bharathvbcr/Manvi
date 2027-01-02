package sandbox

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

type stagedFileSnapshot struct {
	size       int64
	mode       os.FileMode
	sha256     [32]byte
	linkTarget string
	isDir      bool
}

type stagedRoot struct {
	hostRoot     string
	stagedDir    string
	readOnly     bool
	gitDir       string
	gitCommonDir string
	hooksPath    string
	secretFiles  []string
	secretDirs   []string
	baseline     map[string]stagedFileSnapshot
}

type stagedWorkspace struct {
	worktreeRoot string
	stagedDir    string
	readOnly     bool
	primary      *stagedRoot
	extraRoots   []*stagedRoot
	closed       atomic.Bool
}

const (
	defaultMaxStagedWorkspaceFiles       = maxContainmentWalk
	defaultMaxStagedWorkspaceBytes int64 = 512 << 20 // 512 MiB
)

var (
	// Overridable in tests to exercise bounded staging disk usage without
	// allocating hundreds of megabytes.
	maxStagedWorkspaceFiles = defaultMaxStagedWorkspaceFiles
	maxStagedWorkspaceBytes = defaultMaxStagedWorkspaceBytes
)

func createIsolatedStageDir() (string, error) {
	stagedDir, err := os.MkdirTemp("", "manvi-stage-*")
	if err != nil {
		return "", fmt.Errorf("sandbox: create container staging directory: %w", err)
	}
	if runtime.GOOS != "windows" {
		if chErr := os.Chmod(stagedDir, 0o700); chErr != nil {
			_ = removeAllWritable(stagedDir)
			return "", fmt.Errorf("sandbox: chmod container staging directory: %w", chErr)
		}
	}
	if realStaged, rErr := filepath.EvalSymlinks(stagedDir); rErr == nil {
		stagedDir = realStaged
	} else {
		stagedDir = filepath.Clean(stagedDir)
	}
	return stagedDir, nil
}

// stageContainerWorkspace creates isolated 0700 temporary directories and
// copies non-secret files from spec.WorktreeRoot and each non-overlapping
// WritableRoots directory into them under shared file and byte budgets,
// excluding every discovered or configured secret file, secret directory,
// symlink targeting a secret or out-of-tree path, and .git metadata. It fails
// closed on any error and removes all staging directories before returning.
func stageContainerWorkspace(ctx context.Context, spec ContainerSpec) (*stagedWorkspace, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("sandbox: staging container workspace: %w", err)
	}

	plan, err := planContainerMounts(spec)
	if err != nil {
		return nil, err
	}

	for _, root := range plan.roots {
		info, statErr := os.Stat(root.canonHostRoot)
		if statErr != nil {
			return nil, fmt.Errorf("sandbox: stat container root %q for staging: %w", root.hostRoot, statErr)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("sandbox: container root %q must be a directory for staging", root.hostRoot)
		}
	}

	if err := spec.SecretDiscoveryMode.Validate(); err != nil {
		return nil, err
	}
	autoDiscover := spec.SecretDiscoveryMode == SecretDiscoveryMerge

	secretFiles := normalizeSecretPaths(spec.RepoSecretFiles)
	secretDirs := normalizeSecretPaths(spec.RepoSecretDirs)
	if autoDiscover {
		for _, root := range plan.roots {
			discFiles, discDirs, dErr := FindSecretPathsWithOptions(ctx, root.canonHostRoot, nil, spec.SecretWalk)
			if dErr != nil {
				return nil, fmt.Errorf("sandbox: discovering repository secrets for container staging: %w", dErr)
			}
			secretFiles = mergeSecretPaths(secretFiles, normalizeSecretPaths(discFiles))
			secretDirs = mergeSecretPaths(secretDirs, normalizeSecretPaths(discDirs))
		}
	}

	gitDir := normalizeOptionalPath(spec.GitDir)
	gitCommonDir := normalizeOptionalPath(spec.GitCommonDir)
	hooksPath := normalizeOptionalPath(spec.HooksPath)

	var createdDirs []string
	ok := false
	defer func() {
		if !ok {
			for _, d := range createdDirs {
				_ = removeAllWritable(d)
			}
		}
	}()

	var fileCount int
	var byteCount int64
	var primary *stagedRoot
	var extraRoots []*stagedRoot

	for _, root := range plan.roots {
		stagedDir, mkErr := createIsolatedStageDir()
		if mkErr != nil {
			return nil, mkErr
		}
		createdDirs = append(createdDirs, stagedDir)

		sr := &stagedRoot{
			hostRoot:     root.canonHostRoot,
			stagedDir:    stagedDir,
			readOnly:     root.readOnly,
			gitDir:       gitDir,
			gitCommonDir: gitCommonDir,
			hooksPath:    hooksPath,
			secretFiles:  secretFiles,
			secretDirs:   secretDirs,
			baseline:     make(map[string]stagedFileSnapshot),
		}
		if err := sr.copyDirToStage(ctx, sr.hostRoot, sr.stagedDir, "", autoDiscover, &fileCount, &byteCount); err != nil {
			return nil, err
		}
		if root.isWorktree {
			primary = sr
		} else {
			extraRoots = append(extraRoots, sr)
		}
	}

	ok = true
	return &stagedWorkspace{
		worktreeRoot: primary.hostRoot,
		stagedDir:    primary.stagedDir,
		readOnly:     primary.readOnly,
		primary:      primary,
		extraRoots:   extraRoots,
	}, nil
}

// stagedWritableRootMap returns a map of canonical host writable root paths to
// their isolated staging directories.
func (s *stagedWorkspace) stagedWritableRootMap() map[string]string {
	if s == nil || len(s.extraRoots) == 0 {
		return nil
	}
	out := make(map[string]string, len(s.extraRoots))
	for _, r := range s.extraRoots {
		out[r.hostRoot] = r.stagedDir
	}
	return out
}

func (s *stagedWorkspace) allRoots() []*stagedRoot {
	if s == nil {
		return nil
	}
	roots := make([]*stagedRoot, 0, 1+len(s.extraRoots))
	if s.primary != nil {
		roots = append(roots, s.primary)
	}
	roots = append(roots, s.extraRoots...)
	return roots
}

// Discard removes all temporary staging directories without syncing any changes
// back to the host. It is safe to call more than once.
func (s *stagedWorkspace) Discard() error {
	if s == nil || s.closed.Swap(true) {
		return nil
	}
	var errs []error
	for _, r := range s.allRoots() {
		if err := removeAllWritable(r.stagedDir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Close applies guarded non-secret edits from all staged directories back to
// their host roots (unless ReadOnly) and always deletes every temporary staging
// directory. It is safe to call on a nil receiver or more than once.
func (s *stagedWorkspace) Close() error {
	if s == nil || s.closed.Swap(true) {
		return nil
	}
	var errs []error
	var entryCount int
	for _, r := range s.allRoots() {
		if !r.readOnly {
			if syncErr := r.syncBack(&entryCount); syncErr != nil {
				errs = append(errs, syncErr)
			}
		}
		if removeErr := removeAllWritable(r.stagedDir); removeErr != nil {
			errs = append(errs, removeErr)
		}
	}
	return errors.Join(errs...)
}

func (s *stagedRoot) copyDirToStage(
	ctx context.Context,
	srcDir string,
	dstDir string,
	relPrefix string,
	autoDiscover bool,
	fileCount *int,
	byteCount *int64,
) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("sandbox: staging container workspace: %w", err)
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("sandbox: reading directory %s during container staging: %w", srcDir, err)
	}

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("sandbox: staging container workspace: %w", err)
		}
		name := entry.Name()
		slashRel := name
		if relPrefix != "" {
			slashRel = relPrefix + "/" + name
		}
		absSrc := filepath.Join(srcDir, name)
		absDst := filepath.Join(dstDir, name)

		// Never copy or modify .git metadata during staging.
		if isProtectedGitRel(slashRel) || isProtectedGitAbs(absSrc, s.hostRoot, s.gitDir, s.gitCommonDir, "") {
			continue
		}

		if entry.Type()&os.ModeSymlink != 0 {
			if s.shouldExcludeStageSymlink(absSrc, slashRel, autoDiscover) {
				continue
			}
			linkTarget, lErr := os.Readlink(absSrc)
			if lErr != nil {
				return fmt.Errorf("sandbox: reading symlink %s during staging: %w", absSrc, lErr)
			}
			*fileCount++
			if *fileCount > maxStagedWorkspaceFiles {
				return fmt.Errorf("sandbox: container workspace staging exceeded max entry limit (%d)", maxStagedWorkspaceFiles)
			}
			if err := os.Symlink(linkTarget, absDst); err != nil {
				return fmt.Errorf("sandbox: staging symlink %s: %w", slashRel, err)
			}
			s.baseline[slashRel] = stagedFileSnapshot{linkTarget: linkTarget}
			continue
		}

		if entry.IsDir() {
			if s.isStageSecretDir(absSrc, slashRel, autoDiscover) {
				continue
			}
			*fileCount++
			if *fileCount > maxStagedWorkspaceFiles {
				return fmt.Errorf("sandbox: container workspace staging exceeded max entry limit (%d)", maxStagedWorkspaceFiles)
			}
			info, iErr := entry.Info()
			if iErr != nil {
				return fmt.Errorf("sandbox: stat directory %s during staging: %w", absSrc, iErr)
			}
			perm := info.Mode().Perm()
			if err := os.MkdirAll(absDst, perm|0o700); err != nil {
				return fmt.Errorf("sandbox: creating staged directory %s: %w", slashRel, err)
			}
			s.baseline[slashRel] = stagedFileSnapshot{isDir: true, mode: perm}
			if err := s.copyDirToStage(ctx, absSrc, absDst, slashRel, autoDiscover, fileCount, byteCount); err != nil {
				return err
			}
			continue
		}

		if !entry.Type().IsRegular() {
			// Skip special files (sockets, FIFOs, device nodes).
			continue
		}

		if s.isStageSecretFile(absSrc, slashRel, autoDiscover) {
			continue
		}
		*fileCount++
		if *fileCount > maxStagedWorkspaceFiles {
			return fmt.Errorf("sandbox: container workspace staging exceeded max entry limit (%d)", maxStagedWorkspaceFiles)
		}
		info, iErr := entry.Info()
		if iErr != nil {
			return fmt.Errorf("sandbox: stat file %s during staging: %w", absSrc, iErr)
		}
		remaining := maxStagedWorkspaceBytes - *byteCount
		if info.Size() > remaining {
			return fmt.Errorf("sandbox: container workspace staging exceeded disk limit (%d bytes)", maxStagedWorkspaceBytes)
		}
		written, sum, copyErr := copyFileToStage(absSrc, absDst, info.Mode().Perm(), remaining)
		if copyErr != nil {
			return copyErr
		}
		*byteCount += written
		s.baseline[slashRel] = stagedFileSnapshot{
			size:   written,
			mode:   info.Mode().Perm(),
			sha256: sum,
		}
	}
	return nil
}

func copyFileToStage(src, dst string, perm os.FileMode, maxBytes int64) (int64, [32]byte, error) {
	var zero [32]byte
	// #nosec G304 -- src is enumerated within the resolved WorktreeRoot during staging.
	in, err := os.Open(src)
	if err != nil {
		return 0, zero, fmt.Errorf("sandbox: opening %s for staging: %w", src, err)
	}
	defer func() { _ = in.Close() }()

	stat, err := in.Stat()
	if err != nil {
		return 0, zero, fmt.Errorf("sandbox: stat %s for staging: %w", src, err)
	}
	if !stat.Mode().IsRegular() {
		return 0, zero, fmt.Errorf("sandbox: refusing to stage non-regular file %s", src)
	}

	dstPerm := perm
	if runtime.GOOS == "windows" {
		dstPerm |= 0o200
	}
	// #nosec G304 -- dst is inside the newly created 0700 staging directory.
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, dstPerm)
	if err != nil {
		return 0, zero, fmt.Errorf("sandbox: creating staged file %s: %w", dst, err)
	}

	h := sha256.New()
	limited := io.LimitReader(in, maxBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(out, h), limited)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return 0, zero, fmt.Errorf("sandbox: copying %s to stage: %w", src, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(dst)
		return 0, zero, fmt.Errorf("sandbox: closing staged file %s: %w", dst, closeErr)
	}
	if written > maxBytes {
		_ = os.Remove(dst)
		return 0, zero, fmt.Errorf("sandbox: container workspace staging exceeded disk limit (%d bytes)", maxStagedWorkspaceBytes)
	}

	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return written, sum, nil
}

func (s *stagedRoot) isStageSecretDir(absPath, slashRel string, autoDiscover bool) bool {
	if isPathWithinAny(absPath, s.secretDirs) {
		return true
	}
	if autoDiscover && isSecretRelPath(slashRel, true) {
		return true
	}
	return false
}

func (s *stagedRoot) isStageSecretFile(absPath, slashRel string, autoDiscover bool) bool {
	if isSecretAbsPath(absPath, s.secretFiles, s.secretDirs) {
		return true
	}
	if autoDiscover && isSecretRelPath(slashRel, false) {
		return true
	}
	return false
}

func (s *stagedRoot) shouldExcludeStageSymlink(absSrc, slashRel string, autoDiscover bool) bool {
	if s.isStageSecretFile(absSrc, slashRel, autoDiscover) {
		return true
	}
	linkTarget, err := os.Readlink(absSrc)
	if err != nil {
		return true
	}
	lexicalTarget := resolveSymlinkLexical(absSrc, linkTarget)
	if s.targetIsExcludedForStage(lexicalTarget, autoDiscover) {
		return true
	}
	if realTarget, rErr := filepath.EvalSymlinks(absSrc); rErr == nil {
		if s.targetIsExcludedForStage(realTarget, autoDiscover) {
			return true
		}
	}
	return false
}

func (s *stagedRoot) targetIsExcludedForStage(targetAbs string, autoDiscover bool) bool {
	if !isPathWithin(targetAbs, s.hostRoot) {
		return true
	}
	if isProtectedGitAbs(targetAbs, s.hostRoot, s.gitDir, s.gitCommonDir, s.hooksPath) {
		return true
	}
	if isSecretAbsPath(targetAbs, s.secretFiles, s.secretDirs) {
		return true
	}
	if rel, err := filepath.Rel(s.hostRoot, targetAbs); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		slashRel := filepath.ToSlash(rel)
		if isProtectedGitRel(slashRel) {
			return true
		}
		if autoDiscover && (isSecretRelPath(slashRel, false) || isSecretRelPath(slashRel, true)) {
			return true
		}
	}
	return false
}

func (s *stagedRoot) syncBack(entryCount *int) error {
	seen := make(map[string]bool)
	var errs []error

	if err := s.syncDirFromStage(s.stagedDir, "", seen, entryCount, &errs); err != nil {
		errs = append(errs, err)
	}

	// Remove host files that existed in the non-secret baseline and were
	// deleted inside the staged directory. Never remove secret or git paths,
	// and never recursively remove directories (so host secret files inside a
	// non-secret directory remain intact).
	deletedKeys := make([]string, 0)
	for rel := range s.baseline {
		if !seen[rel] {
			deletedKeys = append(deletedKeys, rel)
		}
	}
	sort.Slice(deletedKeys, func(i, j int) bool {
		if len(deletedKeys[i]) != len(deletedKeys[j]) {
			return len(deletedKeys[i]) > len(deletedKeys[j])
		}
		return deletedKeys[i] > deletedKeys[j]
	})
	for _, slashRel := range deletedKeys {
		snap := s.baseline[slashRel]
		hostPath := filepath.Join(s.hostRoot, filepath.FromSlash(slashRel))
		if isProtectedGitRel(slashRel) || isProtectedGitAbs(hostPath, s.hostRoot, s.gitDir, s.gitCommonDir, s.hooksPath) {
			continue
		}
		if isSecretRelPath(slashRel, snap.isDir) || isSecretAbsPath(hostPath, s.secretFiles, s.secretDirs) {
			continue
		}
		if err := ensureNoHostSymlinkAncestors(s.hostRoot, hostPath); err != nil {
			errs = append(errs, err)
			continue
		}
		if snap.isDir {
			// os.Remove only removes an empty directory, preserving any host
			// secret files that were excluded from the staged copy.
			_ = os.Remove(hostPath)
			continue
		}
		if err := os.Remove(hostPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("sandbox: removing deleted file %s during sync-back: %w", slashRel, err))
		}
	}

	return errors.Join(errs...)
}

func (s *stagedRoot) syncDirFromStage(
	curStageDir string,
	relPrefix string,
	seen map[string]bool,
	entryCount *int,
	errs *[]error,
) error {
	entries, err := os.ReadDir(curStageDir)
	if err != nil {
		return fmt.Errorf("sandbox: reading staged directory %s during sync-back: %w", curStageDir, err)
	}

	for _, entry := range entries {
		*entryCount++
		if *entryCount > maxStagedWorkspaceFiles {
			return fmt.Errorf("sandbox: sync-back exceeded max entry limit (%d)", maxStagedWorkspaceFiles)
		}

		name := entry.Name()
		slashRel := name
		if relPrefix != "" {
			slashRel = relPrefix + "/" + name
		}
		stagedPath := filepath.Join(curStageDir, name)
		hostPath := filepath.Join(s.hostRoot, filepath.FromSlash(slashRel))

		if isProtectedGitRel(slashRel) || isProtectedGitAbs(hostPath, s.hostRoot, s.gitDir, s.gitCommonDir, s.hooksPath) {
			*errs = append(*errs, fmt.Errorf("sandbox: refusing sync-back to protected git path %q", slashRel))
			continue
		}
		if isSecretRelPath(slashRel, entry.IsDir()) || isSecretAbsPath(hostPath, s.secretFiles, s.secretDirs) {
			*errs = append(*errs, fmt.Errorf("sandbox: refusing sync-back to secret path %q", slashRel))
			continue
		}

		seen[slashRel] = true

		if entry.Type()&os.ModeSymlink != 0 {
			linkTarget, lErr := os.Readlink(stagedPath)
			if lErr != nil {
				*errs = append(*errs, fmt.Errorf("sandbox: reading staged symlink %q: %w", slashRel, lErr))
				continue
			}
			if snap, ok := s.baseline[slashRel]; ok && !snap.isDir && snap.linkTarget == linkTarget {
				continue
			}
			if vErr := s.validateSyncSymlinkTarget(hostPath, linkTarget); vErr != nil {
				*errs = append(*errs, fmt.Errorf("sandbox: rejecting symlink %q during sync-back: %w", slashRel, vErr))
				continue
			}
			if aErr := ensureNoHostSymlinkAncestors(s.hostRoot, hostPath); aErr != nil {
				*errs = append(*errs, aErr)
				continue
			}
			if mkErr := os.MkdirAll(filepath.Dir(hostPath), 0o750); mkErr != nil {
				*errs = append(*errs, fmt.Errorf("sandbox: creating parent directory for %q: %w", slashRel, mkErr))
				continue
			}
			if err := replaceHostSymlink(hostPath, linkTarget); err != nil {
				*errs = append(*errs, fmt.Errorf("sandbox: syncing symlink %q: %w", slashRel, err))
			}
			continue
		}

		if entry.IsDir() {
			if aErr := ensureNoHostSymlinkAncestors(s.hostRoot, hostPath); aErr != nil {
				*errs = append(*errs, aErr)
				continue
			}
			if hInfo, statErr := os.Lstat(hostPath); statErr == nil {
				if hInfo.Mode()&os.ModeSymlink != 0 || !hInfo.IsDir() {
					*errs = append(*errs, fmt.Errorf("sandbox: refusing to sync directory %q over non-directory host path", slashRel))
					continue
				}
			} else if errors.Is(statErr, os.ErrNotExist) {
				info, iErr := entry.Info()
				perm := os.FileMode(0o750)
				if iErr == nil {
					perm = info.Mode().Perm()
				}
				if mkErr := os.MkdirAll(hostPath, perm|0o700); mkErr != nil {
					*errs = append(*errs, fmt.Errorf("sandbox: creating directory %q during sync-back: %w", slashRel, mkErr))
					continue
				}
			}
			if subErr := s.syncDirFromStage(stagedPath, slashRel, seen, entryCount, errs); subErr != nil {
				return subErr
			}
			continue
		}

		if !entry.Type().IsRegular() {
			continue
		}

		info, iErr := entry.Info()
		if iErr != nil {
			*errs = append(*errs, fmt.Errorf("sandbox: stat staged file %q: %w", slashRel, iErr))
			continue
		}
		size, sum, hErr := hashRegularFile(stagedPath)
		if hErr != nil {
			*errs = append(*errs, fmt.Errorf("sandbox: hashing staged file %q: %w", slashRel, hErr))
			continue
		}
		if snap, ok := s.baseline[slashRel]; ok && !snap.isDir && snap.linkTarget == "" &&
			snap.size == size && snap.mode == info.Mode().Perm() && snap.sha256 == sum {
			continue
		}

		if aErr := ensureNoHostSymlinkAncestors(s.hostRoot, hostPath); aErr != nil {
			*errs = append(*errs, aErr)
			continue
		}
		if mkErr := os.MkdirAll(filepath.Dir(hostPath), 0o750); mkErr != nil {
			*errs = append(*errs, fmt.Errorf("sandbox: creating parent directory for %q: %w", slashRel, mkErr))
			continue
		}
		if wErr := copyFileAtomic(stagedPath, hostPath, info.Mode().Perm()); wErr != nil {
			*errs = append(*errs, fmt.Errorf("sandbox: syncing file %q: %w", slashRel, wErr))
		}
	}
	return nil
}

func (s *stagedRoot) validateSyncSymlinkTarget(hostPath, linkTarget string) error {
	if strings.TrimSpace(linkTarget) == "" {
		return errors.New("empty symlink target")
	}
	lexicalTarget := resolveSymlinkLexical(hostPath, linkTarget)
	if err := s.checkSyncTargetPath(lexicalTarget); err != nil {
		return err
	}
	// Also resolve the deepest existing prefix on the host to catch symlinks
	// chaining through an existing host symlink into a forbidden destination.
	resolvedPrefix, err := resolveDeepestExistingPrefix(lexicalTarget)
	if err != nil {
		return err
	}
	if err := s.checkSyncTargetPath(resolvedPrefix); err != nil {
		return err
	}
	return nil
}

func (s *stagedRoot) checkSyncTargetPath(targetAbs string) error {
	if !isPathWithin(targetAbs, s.hostRoot) {
		return fmt.Errorf("target %q escapes staged root", targetAbs)
	}
	if isProtectedGitAbs(targetAbs, s.hostRoot, s.gitDir, s.gitCommonDir, s.hooksPath) {
		return fmt.Errorf("target %q points into protected git metadata", targetAbs)
	}
	if isSecretAbsPath(targetAbs, s.secretFiles, s.secretDirs) {
		return fmt.Errorf("target %q points to a secret path", targetAbs)
	}
	if rel, err := filepath.Rel(s.hostRoot, targetAbs); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		slashRel := filepath.ToSlash(rel)
		if isProtectedGitRel(slashRel) {
			return fmt.Errorf("target %q points into .git metadata", slashRel)
		}
		if isSecretRelPath(slashRel, false) || isSecretRelPath(slashRel, true) {
			return fmt.Errorf("target %q matches secret path patterns", slashRel)
		}
	}
	return nil
}

func resolveSymlinkLexical(linkPath, linkTarget string) string {
	if filepath.IsAbs(linkTarget) {
		return filepath.Clean(linkTarget)
	}
	return filepath.Clean(filepath.Join(filepath.Dir(linkPath), linkTarget))
}

func resolveDeepestExistingPrefix(targetAbs string) (string, error) {
	cur := filepath.Clean(targetAbs)
	var suffix []string
	for {
		realCur, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				realCur = filepath.Join(realCur, suffix[i])
			}
			return filepath.Clean(realCur), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(targetAbs), nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

func ensureNoHostSymlinkAncestors(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("sandbox: refusing sync-back outside worktree root: %q", target)
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	cur := root
	// Check every ancestor directory between root and target (excluding target itself).
	for i := 0; i < len(parts)-1; i++ {
		cur = filepath.Join(cur, parts[i])
		info, lErr := os.Lstat(cur)
		if errors.Is(lErr, os.ErrNotExist) {
			return nil
		}
		if lErr != nil {
			return fmt.Errorf("sandbox: stat host path %q: %w", cur, lErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("sandbox: refusing sync-back through host symlink directory %q", cur)
		}
		if !info.IsDir() {
			return fmt.Errorf("sandbox: refusing sync-back through non-directory host path %q", cur)
		}
	}
	return nil
}

func hashRegularFile(p string) (int64, [32]byte, error) {
	var zero [32]byte
	// #nosec G304 -- p is an enumerated regular file inside the staging directory.
	f, err := os.Open(p)
	if err != nil {
		return 0, zero, err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, zero, err
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return n, sum, nil
}

func copyFileAtomic(src, dst string, perm os.FileMode) error {
	// #nosec G304 -- src is inside the staging directory.
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".manvi-sync-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(perm); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}

func replaceHostSymlink(hostPath, linkTarget string) error {
	if _, err := os.Lstat(hostPath); err == nil {
		if rmErr := os.Remove(hostPath); rmErr != nil {
			return rmErr
		}
	}
	return os.Symlink(linkTarget, hostPath)
}

func isProtectedGitRel(slashRel string) bool {
	if slashRel == ".git" || strings.HasPrefix(slashRel, ".git/") {
		return true
	}
	for _, seg := range strings.Split(slashRel, "/") {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	return false
}

func isProtectedGitAbs(absPath, worktreeRoot, gitDir, gitCommonDir, hooksPath string) bool {
	clean := filepath.Clean(absPath)
	for _, protected := range []string{gitDir, gitCommonDir, hooksPath} {
		if protected == "" {
			continue
		}
		if clean == protected || isPathWithin(clean, protected) {
			return true
		}
	}
	if worktreeRoot != "" {
		dotGit := filepath.Join(worktreeRoot, ".git")
		if clean == dotGit || isPathWithin(clean, dotGit) {
			return true
		}
	}
	return false
}

func isSecretRelPath(slashRel string, isDir bool) bool {
	if slashRel == "" {
		return false
	}
	if isDir {
		if hit, _, err := matchSecretPathAnyFold(policy.GoMatcher, policy.SecretPathPatterns, slashRel+"/"+subtreeProbe); err == nil && hit {
			return true
		}
	}
	if hit, _, err := matchSecretPathAnyFold(policy.GoMatcher, policy.SecretPathPatterns, slashRel); err == nil && hit {
		return true
	}
	return false
}

func isSecretAbsPath(absPath string, secretFiles, secretDirs []string) bool {
	clean := filepath.Clean(absPath)
	if isPathWithinAny(clean, secretDirs) {
		return true
	}
	for _, sf := range secretFiles {
		if sf != "" && clean == sf {
			return true
		}
	}
	return false
}

func normalizeSecretPaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		if realP, err := filepath.EvalSymlinks(trimmed); err == nil {
			out = append(out, filepath.Clean(realP))
		} else {
			out = append(out, filepath.Clean(trimmed))
		}
	}
	return dedupeSorted(out)
}

func normalizeOptionalPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if realP, err := filepath.EvalSymlinks(trimmed); err == nil {
		return filepath.Clean(realP)
	}
	return filepath.Clean(trimmed)
}

func removeAllWritable(root string) error {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	err := os.RemoveAll(root)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	// Make directories and files owner-writable in case the container created
	// read-only entries inside the staged directory.
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil //nolint:nilerr // best effort: an unreadable entry is skipped so the rest still get their write bit, and the RemoveAll below reports what remains
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700)
		} else {
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	if retryErr := os.RemoveAll(root); retryErr != nil && !errors.Is(retryErr, os.ErrNotExist) {
		return retryErr
	}
	return nil
}
