package sandbox

import (
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

// A -trimpath build records a module-relative source path. Resolved against
// the working directory, a planted manvi tree there would become the source
// the proxy bridge is built from; the resolver must refuse it instead.
func TestManviModuleRootRefusesARelativeSourcePath(t *testing.T) {
	work := t.TempDir()
	rel := filepath.Join("github.com", "bharathvbcr", "Manvi", "manvi")
	planted := filepath.Join(work, rel)
	for _, f := range []string{"go.mod", filepath.Join("cmd", "manvi-proxy-bridge", "main.go")} {
		p := filepath.Join(planted, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("planted"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(work)

	root, err := manviModuleRootFrom(filepath.Join(rel, "sandbox", "container_bridge.go"))
	if err == nil {
		t.Fatalf("a relative source path resolved to %q, a tree in the working directory", root)
	}
	if !strings.Contains(err.Error(), proxyBridgeEnvVar) {
		t.Fatalf("the refusal should name %s as the way out: %v", proxyBridgeEnvVar, err)
	}

	// The same tree named by an absolute path is a real module root.
	root, err = manviModuleRootFrom(filepath.Join(planted, "sandbox", "container_bridge.go"))
	if err != nil || root != planted {
		t.Fatalf("absolute source path: root %q, err %v; want %q", root, err, planted)
	}
}

// writeFakeELF64 writes a minimal 64-bit little-endian ELF header with an
// optional PT_INTERP program header to test architecture and static-link checks.
func writeFakeELF64(t *testing.T, dir, name string, machine elf.Machine, dynamic bool) (string, string) {
	t.Helper()
	var buf []byte
	ehdr := elf.Header64{
		Ident: [elf.EI_NIDENT]byte{
			0x7f, 'E', 'L', 'F',
			byte(elf.ELFCLASS64),
			byte(elf.ELFDATA2LSB),
			byte(elf.EV_CURRENT),
		},
		Type:    uint16(elf.ET_EXEC),
		Machine: uint16(machine),
		Version: uint32(elf.EV_CURRENT),
		Ehsize:  64,
	}
	if dynamic {
		ehdr.Phoff = 64
		ehdr.Phentsize = 56
		ehdr.Phnum = 1
	}
	var hdrBuf [64]byte
	_, err := binary.Encode(hdrBuf[:], binary.LittleEndian, ehdr)
	if err != nil {
		t.Fatal(err)
	}
	buf = append(buf, hdrBuf[:]...)
	if dynamic {
		phdr := elf.Prog64{
			Type: uint32(elf.PT_INTERP),
		}
		var pBuf [56]byte
		if _, err := binary.Encode(pBuf[:], binary.LittleEndian, phdr); err != nil {
			t.Fatal(err)
		}
		buf = append(buf, pBuf[:]...)
	}
	p := filepath.Join(dir, name)
	if err := execfiletest.WriteFile(p, buf); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf)
	return p, hex.EncodeToString(sum[:])
}

func TestVerifyContainerProxyBridgeBinaryArchitectureAndStaticCheck(t *testing.T) {
	dir := t.TempDir()
	amd64Static, _ := writeFakeELF64(t, dir, "bridge-amd64", elf.EM_X86_64, false)
	arm64Static, _ := writeFakeELF64(t, dir, "bridge-arm64", elf.EM_AARCH64, false)
	amd64Dynamic, _ := writeFakeELF64(t, dir, "bridge-dynamic", elf.EM_X86_64, true)
	notELF := filepath.Join(dir, "not-elf")
	if err := execfiletest.WriteFile(notELF, []byte("#!/bin/sh\necho hi\n")); err != nil {
		t.Fatal(err)
	}

	if err := verifyContainerProxyBridgeBinary(amd64Static, "amd64"); err != nil {
		t.Fatalf("static amd64 ELF rejected: %v", err)
	}
	if err := verifyContainerProxyBridgeBinary(arm64Static, "arm64"); err != nil {
		t.Fatalf("static arm64 ELF rejected: %v", err)
	}
	if err := verifyContainerProxyBridgeBinary(arm64Static, "amd64"); err == nil || !strings.Contains(err.Error(), "architecture mismatch") {
		t.Fatalf("arm64 ELF accepted for amd64: %v", err)
	}
	if err := verifyContainerProxyBridgeBinary(amd64Dynamic, "amd64"); err == nil || !strings.Contains(err.Error(), "statically linked") {
		t.Fatalf("dynamic ELF accepted: %v", err)
	}
	if err := verifyContainerProxyBridgeBinary(notELF, "amd64"); err == nil || !strings.Contains(err.Error(), "not a valid Linux ELF") {
		t.Fatalf("non-ELF accepted: %v", err)
	}
}

func TestResolveContainerProxyBridgeBinaryDigestVerification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the proxy bridge is supported on Linux hosts only, so its path must be a POSIX path")
	}
	t.Run("MANVI_PROXY_BRIDGE_SHA256 matches and rejects mismatch", func(t *testing.T) {
		dir := t.TempDir()
		bin, digest := writeFakeELF64(t, dir, "manvi-proxy-bridge-linux-amd64", elf.EM_X86_64, false)
		t.Setenv(proxyBridgeEnvVar, bin)
		t.Setenv(proxyBridgeSHA256EnvVar, digest)

		got, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64")
		if err != nil || got != bin {
			t.Fatalf("matching digest failed: got=%q err=%v", got, err)
		}

		t.Setenv(proxyBridgeSHA256EnvVar, strings.Repeat("0", 64))
		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64"); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("mismatched env digest was not rejected: %v", err)
		}

		t.Setenv(proxyBridgeSHA256EnvVar, "not-a-digest")
		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64"); err == nil || !strings.Contains(err.Error(), proxyBridgeSHA256EnvVar) {
			t.Fatalf("malformed env digest was not rejected: %v", err)
		}
	})

	t.Run("sidecar .sha256 verifies and rejects mismatch", func(t *testing.T) {
		dir := t.TempDir()
		bin, digest := writeFakeELF64(t, dir, "manvi-proxy-bridge-v0.0.5-linux-amd64", elf.EM_X86_64, false)
		t.Setenv(proxyBridgeEnvVar, bin)
		t.Setenv(proxyBridgeSHA256EnvVar, "")

		sidecar := bin + ".sha256"
		if err := os.WriteFile(sidecar, []byte(digest+"  "+filepath.Base(bin)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64"); err != nil {
			t.Fatalf("matching sidecar .sha256 failed: %v", err)
		}

		if err := os.WriteFile(sidecar, []byte(strings.Repeat("a", 64)+"  "+filepath.Base(bin)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64"); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("mismatched sidecar .sha256 was not rejected: %v", err)
		}
	})

	t.Run("sidecar CycloneDX SBOM verifies and rejects mismatch", func(t *testing.T) {
		dir := t.TempDir()
		bin, digest := writeFakeELF64(t, dir, "manvi-proxy-bridge-v0.0.5-linux-arm64", elf.EM_AARCH64, false)
		t.Setenv(proxyBridgeEnvVar, bin)
		t.Setenv(proxyBridgeSHA256EnvVar, "")

		writeSBOM := func(hash string) {
			doc := map[string]any{
				"bomFormat": "CycloneDX",
				"metadata": map[string]any{
					"component": map[string]any{
						"hashes": []map[string]string{{"alg": "SHA-256", "content": hash}},
					},
				},
			}
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(bin+".sbom.cdx.json", raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeSBOM(digest)
		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "arm64"); err != nil {
			t.Fatalf("matching SBOM digest failed: %v", err)
		}
		writeSBOM(strings.Repeat("b", 64))
		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "arm64"); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("mismatched SBOM digest was not rejected: %v", err)
		}
	})

	t.Run("sibling SHA256SUMS verifies and rejects mismatch", func(t *testing.T) {
		dir := t.TempDir()
		bin, digest := writeFakeELF64(t, dir, "manvi-proxy-bridge-v0.0.5-linux-amd64", elf.EM_X86_64, false)
		t.Setenv(proxyBridgeEnvVar, bin)
		t.Setenv(proxyBridgeSHA256EnvVar, "")

		sumsPath := filepath.Join(dir, "SHA256SUMS")
		if err := os.WriteFile(sumsPath, []byte(digest+"  "+filepath.Base(bin)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64"); err != nil {
			t.Fatalf("matching SHA256SUMS failed: %v", err)
		}
		if err := os.WriteFile(sumsPath, []byte(strings.Repeat("c", 64)+"  "+filepath.Base(bin)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64"); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("mismatched SHA256SUMS was not rejected: %v", err)
		}
	})
}

func TestSiblingProxyBridgeCandidatesIncludesReleaseName(t *testing.T) {
	cands := siblingProxyBridgeCandidates("/opt/manvi/manvi-v0.0.5-linux-amd64", "amd64")
	found := false
	for _, c := range cands {
		if filepath.Base(c) == "manvi-proxy-bridge-v0.0.5-linux-amd64" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected versioned sibling manvi-proxy-bridge-v0.0.5-linux-amd64 in %v", cands)
	}
}

func TestResolveContainerProxyBridgeBinaryAliasAndPrecedence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the proxy bridge is supported on Linux hosts only, so its path must be a POSIX path")
	}
	t.Run("MANVI_PROXY_BRIDGE_BIN resolves and verifies ELF and SHA-256 when canonical is unset", func(t *testing.T) {
		dir := t.TempDir()
		bin, digest := writeFakeELF64(t, dir, "manvi-proxy-bridge-linux-amd64", elf.EM_X86_64, false)
		t.Setenv(proxyBridgeEnvVar, "")
		t.Setenv(proxyBridgeAliasEnvVar, bin)
		t.Setenv(proxyBridgeSHA256EnvVar, digest)

		got, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64")
		if err != nil || got != bin {
			t.Fatalf("alias resolution failed: got=%q err=%v", got, err)
		}

		t.Setenv(proxyBridgeSHA256EnvVar, strings.Repeat("0", 64))
		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64"); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("mismatched digest via alias was not rejected: %v", err)
		}
	})

	t.Run("both variables may name the same file, never two", func(t *testing.T) {
		dir := t.TempDir()
		canonical, _ := writeFakeELF64(t, dir, "bridge-canonical", elf.EM_X86_64, false)
		alias, _ := writeFakeELF64(t, dir, "bridge-alias", elf.EM_X86_64, false)
		t.Setenv(proxyBridgeEnvVar, canonical)
		t.Setenv(proxyBridgeAliasEnvVar, alias)
		t.Setenv(proxyBridgeSHA256EnvVar, "")

		_, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64")
		if err == nil || !strings.Contains(err.Error(), canonical) || !strings.Contains(err.Error(), alias) ||
			!strings.Contains(err.Error(), proxyBridgeEnvVar+" ") || !strings.Contains(err.Error(), proxyBridgeAliasEnvVar+" ") {
			t.Fatalf("two different files: err=%v, want a refusal naming both variables and both paths", err)
		}

		t.Setenv(proxyBridgeAliasEnvVar, dir+"/./bridge-canonical")
		got, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64")
		if err != nil || got != canonical {
			t.Fatalf("the same file twice: got=%q err=%v", got, err)
		}
	})

	t.Run("invalid MANVI_PROXY_BRIDGE_BINARY fails closed even when MANVI_PROXY_BRIDGE_BIN is valid", func(t *testing.T) {
		dir := t.TempDir()
		validAlias, _ := writeFakeELF64(t, dir, "bridge-alias", elf.EM_X86_64, false)
		t.Setenv(proxyBridgeEnvVar, filepath.Join(dir, "missing-bridge"))
		t.Setenv(proxyBridgeAliasEnvVar, validAlias)
		t.Setenv(proxyBridgeSHA256EnvVar, "")

		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64"); err == nil || !strings.Contains(err.Error(), proxyBridgeEnvVar) {
			t.Fatalf("invalid canonical override must fail closed without falling back to alias: %v", err)
		}

		t.Setenv(proxyBridgeEnvVar, "relative/bridge")
		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64"); err == nil || !strings.Contains(err.Error(), proxyBridgeEnvVar) {
			t.Fatalf("relative canonical override must fail closed: %v", err)
		}
	})

	t.Run("invalid MANVI_PROXY_BRIDGE_BIN fails closed even when WAYLODE_BIN_DIR has a valid binary", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeELF64(t, dir, "manvi-proxy-bridge-linux-amd64", elf.EM_X86_64, false)
		t.Setenv(proxyBridgeEnvVar, "")
		t.Setenv(proxyBridgeAliasEnvVar, filepath.Join(dir, "missing-alias"))
		t.Setenv(waylodeBinDirEnvVar, dir)
		t.Setenv(proxyBridgeSHA256EnvVar, "")

		if _, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64"); err == nil || !strings.Contains(err.Error(), proxyBridgeAliasEnvVar) {
			t.Fatalf("invalid alias override must fail closed: %v", err)
		}
	})
}

