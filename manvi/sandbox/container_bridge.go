package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

const (
	// Fixed in-container mount paths for the per-session EgressProxy Unix socket
	// and the read-only statically linked Linux loopback forwarder binary.
	containerProxySocketPath = "/run/manvi-proxy/p.sock"
	containerProxyBridgePath = "/run/manvi-proxy/bridge"

	proxyBridgeEnvVar       = "MANVI_PROXY_BRIDGE_BINARY"
	proxyBridgeAliasEnvVar  = "MANVI_PROXY_BRIDGE_BIN"
	proxyBridgeSHA256EnvVar = "MANVI_PROXY_BRIDGE_SHA256"
	waylodeBinDirEnvVar     = "WAYLODE_BIN_DIR"

	maxBridgeChecksumFileBytes = 1024 * 1024
)

// containerProxyBridgeResolver locates or builds the static Linux loopback
// forwarder binary for targetArch (e.g. "amd64" or "arm64"). Replaced only in tests.
var containerProxyBridgeResolver = resolveContainerProxyBridgeBinary

// supportsNativeContainerProxyBridge reports whether (goos, kind) can bind-mount
// a host Unix domain socket directly into a `--network=none` container without
// crossing a VM boundary.
func supportsNativeContainerProxyBridge(goos string, kind ContainerRuntimeKind) bool {
	if goos != "linux" {
		return false
	}
	return kind == RuntimeDocker || kind == RuntimePodman
}

func unsupportedContainerAllowlistError(goos string, kind ContainerRuntimeKind) error {
	return fmt.Errorf(
		"sandbox: container allowlist egress is only supported on native Linux docker/podman (got os=%s, runtime=%s); "+
			"VM-backed runtimes on macOS/Windows cannot bind-mount host Unix sockets into a --network=none container. "+
			"Use Tier 1 `--posture contained --egress allowlist` (Seatbelt on macOS), `--egress deny_all`, or explicit `--egress open`",
		goos, kind,
	)
}

func validateContainerBridgePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("sandbox: container proxy bridge binary path must not be empty")
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", errors.New("sandbox: container proxy bridge binary path contains NUL byte")
	}
	clean := path.Clean(trimmed)
	if !path.IsAbs(clean) {
		return "", fmt.Errorf("sandbox: container proxy bridge binary path %q must be absolute", raw)
	}
	return clean, nil
}

func supportedLinuxBridgeArch(arch string) (string, error) {
	switch strings.TrimSpace(arch) {
	case "amd64", "arm64":
		return strings.TrimSpace(arch), nil
	default:
		return "", fmt.Errorf("sandbox: unsupported Linux container proxy bridge architecture %q (expected amd64 or arm64)", arch)
	}
}

func isRegularFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

