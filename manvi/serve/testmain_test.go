package serve

import (
	"os"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/dcredacttest"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

// TestMain fails the package when a test leaves a dcstore child process behind.
func TestMain(m *testing.M) {
	dcredacttest.Answer()
	// Building a managed runner is often a test's first call to a fresh store,
	// which can outlast the product's bound on a loaded Windows runner.
	budgetPoolStoreTimeout = storeguard.CallTimeout
	os.Exit(storeguard.Run(m))
}
