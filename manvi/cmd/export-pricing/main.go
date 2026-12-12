package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func main() {
	outPath := flag.String("out", filepath.Join("..", "contracts", "pricing-catalog.v1.json"), "output path for the exported pricing catalog JSON")
	checkOnly := flag.Bool("check", false, "verify the existing file matches the generated catalog without modifying it")
	flag.Parse()

	cat, err := budget.BuildCatalog(budget.PricingCatalogVersion, anthropic.Name, anthropic.AllPrices(), true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "export-pricing: %v\n", err)
		os.Exit(1)
	}
	encoded, err := budget.MarshalCatalog(cat)
	if err != nil {
		fmt.Fprintf(os.Stderr, "export-pricing: %v\n", err)
		os.Exit(1)
	}

	if *checkOnly {
		existing, err := os.ReadFile(*outPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "export-pricing: read %s: %v\n", *outPath, err)
			os.Exit(1)
		}
		if !bytes.Equal(existing, encoded) {
			fmt.Fprintf(os.Stderr, "export-pricing: %s is out of date with anthropic.AllPrices(); run `go run ./cmd/export-pricing`\n", *outPath)
			os.Exit(1)
		}
		fmt.Printf("export-pricing: %s is up to date (version=%s checksum=%s)\n", *outPath, cat.CatalogVersion, cat.ChecksumSHA256)
		return
	}

	if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "export-pricing: mkdir: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(*outPath, encoded, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "export-pricing: write %s: %v\n", *outPath, err)
		os.Exit(1)
	}
	fmt.Printf("export-pricing: wrote %s (version=%s models=%d checksum=%s)\n", *outPath, cat.CatalogVersion, len(cat.Models), cat.ChecksumSHA256)
}