func TestResolveContainerProxyBridgeBinaryWaylodeBinDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the proxy bridge is supported on Linux hosts only, so its path must be a POSIX path")
	}
	t.Run("absolute WAYLODE_BIN_DIR resolves and verifies bridge binary", func(t *testing.T) {
		dir := t.TempDir()
		bin, digest := writeFakeELF64(t, dir, "manvi-proxy-bridge-linux-amd64", elf.EM_X86_64, false)
		t.Setenv(proxyBridgeEnvVar, "")
		t.Setenv(proxyBridgeAliasEnvVar, "")
		t.Setenv(waylodeBinDirEnvVar, dir)
		t.Setenv(proxyBridgeSHA256EnvVar, digest)

		got, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64")
		if err != nil || got != bin {
			t.Fatalf("absolute WAYLODE_BIN_DIR failed: got=%q err=%v", got, err)
		}
	})

	t.Run("relative WAYLODE_BIN_DIR is ignored", func(t *testing.T) {
		work := t.TempDir()
		relDir := filepath.Join(work, "rel-bin")
		if err := os.MkdirAll(relDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFakeELF64(t, relDir, "manvi-proxy-bridge-linux-amd64", elf.EM_X86_64, false)
		t.Chdir(work)
		t.Setenv(proxyBridgeEnvVar, "")
		t.Setenv(proxyBridgeAliasEnvVar, "")
		t.Setenv(waylodeBinDirEnvVar, "./rel-bin")

		if cands := waylodeBinDirProxyBridgeCandidates("amd64"); len(cands) != 0 {
			t.Fatalf("relative WAYLODE_BIN_DIR must produce no candidates, got %v", cands)
		}
	})
}

