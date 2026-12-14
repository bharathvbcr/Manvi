// Command clidocgen renders the generated reference sections in
// docs/CLI_AND_CONFIGURATION.md from Manvi's structured Go metadata.
//
// Run via `go generate ./...` inside manvi/, or pass `-check` in CI to fail
// when the committed document differs from the generated output.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
)

func main() {
	docPath := flag.String("doc", "../docs/CLI_AND_CONFIGURATION.md", "path to docs/CLI_AND_CONFIGURATION.md")
	check := flag.Bool("check", false, "exit non-zero if the document differs from generated output without writing")
	flag.Parse()

	cleanPath := filepath.Clean(*docPath)
	// #nosec G304 -- docPath is an explicit CLI flag pointing to the repository's CLI documentation file.
	raw, err := os.ReadFile(cleanPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "clidocgen: read %s: %v\n", cleanPath, err)
		os.Exit(1)
	}

	rendered, err := clidocs.RenderCLIAndConfigDoc(string(raw))
	if err != nil {
		fmt.Fprintf(os.Stderr, "clidocgen: render %s: %v\n", cleanPath, err)
		os.Exit(1)
	}

	if *check {
		if string(raw) != rendered {
			fmt.Fprintf(os.Stderr, "clidocgen: %s is out of date; run `cd manvi && go generate ./...`\n", cleanPath)
			os.Exit(1)
		}
		return
	}

	if string(raw) == rendered {
		return
	}
	// #nosec G306 -- regenerates a tracked documentation file; world-readable like every other repo doc.
	if err := os.WriteFile(cleanPath, []byte(rendered), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "clidocgen: write %s: %v\n", cleanPath, err)
		os.Exit(1)
	}
}
