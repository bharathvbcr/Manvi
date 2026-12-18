package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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

	proxyBridgeEnvVar = "MANVI_PROXY_BRIDGE_BINARY"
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
// into a content-addressed cache directory.
func resolveContainerProxyBridgeBinary(ctx context.Context, targetArch string) (string, error) {
	arch, err := supportedLinuxBridgeArch(targetArch)
	if err != nil {
		return "", err
	}

	// 1. Explicit override via MANVI_PROXY_BRIDGE_BINARY.
	if override := strings.TrimSpace(os.Getenv(proxyBridgeEnvVar)); override != "" {
		clean, vErr := validateContainerBridgePath(override)
		if vErr != nil {
			return "", fmt.Errorf("sandbox: invalid %s: %w", proxyBridgeEnvVar, vErr)
		}
		if !isRegularFile(clean) {
			return "", fmt.Errorf("sandbox: %s points to %q which is not a readable regular file", proxyBridgeEnvVar, clean)
		}
		return clean, nil
	}

	// 2. Sibling binary next to the current executable.
	if exe, exeErr := os.Executable(); exeErr == nil {
		if realExe, rErr := filepath.EvalSymlinks(exe); rErr == nil {
			exe = realExe
		}
		exeDir := filepath.Dir(exe)
		candidates := []string{
			filepath.Join(exeDir, "manvi-proxy-bridge-linux-"+arch),
		}
		if runtime.GOOS == "linux" && arch == runtime.GOARCH {
			candidates = append(candidates, filepath.Join(exeDir, "manvi-proxy-bridge"))
		}
		for _, cand := range candidates {
			if isRegularFile(cand) {
				return cand, nil
			}
		}
	}

	// 3. Build on-demand from the local manvi module source tree with CGO_ENABLED=0.
	return buildStaticLinuxProxyBridge(ctx, arch)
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
	if renErr := os.Rename(tmpPath, targetPath); renErr != nil {
		if isRegularFile(targetPath) {
			return targetPath, nil
		}
		return "", fmt.Errorf("sandbox: install static proxy bridge: %w", renErr)
	}
	cleanupTmp = false
	return targetPath, nil
}
