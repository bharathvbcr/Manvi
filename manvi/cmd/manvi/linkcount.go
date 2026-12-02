package main

import (
	"errors"
	"os"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/safefile"
)

// userConfigLinkCount is how many directory entries name the file at path,
// read from an open handle of it. safefile.LinkCount answers on every platform
// the build targets (st_nlink on unix, NumberOfLinks on Windows), so a hard
// link is counted wherever one can be made; a stand-in that reported one link
// on Windows let a second name of a repository file pass as operator scope.
func userConfigLinkCount(path string) (n uint64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return safefile.LinkCount(f)
}