// The agent can write its workspace, so a variable that points in there would
// let it choose the program that carries its own traffic out of the sandbox.
func TestResolveContainerProxyBridgeBinaryRefusesTheWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the proxy bridge is supported on Linux hosts only, so its path must be a POSIX path")
	}
	workspace, outside := t.TempDir(), t.TempDir()
	const name = "manvi-proxy-bridge-linux-amd64"
	inside, digest := writeFakeELF64(t, workspace, name, elf.EM_X86_64, false)
	good, _ := writeFakeELF64(t, outside, name, elf.EM_X86_64, false)
	link := filepath.Join(outside, "link")
	if err := os.Symlink(inside, link); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(outside, "linkdir")
	if err := os.Symlink(workspace, linkDir); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, env, value string }{
		{"canonical", proxyBridgeEnvVar, inside},
		{"alias", proxyBridgeAliasEnvVar, inside},
		{"suite directory", waylodeBinDirEnvVar, workspace},
		{"link into the workspace", proxyBridgeAliasEnvVar, link},
		{"suite directory linked into the workspace", waylodeBinDirEnvVar, linkDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, env := range []string{proxyBridgeEnvVar, proxyBridgeAliasEnvVar, waylodeBinDirEnvVar} {
				t.Setenv(env, "")
			}
			t.Setenv(tc.env, tc.value)
			t.Setenv(proxyBridgeSHA256EnvVar, digest)
			got, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64", "", workspace)
			if err == nil || !strings.Contains(err.Error(), tc.env) || !strings.Contains(err.Error(), workspace) {
				t.Errorf("got=%q err=%v, want a refusal naming %s and the workspace", got, err, tc.env)
			}
		})
	}
	t.Setenv(proxyBridgeSHA256EnvVar, "")
	t.Setenv(waylodeBinDirEnvVar, "")
	t.Setenv(proxyBridgeAliasEnvVar, "")
	t.Setenv(proxyBridgeEnvVar, good)
	if got, err := resolveContainerProxyBridgeBinary(context.Background(), "amd64", workspace); err != nil || got != good {
		t.Errorf("outside the workspace: got=%q err=%v", got, err)
	}
}
