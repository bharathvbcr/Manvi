package treefile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// FileSystemProbe is what ProbeSingleLinkFileSystemUnder asked and was told.
type FileSystemProbe struct {
	// Dir is the directory the probe was asked about: rel below anchor.
	Dir string
	// Probed is the directory whose file system was asked, or that the probe
	// stopped at when it could not ask: Dir itself, or where Dir does not exist
	// yet, its nearest existing directory on the way to it.
	Probed string
	// Ancestor is true only where the file system was asked (the probe answered,
	// supported or refused) of a directory above Dir because Dir does not exist
	// yet. It is false for every answer about Dir itself and for every probe
	// that could not ask, wherever it stopped.
	Ancestor bool
	// FileSystem names the file system as the platform reports it; empty where
	// it could not be asked or is not asked on this platform.
	FileSystem string
}

// ProbeSingleLinkFileSystemUnder asks, creating and writing nothing, whether a
// single-link read (ReadOptions.SingleLink), and so a SingleLink publish, can be
// confirmed on the file system that holds the directory rel below anchor, with
// the same decision a read takes. nil is supported; an
// *UnsupportedFileSystemError is an unsupported file system refusal; ErrRefused
// is a containment refusal (path escape, symlink, or non-directory component);
// any other error is could not be determined, which is not supported.
//
// It reaches the directory the way a store over (anchor, rel) does (OpenDir):
// anchor is opened as given, which the caller vouches for, and every component
// of rel is opened as a verified Child, so a link anywhere below the anchor is
// not followed and the probe cannot answer for a directory the store would
// never write to. Where a component does not exist yet, the deepest directory
// that does is asked, since that is where the store would make it. An anchor
// that does not exist yet is made by path when the store first writes, so it
// is answered for its nearest existing ancestor by path.
//
// On Windows a directory alone cannot settle every volume: one that would be
// asked for its 128-bit name list is could-not-determine (see probeDirectory).
func ProbeSingleLinkFileSystemUnder(anchor, rel string) (FileSystemProbe, error) {
	rel = filepath.Clean(rel)
	probe := FileSystemProbe{Dir: filepath.Join(anchor, rel), Probed: anchor}
	if rel != "." && !filepath.IsLocal(rel) {
		return probe, pathRefusal(rel, "leaves the directory it is resolved under")
	}
	root, err := Open(anchor)
	if errors.Is(err, fs.ErrNotExist) {
		probed, err := nearestExistingDirectory(anchor)
		probe.Probed = probed
		if errors.Is(err, ErrRefused) {
			return probe, err
		}
		if err != nil {
			return probe, fmt.Errorf("%w: %w", ErrFileSystemUnknown, err)
		}
		if root, err = Open(probed); err != nil {
			return probe, fmt.Errorf("%w: opening %s: %w", ErrFileSystemUnknown, QuotePath(probed), err)
		}
		defer func() { _ = root.Close() }()
		return answer(probe, root, true)
	}
	if err != nil {
		return probe, fmt.Errorf("%w: opening %s: %w", ErrFileSystemUnknown, QuotePath(anchor), err)
	}
	if rel == "." {
		defer func() { _ = root.Close() }()
		return answer(probe, root, false)
	}
	current := root
	defer func() { _ = current.Close() }()
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		next, err := Child(current, part, 0)
		if IsNotExist(err) {
			return answer(probe, current, true)
		}
		if errors.Is(err, ErrRefused) {
			return probe, fmt.Errorf("opening %s: %w", QuotePath(filepath.Join(probe.Probed, part)), err)
		}
		if err != nil {
			return probe, fmt.Errorf("%w: opening %s: %w", ErrFileSystemUnknown, QuotePath(filepath.Join(probe.Probed, part)), err)
		}
		_ = current.Close()
		current = next
		probe.Probed = filepath.Join(probe.Probed, part)
	}
	return answer(probe, current, false)
}

// answer asks the decision of the directory dir, which is probe.Probed; above
// says it is an ancestor of probe.Dir, which does not exist yet.
func answer(probe FileSystemProbe, dir *os.Root, above bool) (FileSystemProbe, error) {
	name, err := probeDirectory(dir)
	probe.FileSystem = name
	var refused *UnsupportedFileSystemError
	probe.Ancestor = above && (err == nil || errors.As(err, &refused))
	return probe, err
}

// nearestExistingDirectory is path made absolute if it is a directory, or the
// closest of its ancestors that exists, which must be a directory. A dangling
// symbolic link at or above path is refused with ErrRefused rather than
// skipped as a missing path.
func nearestExistingDirectory(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return path, err
	}
	for {
		linfo, lerr := os.Lstat(p)
		switch {
		case lerr == nil && linfo.Mode()&fs.ModeSymlink != 0:
			info, err := os.Stat(p)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return p, pathRefusal(p, "is a dangling symbolic link")
			case err != nil:
				return p, err
			case info.IsDir():
				return p, nil
			default:
				return p, fmt.Errorf("%s exists and is not a directory", QuotePath(p))
			}
		case lerr == nil && linfo.IsDir():
			return p, nil
		case lerr == nil:
			return p, fmt.Errorf("%s exists and is not a directory", QuotePath(p))
		case !errors.Is(lerr, fs.ErrNotExist):
			return p, lerr
		}
		parent := filepath.Dir(p)
		if parent == p {
			return p, fmt.Errorf("no part of %s exists", QuotePath(path))
		}
		p = parent
	}
}
