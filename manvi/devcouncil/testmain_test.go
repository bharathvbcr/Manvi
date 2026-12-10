package devcouncil

import (
	"os"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

// TestMain fails the package when a test leaves a dcstore child process behind.
// A copy of this binary installed as a stand-in (see installStandin) acts out
// its stand-in instead of running tests.
func TestMain(m *testing.M) {
	if code, ok := runGitHookIfAsked(); ok {
		os.Exit(code)
	}
	if code, ok := runStandinIfAsked(); ok {
		os.Exit(code)
	}
	os.Exit(storeguard.Run(m))
}