// resolveContainerProxyBridgeBinary locates a prebuilt static Linux
// manvi-proxy-bridge helper binary or compiles one on-demand with CGO_ENABLED=0
// into a content-addressed cache directory. Every resolved binary is verified
// to be a statically linked Linux ELF matching targetArch and, when a digest is
// configured via MANVI_PROXY_BRIDGE_SHA256 or a sibling checksum/SBOM file, to
// match its SHA-256 digest.
//
// A path taken from the environment is refused when it leads into one of
// agentRoots, the directories the agent can write: what lies there is the
// agent's choice, not the operator's.
func resolveContainerProxyBridgeBinary(ctx context.Context, targetArch string, agentRoots ...string) (string, error) {
	arch, err := supportedLinuxBridgeArch(targetArch)
	if err != nil {
		return "", err
	}

	// 1. Explicit override via MANVI_PROXY_BRIDGE_BINARY (canonical) or
	// MANVI_PROXY_BRIDGE_BIN (compatibility alias). An invalid path fails closed
	// without falling through. Two different paths are refused: Waylode's doctor
	// has read them in the other order, and would have approved the file that is
	// not used.
	overrideEnv := proxyBridgeEnvVar
	override := strings.TrimSpace(os.Getenv(proxyBridgeEnvVar))
	alias := strings.TrimSpace(os.Getenv(proxyBridgeAliasEnvVar))
	switch {
	case override == "":
		overrideEnv, override = proxyBridgeAliasEnvVar, alias
	case alias != "" && path.Clean(alias) != path.Clean(override):
		return "", fmt.Errorf("sandbox: %s (%s) and %s (%s) name different files; unset one of them", proxyBridgeEnvVar, override, proxyBridgeAliasEnvVar, alias)
	}
	if override != "" {
		clean, vErr := validateContainerBridgePath(override)
		if vErr != nil {
			return "", fmt.Errorf("sandbox: invalid %s: %w", overrideEnv, vErr)
		}
		if err := refuseBridgeInAgentRoots(overrideEnv, clean, agentRoots); err != nil {
			return "", err
		}
		if !isRegularFile(clean) {
			return "", fmt.Errorf("sandbox: %s points to %q which is not a readable regular file", overrideEnv, clean)
		}
		if err := verifyContainerProxyBridgeBinary(clean, arch); err != nil {
			return "", err
		}
		return clean, nil
	}

	// 2. Sibling binary next to the current executable.
	if exe, exeErr := os.Executable(); exeErr == nil {
		if realExe, rErr := filepath.EvalSymlinks(exe); rErr == nil {
			exe = realExe
		}
		for _, cand := range siblingProxyBridgeCandidates(exe, arch) {
			if isRegularFile(cand) {
				if err := verifyContainerProxyBridgeBinary(cand, arch); err != nil {
					return "", err
				}
				return cand, nil
			}
		}
	}

	// 3. Relocated suite directory via validated absolute WAYLODE_BIN_DIR.
	for _, cand := range waylodeBinDirProxyBridgeCandidates(arch) {
		if isRegularFile(cand) {
			if err := refuseBridgeInAgentRoots(waylodeBinDirEnvVar, cand, agentRoots); err != nil {
				return "", err
			}
			if err := verifyContainerProxyBridgeBinary(cand, arch); err != nil {
				return "", err
			}
			return cand, nil
		}
	}

	// 4. Build on-demand from the local manvi module source tree with CGO_ENABLED=0.
	return buildStaticLinuxProxyBridge(ctx, arch)
}

func refuseBridgeInAgentRoots(envVar, bridge string, agentRoots []string) error {
	for _, root := range agentRoots {
		if isPathWithin(bridge, root) {
			return fmt.Errorf("sandbox: %s leads to %q, inside %q, which the agent can write; use a proxy bridge outside the workspace", envVar, bridge, root)
		}
	}
	return nil
}

// containerAgentRoots are the directories of spec the agent can write, and the
// repository they belong to.
func containerAgentRoots(spec ContainerSpec) []string {
	return append([]string{spec.WorktreeRoot, spec.GitRepoRoot}, spec.WritableRoots...)
}

func waylodeBinDirProxyBridgeCandidates(arch string) []string {
	raw := strings.TrimSpace(os.Getenv(waylodeBinDirEnvVar))
	if raw == "" {
		return nil
	}
	clean, err := validateContainerBridgePath(raw)
	if err != nil {
		return nil
	}
	candidates := []string{
		filepath.Join(clean, "manvi-proxy-bridge-linux-"+arch),
	}
	if runtime.GOOS == "linux" && arch == runtime.GOARCH {
		candidates = append(candidates, filepath.Join(clean, "manvi-proxy-bridge"))
	}
	return candidates
}

func siblingProxyBridgeCandidates(exePath, arch string) []string {
	exeDir := filepath.Dir(exePath)
	exeBase := filepath.Base(exePath)
	candidates := []string{
		filepath.Join(exeDir, "manvi-proxy-bridge-linux-"+arch),
	}
	// Release tarballs/downloads name binaries manvi-<tag>-linux-<arch> beside
	// manvi-proxy-bridge-<tag>-linux-<arch>.
	if strings.HasPrefix(exeBase, "manvi-") && strings.HasSuffix(exeBase, "-linux-"+arch) {
		versioned := "manvi-proxy-bridge-" + strings.TrimPrefix(exeBase, "manvi-")
		candidates = append(candidates, filepath.Join(exeDir, versioned))
	}
	if runtime.GOOS == "linux" && arch == runtime.GOARCH {
		candidates = append(candidates, filepath.Join(exeDir, "manvi-proxy-bridge"))
	}
	return candidates
}

