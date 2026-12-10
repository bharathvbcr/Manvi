package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	switch cmd {
	case "validate":
		fs := flag.NewFlagSet("validate", flag.ExitOnError)
		idlPath := fs.String("idl", "../contracts/serve.openrpc.json", "path to canonical OpenRPC IDL")
		_ = fs.Parse(os.Args[2:])
		doc, err := LoadSpec(*idlPath)
		if err != nil {
			fatalf("%v", err)
		}
		if errs := Validate(doc); len(errs) > 0 {
			for _, e := range errs {
				fmt.Fprintf(os.Stderr, "validation error: %s\n", e)
			}
			os.Exit(1)
		}
		fmt.Printf("OK: %s validated (%d methods, %d error codes, %d schemas, %d enums)\n",
			*idlPath, len(doc.Methods), len(doc.ErrorCodes), len(doc.Components.Schemas), len(doc.Enums))

	case "generate", "check":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		idlPath := fs.String("idl", "../contracts/serve.openrpc.json", "path to canonical OpenRPC IDL")
		manviRoot := fs.String("manvi-root", "..", "path to Manvi repository root")
		waylodeRoot := fs.String("waylode-root", "", "optional path to GitPulse/Waylode repository root")
		_ = fs.Parse(os.Args[2:])

		doc, err := LoadSpec(*idlPath)
		if err != nil {
			fatalf("%v", err)
		}
		if errs := Validate(doc); len(errs) > 0 {
			for _, e := range errs {
				fmt.Fprintf(os.Stderr, "validation error: %s\n", e)
			}
			os.Exit(1)
		}

		outputs, err := buildOutputs(doc, *manviRoot, *waylodeRoot)
		if err != nil {
			fatalf("generate: %v", err)
		}

		if cmd == "check" {
			var stale []string
			for _, out := range outputs {
				got, err := os.ReadFile(out.Path)
				if err != nil {
					stale = append(stale, fmt.Sprintf("%s: cannot read (%v)", out.Path, err))
					continue
				}
				if !bytes.Equal(got, out.Content) {
					stale = append(stale, fmt.Sprintf("%s: out of date with %s", out.Path, *idlPath))
				}
			}
			if len(stale) > 0 {
				for _, s := range stale {
					fmt.Fprintf(os.Stderr, "drift: %s\n", s)
				}
				os.Exit(1)
			}
			fmt.Printf("OK: %d generated artifacts match %s\n", len(outputs), *idlPath)
			return
		}

		for _, out := range outputs {
			if err := os.MkdirAll(filepath.Dir(out.Path), 0o755); err != nil {
				fatalf("mkdir %s: %v", out.Path, err)
			}
			if err := os.WriteFile(out.Path, out.Content, 0o644); err != nil {
				fatalf("write %s: %v", out.Path, err)
			}
			sum := sha256.Sum256(out.Content)
			fmt.Printf("wrote %s (%s)\n", out.Path, hex.EncodeToString(sum[:8]))
		}

	case "compat":
		fs := flag.NewFlagSet("compat", flag.ExitOnError)
		basePath := fs.String("base", "", "path to baseline serve.openrpc.json")
		headPath := fs.String("head", "../contracts/serve.openrpc.json", "path to candidate serve.openrpc.json")
		_ = fs.Parse(os.Args[2:])
		if *basePath == "" {
			fatalf("compat requires --base <path>")
		}
		baseDoc, err := LoadSpec(*basePath)
		if err != nil {
			fatalf("base: %v", err)
		}
		headDoc, err := LoadSpec(*headPath)
		if err != nil {
			fatalf("head: %v", err)
		}
		if breaks := CheckCompatibility(baseDoc, headDoc); len(breaks) > 0 {
			for _, b := range breaks {
				fmt.Fprintf(os.Stderr, "breaking change: %s\n", b)
			}
			os.Exit(1)
		}
		fmt.Printf("OK: %s is backward-compatible with %s (ProtocolVersion = %d)\n", *headPath, *basePath, headDoc.Info.Protocol)

	default:
		usage()
		os.Exit(2)
	}
}

type generatedFile struct {
	Path    string
	Content []byte
}

func buildOutputs(doc *OpenRPCDoc, manviRoot, waylodeRoot string) ([]generatedFile, error) {
	goServer, err := GenerateGoServer(doc)
	if err != nil {
		return nil, fmt.Errorf("go server: %w", err)
	}
	goClient, err := GenerateGoClient(doc)
	if err != nil {
		return nil, fmt.Errorf("go client: %w", err)
	}
	rustSDK, err := GenerateRustSDK(doc)
	if err != nil {
		return nil, fmt.Errorf("rust sdk: %w", err)
	}
	vaniSDK, err := GenerateVaniSDK(doc)
	if err != nil {
		return nil, fmt.Errorf("vani sdk: %w", err)
	}
	legacySchema, err := GenerateLegacySummary(doc)
	if err != nil {
		return nil, fmt.Errorf("legacy summary: %w", err)
	}
	fixtures, err := GenerateWireFixtures(doc)
	if err != nil {
		return nil, fmt.Errorf("wire fixtures: %w", err)
	}

	files := []generatedFile{
		{Path: filepath.Join(manviRoot, "manvi", "serve", "idl_gen.go"), Content: goServer},
		{Path: filepath.Join(manviRoot, "manvi", "serve", "client", "sdk_gen.go"), Content: goClient},
		{Path: filepath.Join(manviRoot, "contracts", "gen", "rust", "lib.rs"), Content: rustSDK},
		{Path: filepath.Join(manviRoot, "contracts", "gen", "vani", "serve_sdk.ts"), Content: vaniSDK},
		{Path: filepath.Join(manviRoot, "contracts", "serve.ops.schema.json"), Content: legacySchema},
		{Path: filepath.Join(manviRoot, "contracts", "serve.conformance.ndjson"), Content: fixtures},
	}

	if strings.TrimSpace(waylodeRoot) != "" {
		idlRaw, err := os.ReadFile(filepath.Join(manviRoot, "contracts", "serve.openrpc.json"))
		if err != nil {
			return nil, fmt.Errorf("read canonical idl: %w", err)
		}
		files = append(files,
			generatedFile{Path: filepath.Join(waylodeRoot, "src-tauri", "crates", "manvi-serve-sdk", "src", "lib.rs"), Content: rustSDK},
			generatedFile{Path: filepath.Join(waylodeRoot, "contracts", "serve.openrpc.json"), Content: idlRaw},
			generatedFile{Path: filepath.Join(waylodeRoot, "contracts", "serve.ops.schema.json"), Content: legacySchema},
			generatedFile{Path: filepath.Join(waylodeRoot, "contracts", "serve.conformance.ndjson"), Content: fixtures},
		)
	}
	return files, nil
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: servegen <validate|generate|check|compat> [flags]")
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "servegen: "+format+"\n", args...)
	os.Exit(1)
}
