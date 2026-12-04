package treefile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// FileSystemProbe is what ProbeSingleLinkFileSystem asked and was told.
type FileSystemProbe struct {
	// Probed is the directory that was asked: the path itself, or, where it
	// does not exist yet, its nearest existing ancestor, which is where it
	// would be made.
	Probed string
	// FileSystem names the file system as the platform reports it; empty where
	// it could not be asked or is not asked on this platform.
	FileSystem string
}

// ProbeSingleLinkFileSystem asks, creating and writing nothing, whether a
// single-link read (ReadOptions.SingleLink), and so a SingleLink publish, can be
// confirmed on the file system that holds the directory path, with the same
// decision a read takes. nil is supported; an *UnsupportedFileSystemError is
// refused; any other error is could not be determined, which is not supported.
// On Windows a directory alone cannot settle every volume: one that would be
// asked for its 128-bit name list is could-not-determine (see probeDirectory).
func ProbeSingleLinkFileSystem(path string) (FileSystemProbe, error) {
	probed, err := nearestExistingDirectory(path)
	if err != nil {
		return FileSystemProbe{Probed: probed}, fmt.Errorf("%w: %w", ErrFileSystemUnknown, err)
	}
	root, err := os.OpenRoot(probed)
	if err != nil {
		return FileSystemProbe{Probed: probed}, fmt.Errorf("%w: opening %s: %w", ErrFileSystemUnknown, probed, err)
	}
	defer func() { _ = root.Close() }()
	name, err := probeDirectory(root)
	return FileSystemProbe{Probed: probed, FileSystem: name}, err
}

// nearestExistingDirectory is path made absolute if it is a directory, or the
// closest of its ancestors that exists, which must be a directory.
func nearestExistingDirectory(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return path, err
	}
	for {
		info, err := os.Stat(p)
		switch {
		case err == nil && info.IsDir():
			return p, nil
		case err == nil:
			return p, fmt.Errorf("%s exists and is not a directory", p)
		case !errors.Is(err, fs.ErrNotExist):
			return p, err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return p, fmt.Errorf("no part of %s exists", path)
		}
		p = parent
	}
}