// verifyContainerProxyBridgeBinary checks that binaryPath is a statically
// linked 64-bit Linux ELF matching targetArch, and verifies its SHA-256 digest
// against MANVI_PROXY_BRIDGE_SHA256 and any sibling .sha256, .sbom.cdx.json, or
// SHA256SUMS metadata.
func verifyContainerProxyBridgeBinary(binaryPath, targetArch string) error {
	if err := verifyStaticLinuxELF(binaryPath, targetArch); err != nil {
		return err
	}
	actual, err := sha256FileHex(binaryPath)
	if err != nil {
		return fmt.Errorf("sandbox: hash proxy bridge %q: %w", binaryPath, err)
	}
	if envWant := strings.TrimSpace(os.Getenv(proxyBridgeSHA256EnvVar)); envWant != "" {
		want, err := normalizeSHA256Hex(envWant)
		if err != nil {
			return fmt.Errorf("sandbox: invalid %s: %w", proxyBridgeSHA256EnvVar, err)
		}
		if subtle.ConstantTimeCompare([]byte(actual), []byte(want)) != 1 {
			return fmt.Errorf("sandbox: proxy bridge %q SHA-256 mismatch (got %s, want %s from %s)", binaryPath, actual, want, proxyBridgeSHA256EnvVar)
		}
	}
	if err := verifySidecarSHA256File(binaryPath, actual); err != nil {
		return err
	}
	if err := verifySidecarCycloneDXSBOM(binaryPath, actual); err != nil {
		return err
	}
	if err := verifySiblingSHA256Sums(binaryPath, actual); err != nil {
		return err
	}
	return nil
}

