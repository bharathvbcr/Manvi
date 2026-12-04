//go:build unix && !darwin && !linux

package treefile

import "os"

// handleFileSystem does not ask here: no file system on these platforms is
// allowed a single-link read (singleLinkFileSystemAllowed), so its name would
// not change the answer.
func handleFileSystem(*os.File) (string, error) { return "", nil }
