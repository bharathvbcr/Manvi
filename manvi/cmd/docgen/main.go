// Command docgen generates deterministic dependency and Gusset policy-engine
// documentation blocks from manvi/go.mod, verify.sh, and Go source metadata.
//
// Usage:
//
//	go run ./cmd/docgen --root .. --check
//	go run ./cmd/docgen --root .. --fix
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if _, werr := fmt.Fprintf(os.Stderr, "docgen: %v\n", err); werr != nil {
			os.Exit(1)
		}
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("docgen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "..", "repository root directory containing verify.sh, README.md, and manvi/")
	check := fs.Bool("check", false, "verify generated blocks are up to date without modifying files")
	fix := fs.Bool("fix", false, "rewrite generated blocks in place")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	if *check && *fix {
		return fmt.Errorf("--check and --fix are mutually exclusive")
	}
	if !*check && !*fix {
		*check = true
	}

	rootFS, err := os.OpenRoot(*root)
	if err != nil {
		return fmt.Errorf("open root %s: %w", *root, err)
	}
	defer func() {
		_ = rootFS.Close()
	}()

	facts, err := loadFacts(rootFS)
	if err != nil {
		return err
	}

	changes, err := syncDocs(rootFS, facts, *fix)
	if err != nil {
		return err
	}

	if *fix {
		if len(changes) == 0 {
			if _, err := fmt.Fprintln(stdout, "docgen: all generated blocks already up to date"); err != nil {
				return fmt.Errorf("write stdout: %w", err)
			}
			return nil
		}
		for _, ch := range changes {
			if _, err := fmt.Fprintf(stdout, "docgen: updated %s\n", ch.Path); err != nil {
				return fmt.Errorf("write stdout: %w", err)
			}
		}
		return nil
	}

	if len(changes) == 0 {
		if _, err := fmt.Fprintf(stdout, "docgen: ok (%d direct dependencies, policy matcher: %s)\n", len(facts.DirectDeps), facts.PolicyMatcher); err != nil {
			return fmt.Errorf("write stdout: %w", err)
		}
		return nil
	}

	for _, ch := range changes {
		if _, err := fmt.Fprintf(stderr, "--- %s (current)\n+++ %s (generated)\n%s\n", ch.Path, ch.Path, ch.Diff); err != nil {
			return fmt.Errorf("write diff: %w", err)
		}
	}
	return fmt.Errorf("%d file(s) out of date; run ./verify.sh --fix or (cd manvi && go run ./cmd/docgen --root .. --fix)", len(changes))
}