func verifyStaticLinuxELF(binaryPath, targetArch string) error {
	var wantMachine elf.Machine
	switch targetArch {
	case "amd64":
		wantMachine = elf.EM_X86_64
	case "arm64":
		wantMachine = elf.EM_AARCH64
	default:
		return fmt.Errorf("sandbox: unsupported Linux container proxy bridge architecture %q", targetArch)
	}
	// #nosec G304 -- caller validated binaryPath as an absolute regular file.
	f, err := os.Open(binaryPath)
	if err != nil {
		return fmt.Errorf("sandbox: open proxy bridge %q: %w", binaryPath, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("sandbox: proxy bridge %q is not a regular file", binaryPath)
	}
	ef, err := elf.NewFile(f)
	if err != nil {
		return fmt.Errorf("sandbox: proxy bridge %q is not a valid Linux ELF binary: %w", binaryPath, err)
	}
	defer func() { _ = ef.Close() }()
	if ef.Class != elf.ELFCLASS64 || ef.Machine != wantMachine {
		return fmt.Errorf("sandbox: proxy bridge %q architecture mismatch (got %s/%s, want linux/%s)", binaryPath, ef.Class, ef.Machine, targetArch)
	}
	for _, prog := range ef.Progs {
		if prog.Type == elf.PT_INTERP {
			return fmt.Errorf("sandbox: proxy bridge %q must be statically linked (found dynamic interpreter header)", binaryPath)
		}
	}
	return nil
}

func sha256FileHex(filePath string) (string, error) {
	// #nosec G304 -- caller validated filePath as an absolute regular file.
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func normalizeSHA256Hex(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 64 {
		return "", fmt.Errorf("expected 64-char hex SHA-256 digest, got %d chars", len(s))
	}
	if _, err := hex.DecodeString(s); err != nil {
		return "", fmt.Errorf("malformed hex SHA-256 digest: %w", err)
	}
	return s, nil
}

func readBoundedFile(filePath string, limit int64) ([]byte, error) {
	// #nosec G304 -- reads sibling checksum/SBOM metadata beside the validated bridge binary.
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file %q exceeds %d byte limit", filePath, limit)
	}
	return data, nil
}

func verifySidecarSHA256File(binaryPath, actual string) error {
	sidecar := binaryPath + ".sha256"
	if !isRegularFile(sidecar) {
		return nil
	}
	raw, err := readBoundedFile(sidecar, maxBridgeChecksumFileBytes)
	if err != nil {
		return fmt.Errorf("sandbox: read proxy bridge checksum %q: %w", sidecar, err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return fmt.Errorf("sandbox: empty proxy bridge checksum file %q", sidecar)
	}
	want, err := normalizeSHA256Hex(fields[0])
	if err != nil {
		return fmt.Errorf("sandbox: invalid proxy bridge checksum file %q: %w", sidecar, err)
	}
	if subtle.ConstantTimeCompare([]byte(actual), []byte(want)) != 1 {
		return fmt.Errorf("sandbox: proxy bridge %q SHA-256 mismatch against %q (got %s, want %s)", binaryPath, sidecar, actual, want)
	}
	return nil
}

func verifySidecarCycloneDXSBOM(binaryPath, actual string) error {
	sbomPath := binaryPath + ".sbom.cdx.json"
	if !isRegularFile(sbomPath) {
		return nil
	}
	raw, err := readBoundedFile(sbomPath, maxBridgeChecksumFileBytes)
	if err != nil {
		return fmt.Errorf("sandbox: read proxy bridge SBOM %q: %w", sbomPath, err)
	}
	var doc struct {
		BOMFormat string `json:"bomFormat"`
		Metadata  struct {
			Component struct {
				Hashes []struct {
					Alg     string `json:"alg"`
					Content string `json:"content"`
				} `json:"hashes"`
			} `json:"component"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("sandbox: parse proxy bridge SBOM %q: %w", sbomPath, err)
	}
	if doc.BOMFormat != "CycloneDX" {
		return fmt.Errorf("sandbox: proxy bridge SBOM %q is not CycloneDX", sbomPath)
	}
	for _, h := range doc.Metadata.Component.Hashes {
		if !strings.EqualFold(strings.TrimSpace(h.Alg), "SHA-256") {
			continue
		}
		want, err := normalizeSHA256Hex(h.Content)
		if err != nil {
			return fmt.Errorf("sandbox: invalid SHA-256 in proxy bridge SBOM %q: %w", sbomPath, err)
		}
		if subtle.ConstantTimeCompare([]byte(actual), []byte(want)) != 1 {
			return fmt.Errorf("sandbox: proxy bridge %q SHA-256 mismatch against %q (got %s, want %s)", binaryPath, sbomPath, actual, want)
		}
		return nil
	}
	return fmt.Errorf("sandbox: proxy bridge SBOM %q has no SHA-256 digest", sbomPath)
}

func verifySiblingSHA256Sums(binaryPath, actual string) error {
	sumsPath := filepath.Join(filepath.Dir(binaryPath), "SHA256SUMS")
	if !isRegularFile(sumsPath) {
		return nil
	}
	raw, err := readBoundedFile(sumsPath, maxBridgeChecksumFileBytes)
	if err != nil {
		return fmt.Errorf("sandbox: read %q: %w", sumsPath, err)
	}
	base := filepath.Base(binaryPath)
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name != base {
			continue
		}
		want, err := normalizeSHA256Hex(fields[0])
		if err != nil {
			return fmt.Errorf("sandbox: invalid SHA256SUMS entry for %q: %w", base, err)
		}
		if subtle.ConstantTimeCompare([]byte(actual), []byte(want)) != 1 {
			return fmt.Errorf("sandbox: proxy bridge %q SHA-256 mismatch against %q (got %s, want %s)", binaryPath, sumsPath, actual, want)
		}
		return nil
	}
	return nil
}

func locateManviModuleRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("sandbox: cannot determine source location for manvi-proxy-bridge")
	}
	return manviModuleRootFrom(file)
}

// manviModuleRootFrom is the manvi module root above sourceFile, the path the
// compiler recorded for this file. A -trimpath build records a module-relative
// path ("github.com/.../sandbox/container_bridge.go"); read against the working
// directory, which an agent can write, that would build the bridge from
// whatever source sits there, so only an absolute path is trusted.
func manviModuleRootFrom(sourceFile string) (string, error) {
	if !filepath.IsAbs(sourceFile) {
		return "", fmt.Errorf("sandbox: this build records no absolute source location (%q); install manvi-proxy-bridge beside manvi or set %s", sourceFile, proxyBridgeEnvVar)
	}
	modRoot := filepath.Dir(filepath.Dir(sourceFile))
	if !isRegularFile(filepath.Join(modRoot, "go.mod")) ||
		!isRegularFile(filepath.Join(modRoot, "cmd", "manvi-proxy-bridge", "main.go")) {
		return "", fmt.Errorf("sandbox: manvi-proxy-bridge source not found under %q; install manvi-proxy-bridge beside manvi or set %s", modRoot, proxyBridgeEnvVar)
	}
	return modRoot, nil
}

func proxyBridgeSourceFingerprint(modRoot string) (string, error) {
	h := sha256.New()
	files := []string{
		filepath.Join(modRoot, "cmd", "manvi-proxy-bridge", "main.go"),
		filepath.Join(modRoot, "sandbox", "netns_bridge.go"),
		// The bridge builds its child's environment with childenv, whose
		// withheld names come from credentials.
		filepath.Join(modRoot, "childenv", "childenv.go"),
		filepath.Join(modRoot, "credentials", "credentials.go"),
	}
	for _, f := range files {
		// #nosec G304 -- fixed source files inside the verified manvi module root.
		data, err := os.ReadFile(f)
		if err != nil {
			return "", fmt.Errorf("sandbox: read bridge source %s: %w", f, err)
		}
		_, _ = h.Write([]byte(filepath.Base(f)))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:8]), nil
}

func buildStaticLinuxProxyBridge(ctx context.Context, arch string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	modRoot, err := locateManviModuleRoot()
	if err != nil {
		return "", err
	}
	fp, err := proxyBridgeSourceFingerprint(modRoot)
	if err != nil {
		return "", err
	}

	cacheBase, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(cacheBase) == "" {
		cacheBase = os.TempDir()
	}
	cacheDir := filepath.Join(cacheBase, "manvi", "proxy-bridge")
	if mkErr := os.MkdirAll(cacheDir, 0o750); mkErr != nil {
		return "", fmt.Errorf("sandbox: create proxy bridge cache dir: %w", mkErr)
	}

	targetPath := filepath.Join(cacheDir, fmt.Sprintf("manvi-proxy-bridge-linux-%s-%s", arch, fp))
	if isRegularFile(targetPath) {
		if err := verifyContainerProxyBridgeBinary(targetPath, arch); err != nil {
			return "", err
		}
		return targetPath, nil
	}

	goBin, err := exec.LookPath("go")
	if err != nil {
		return "", fmt.Errorf("sandbox: static Linux manvi-proxy-bridge binary not found and 'go' is unavailable to build it (%w); install manvi-proxy-bridge beside manvi or set %s", err, proxyBridgeEnvVar)
	}

	tmpFile, err := os.CreateTemp(cacheDir, fmt.Sprintf("bridge-%s-*.tmp", arch))
	if err != nil {
		return "", fmt.Errorf("sandbox: create temp file for proxy bridge build: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	buildArgs := []string{
		"build",
		"-trimpath",
		"-ldflags", "-s -w",
		"-o", tmpPath,
		"./cmd/manvi-proxy-bridge",
	}
	// #nosec G204 -- invokes go build with fixed arguments and validated GOARCH.
	cmd := exec.CommandContext(ctx, goBin, buildArgs...)
	cmd.Dir = modRoot
	cmd.Env = append(childenv.Inherit(), // the build needs no provider credential
		"CGO_ENABLED=0",
		"GOOS=linux",
		"GOARCH="+arch,
	)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if runErr := cmd.Run(); runErr != nil {
		detail := strings.TrimSpace(errBuf.String())
		if detail == "" {
			detail = runErr.Error()
		}
		return "", fmt.Errorf("sandbox: build static linux/%s proxy bridge: %s", arch, detail)
	}

	// #nosec G302 -- read-only bind-mounted helper binary must be executable by non-root container UIDs.
	if chErr := os.Chmod(tmpPath, 0o755); chErr != nil {
		return "", fmt.Errorf("sandbox: chmod static proxy bridge: %w", chErr)
	}
	if err := verifyStaticLinuxELF(tmpPath, arch); err != nil {
		return "", err
	}
	digest, err := sha256FileHex(tmpPath)
	if err != nil {
		return "", fmt.Errorf("sandbox: hash built static proxy bridge: %w", err)
	}
	if renErr := os.Rename(tmpPath, targetPath); renErr != nil {
		if isRegularFile(targetPath) {
			if err := verifyContainerProxyBridgeBinary(targetPath, arch); err != nil {
				return "", err
			}
			return targetPath, nil
		}
		return "", fmt.Errorf("sandbox: install static proxy bridge: %w", renErr)
	}
	cleanupTmp = false
	_ = os.WriteFile(targetPath+".sha256", []byte(digest+"  "+filepath.Base(targetPath)+"\n"), 0o600)
	if err := verifyContainerProxyBridgeBinary(targetPath, arch); err != nil {
		return "", err
	}
	return targetPath, nil
}
