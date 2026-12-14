package contract

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
)

// TestCLIAndConfigurationDocMatchesGenerator runs the CLI doc generator in
// check mode against the committed docs/CLI_AND_CONFIGURATION.md and fails if
// any generated section (CLI Command Reference, Headless Exit Codes, Flag
// Catalog, User Config Allowlist, or Repository Auto-Preparation) differs.
func TestCLIAndConfigurationDocMatchesGenerator(t *testing.T) {
	path := filepath.Join(docRoot, "docs", "CLI_AND_CONFIGURATION.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	rendered, err := clidocs.RenderCLIAndConfigDoc(string(raw))
	if err != nil {
		t.Fatalf("render %s: %v", path, err)
	}
	if string(raw) != rendered {
		t.Fatalf("docs/CLI_AND_CONFIGURATION.md differs from generated output.\nRegenerate with: (cd manvi && go generate ./...)")
	}
}

// TestCLIAndConfigurationDocGeneratorIsDeterministic verifies that two
// consecutive renders produce byte-identical output.
func TestCLIAndConfigurationDocGeneratorIsDeterministic(t *testing.T) {
	path := filepath.Join(docRoot, "docs", "CLI_AND_CONFIGURATION.md")
	raw := readDoc(t, path)
	first, err := clidocs.RenderCLIAndConfigDoc(raw)
	if err != nil {
		t.Fatalf("first render: %v", err)
	}
	second, err := clidocs.RenderCLIAndConfigDoc(first)
	if err != nil {
		t.Fatalf("second render: %v", err)
	}
	if first != second {
		t.Fatalf("CLI doc generator is not deterministic (%d vs %d bytes)", len(first), len(second))
	}
}
