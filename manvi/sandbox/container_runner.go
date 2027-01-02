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
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	// Default resource ceilings matching Waylode's Tier 2 container invariants.
	defaultContainerMemoryMiB = 2048
	defaultContainerCPUs      = 2.0
	defaultContainerPidsLimit = 512

	probeCommandTimeout = 5 * time.Second
)

// ErrNoContainerRuntime is returned when PostureContainer is requested and no
// supported local OCI container runtime is installed or reachable.
var ErrNoContainerRuntime = errors.New("sandbox: no supported OCI container runtime is available")

var ephemeralEnvFileSeq atomic.Uint64

// outerContainerMarkers are the files an OCI runtime writes at the root of a
// container's filesystem. They are absolute paths at /, so no file a checked-out
// workspace contains can be one of them (a workspace rooted at / is not a
// workspace).
var outerContainerMarkers = []string{"/.dockerenv", "/run/.containerenv"}

// Linux initial (host) namespace inode numbers from include/linux/proc_ns.h.
// A process running inside a container's private PID or cgroup namespace sees
// a different inode from /proc/self/ns/{pid,cgroup}.
const (
	linuxInitPIDNSInode    = "pid:[4026531836]"    // PROC_PID_INIT_INO (0xEFFFFFFC)
	linuxInitCgroupNSInode = "cgroup:[4026531835]" // PROC_CGROUP_INIT_INO (0xEFFFFFFB)
)

// rootContainerMarkerFilePresent reports whether an OCI runtime marker file
// exists as a regular file (not a symlink or directory) at the filesystem root.
func rootContainerMarkerFilePresent() bool {
	for _, marker := range outerContainerMarkers {
		if info, err := os.Lstat(marker); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// cgroupContentIndicatesContainer parses Linux /proc/1/cgroup or
// /proc/self/cgroup content (handling both cgroup v1 `<id>:<controllers>:<path>`
// and cgroup v2 `0::<path>` layouts) and reports whether any cgroup path names
// a container runtime slice or hierarchy.
func cgroupContentIndicatesContainer(content string) bool {
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		cgPath := strings.TrimSpace(parts[2])
		if cgPath == "" || cgPath == "/" || cgPath == "/init.scope" {
			continue
		}
		for seg := range strings.SplitSeq(cgPath, "/") {
			seg = strings.ToLower(strings.TrimSpace(seg))
			if seg == "" {
				continue
			}
			switch seg {
			case "docker", "podman", "libpod", "kubepods", "kubepods.slice", "containerd", "crio", "lxc", "buildkit":
				return true
			}
			for _, prefix := range []string{
				"docker-",
				"podman-",
				"libpod-",
				"kubepods-",
				"crio-",
				"cri-containerd-",
				"containerd-",
				"lxc.",
				"lxc-",
			} {
				if strings.HasPrefix(seg, prefix) {
					return true
				}
			}
		}
	}
	return false
}

// parseNamespaceTargetIsNonInit reports whether a /proc/self/ns/<kind> readlink
// target is well-formed (prefix + "<ino>]") and differs from the host's initial
// namespace inode.
func parseNamespaceTargetIsNonInit(target, prefix, initTarget string) bool {
	target = strings.TrimSpace(target)
	if target == "" || !strings.HasPrefix(target, prefix) || !strings.HasSuffix(target, "]") {
		return false
	}
	return target != initTarget
}

// checkOuterContainerBoundary verifies that a root container marker exists and,
// on Linux, corroborates it with container cgroup (v1 or v2) or non-init
// PID/cgroup namespace evidence so stale or planted marker files on a bare host
// cannot bypass sandboxing. On non-Linux (e.g. macOS Apple microVM) where
// /proc/1/cgroup does not exist, the root marker check is sufficient.
func checkOuterContainerBoundary(
	goos string,
	markerPresent func() bool,
	readFile func(string) ([]byte, error),
	readlink func(string) (string, error),
) bool {
	if !markerPresent() {
		return false
	}
	if goos != "linux" {
		return true
	}
	for _, cgFile := range []string{"/proc/1/cgroup", "/proc/self/cgroup"} {
		if data, err := readFile(cgFile); err == nil && cgroupContentIndicatesContainer(string(data)) {
			return true
		}
	}
	if target, err := readlink("/proc/self/ns/pid"); err == nil &&
		parseNamespaceTargetIsNonInit(target, "pid:[", linuxInitPIDNSInode) {
		return true
	}
	if target, err := readlink("/proc/self/ns/cgroup"); err == nil &&
		parseNamespaceTargetIsNonInit(target, "cgroup:[", linuxInitCgroupNSInode) {
		return true
	}
	return false
}

func defaultOuterContainerMarkerPresent() bool {
	return checkOuterContainerBoundary(runtime.GOOS, rootContainerMarkerFilePresent, os.ReadFile, os.Readlink)
}

// outerContainerMarkerPresent reports whether this process is inside a verified
// outer container boundary (root marker file, corroborated on Linux by cgroup
// or PID/cgroup namespace evidence). Replaced only in tests.
var outerContainerMarkerPresent = defaultOuterContainerMarkerPresent

// StubOuterContainerMarkerForTest overrides outerContainerMarkerPresent for the
// duration of a test and registers automatic restoration via t.Cleanup. It
// panics if called outside `go test`.
func StubOuterContainerMarkerForTest(t testing.TB, present bool) (restore func()) {
	t.Helper()
	if !testing.Testing() {
		panic("sandbox: StubOuterContainerMarkerForTest called outside go test")
	}
	saved := outerContainerMarkerPresent
	outerContainerMarkerPresent = func() bool { return present }
	var once sync.Once
	restore = func() { once.Do(func() { outerContainerMarkerPresent = saved }) }
	t.Cleanup(restore)
	return restore
}

// DetectOuterContainer reports whether this process is already running inside a
// verified outer container boundary. A caller that gets true skips its own
// wrapper, so the answer must not be one the process environment or the
// workspace can produce on its own: it is true only when a runtime-written
// marker exists at the filesystem root (and on Linux is corroborated by cgroup
// or PID/cgroup namespace evidence). The WAYLODE_* variables then say which
// kind of boundary it is; by themselves they establish nothing.
func DetectOuterContainer() (SandboxOwner, bool) {
	if !outerContainerMarkerPresent() {
		return OwnerNone, false
	}
	switch SandboxOwner(strings.TrimSpace(os.Getenv("WAYLODE_SANDBOX_OWNER"))) {
	case OwnerOCIContainer:
		return OwnerOCIContainer, true
	case OwnerAppleMicroVM:
		return OwnerAppleMicroVM, true
	case OwnerRemoteContainer:
		return OwnerRemoteContainer, true
	}
	if strings.TrimSpace(os.Getenv("WAYLODE_ISOLATION_POSTURE")) == string(PostureContainer) {
		switch ContainerRuntimeKind(strings.TrimSpace(os.Getenv("WAYLODE_CONTAINER_RUNTIME"))) {
		case RuntimeAppleContainer:
			return OwnerAppleMicroVM, true
		case RuntimeRemoteSSH:
			return OwnerRemoteContainer, true
		}
		return OwnerOCIContainer, true
	}
	return OwnerOCIContainer, true
}

// imageDigestPinned reports whether image names its content by a sha256 digest
// (NAME@sha256:<64 hex>), so pulling it cannot fetch something else.
func imageDigestPinned(image string) bool {
	_, digest, ok := strings.Cut(image, "@sha256:")
	if !ok || len(digest) != 64 {
		return false
	}
	for _, r := range digest {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// pullNeverSupported reports whether kind's CLI is docker- or podman-compatible
// and accepts `run --pull=never`.
func pullNeverSupported(kind ContainerRuntimeKind) bool {
	switch kind {
	case RuntimeDocker, RuntimeColima, RuntimeOrbstack, RuntimeRancher, RuntimePodman:
		return true
	}
	return false
}

// errNoContainerImage refuses a container launch that names no image: no
// default image is ever pulled on the caller's behalf.
var errNoContainerImage = errors.New("sandbox: container isolation requires an explicit image, " +
	"digest-pinned (NAME@sha256:...) or already present locally; no default image is pulled")

func isolationPostureRank(p IsolationPosture) int {
	switch p {
	case PostureNative:
		return 1
	case PostureContained:
		return 2
	case PostureContainer:
		return 3
	default:
		return 0
	}
}

// CurrentIsolationPosture returns the active containment posture of the current
// process so monotonic containment (CanSpawnChild) can prevent contained or
// container parents from spawning less-isolated children. A verified outer
// container boundary is never downgraded by environment variables, and
// PostureContained / non-none owners are honored monotonically.
func CurrentIsolationPosture() IsolationPosture {
	if _, ok := DetectOuterContainer(); ok {
		return PostureContainer
	}
	posture := PostureNative
	if raw := IsolationPosture(strings.TrimSpace(os.Getenv("WAYLODE_ISOLATION_POSTURE"))); raw.Valid() {
		if isolationPostureRank(raw) > isolationPostureRank(posture) {
			posture = raw
		}
	}
	if owner := SandboxOwner(strings.TrimSpace(os.Getenv("WAYLODE_SANDBOX_OWNER"))); owner.Valid() && owner != OwnerNone {
		ownerPosture := PostureContained
		switch owner {
		case OwnerOCIContainer, OwnerAppleMicroVM, OwnerRemoteContainer:
			ownerPosture = PostureContainer
		}
		if isolationPostureRank(ownerPosture) > isolationPostureRank(posture) {
			posture = ownerPosture
		}
	}
	return posture
}

// ContainerRuntimeProbe describes the availability of a local OCI container runtime.
type ContainerRuntimeProbe struct {
	Kind      ContainerRuntimeKind `json:"kind"`
	Binary    string               `json:"binary"`
	Available bool                 `json:"available"`
	Version   string               `json:"version,omitempty"`
	Detail    string               `json:"detail"`
}

// containerExecRunner executes bounded CLI probes. Replaced only in tests.
var containerExecRunner = func(ctx context.Context, binary string, args []string) (stdout, stderr string, err error) {
	resolved, lookErr := exec.LookPath(binary)
	if lookErr != nil {
		return "", "", lookErr
	}
	cmd := exec.CommandContext(ctx, resolved, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	return strings.TrimSpace(outBuf.String()), strings.TrimSpace(errBuf.String()), runErr
}

// containerRuntimeBinary returns the CLI binary name for a supported local OCI
// container runtime kind.
func containerRuntimeBinary(kind ContainerRuntimeKind) (string, bool) {
	switch kind {
	case RuntimeDocker, RuntimeColima, RuntimeOrbstack, RuntimeRancher:
		return "docker", true
	case RuntimePodman:
		return "podman", true
	case RuntimeAppleContainer:
		return "container", true
	default:
		return "", false
	}
}

// ProbeContainerRuntime probes a single local OCI container runtime using a
// bounded subprocess check.
func ProbeContainerRuntime(ctx context.Context, kind ContainerRuntimeKind) ContainerRuntimeProbe {
	return probeContainerRuntimeForOS(ctx, kind, runtime.GOOS)
}

func probeContainerRuntimeForOS(ctx context.Context, kind ContainerRuntimeKind, goos string) ContainerRuntimeProbe {
	if ctx == nil {
		ctx = context.Background()
	}
	if kind == RuntimeAppleContainer && goos != "darwin" {
		return ContainerRuntimeProbe{
			Kind:      kind,
			Binary:    "container",
			Available: false,
			Detail:    "apple_container is only supported on macOS",
		}
	}
	binary, ok := containerRuntimeBinary(kind)
	if !ok {
		return ContainerRuntimeProbe{
			Kind:      kind,
			Available: false,
			Detail:    fmt.Sprintf("unsupported local container runtime %q", kind),
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, probeCommandTimeout)
	defer cancel()

	var versionArgs []string
	switch kind {
	case RuntimeAppleContainer:
		versionArgs = []string{"--version"}
	case RuntimePodman:
		versionArgs = []string{"version", "--format", "{{.Client.Version}}"}
	default:
		versionArgs = []string{"version", "--format", "{{.Server.Version}}"}
	}

	out, errOut, err := containerExecRunner(probeCtx, binary, versionArgs)
	if err != nil {
		detail := err.Error()
		if errOut != "" {
			detail = errOut
		}
		return ContainerRuntimeProbe{
			Kind:      kind,
			Binary:    binary,
			Available: false,
			Detail:    detail,
		}
	}

	// For Docker-compatible wrappers (colima, orbstack, rancher), verify the
	// active docker context or server info mentions the requested engine.
	if kind == RuntimeColima || kind == RuntimeOrbstack || kind == RuntimeRancher {
		infoCtx, infoCancel := context.WithTimeout(ctx, probeCommandTimeout)
		defer infoCancel()
		ctxOut, ctxErrOut, ctxErr := containerExecRunner(infoCtx, binary, []string{"context", "show"})
		if ctxErr != nil {
			detail := ctxErr.Error()
			if ctxErrOut != "" {
				detail = ctxErrOut
			}
			return ContainerRuntimeProbe{
				Kind:      kind,
				Binary:    binary,
				Available: false,
				Detail:    detail,
			}
		}
		if !strings.Contains(strings.ToLower(ctxOut), string(kind)) {
			return ContainerRuntimeProbe{
				Kind:      kind,
				Binary:    binary,
				Available: false,
				Detail:    fmt.Sprintf("active docker context %q does not match %s", ctxOut, kind),
			}
		}
	}

	// For podman, confirm the machine/daemon is reachable with `podman info`.
	if kind == RuntimePodman {
		infoCtx, infoCancel := context.WithTimeout(ctx, probeCommandTimeout)
		defer infoCancel()
		if _, infoErrOut, infoErr := containerExecRunner(infoCtx, binary, []string{"info", "--format", "{{.Host.Os}}"}); infoErr != nil {
			detail := infoErr.Error()
			if infoErrOut != "" {
				detail = infoErrOut
			}
			return ContainerRuntimeProbe{
				Kind:      kind,
				Binary:    binary,
				Available: false,
				Detail:    detail,
			}
		}
	}

	return ContainerRuntimeProbe{
		Kind:      kind,
		Binary:    binary,
		Available: true,
		Version:   out,
		Detail:    "available",
	}
}

// ProbeContainerRuntimes probes all supported local container runtimes for the
// current host OS.
func ProbeContainerRuntimes(ctx context.Context) []ContainerRuntimeProbe {
	return probeContainerRuntimesForOS(ctx, runtime.GOOS)
}

func probeContainerRuntimesForOS(ctx context.Context, goos string) []ContainerRuntimeProbe {
	candidates := candidateRuntimesForOS(goos)
	out := make([]ContainerRuntimeProbe, 0, len(candidates))
	for _, kind := range candidates {
		out = append(out, probeContainerRuntimeForOS(ctx, kind, goos))
	}
	return out
}

func candidateRuntimesForOS(goos string) []ContainerRuntimeKind {
	if goos == "darwin" {
		return []ContainerRuntimeKind{
			RuntimeAppleContainer,
			RuntimeOrbstack,
			RuntimeColima,
			RuntimeRancher,
			RuntimeDocker,
			RuntimePodman,
		}
	}
	return []ContainerRuntimeKind{
		RuntimeDocker,
		RuntimePodman,
		RuntimeColima,
		RuntimeRancher,
	}
}

// ResolveAvailableContainerRuntime probes and selects an available local OCI
// container runtime. When preferred is empty or RuntimeAuto, it checks the
// OS-ordered candidates; otherwise it probes only the requested runtime. It
// always fails closed with ErrNoContainerRuntime if no runtime is reachable.
func ResolveAvailableContainerRuntime(ctx context.Context, preferred ContainerRuntimeKind) (ContainerRuntimeProbe, error) {
	return resolveAvailableContainerRuntimeForOS(ctx, preferred, runtime.GOOS)
}

func resolveAvailableContainerRuntimeForOS(ctx context.Context, preferred ContainerRuntimeKind, goos string) (ContainerRuntimeProbe, error) {
	if preferred != "" && preferred != RuntimeAuto {
		if !preferred.Valid() {
			return ContainerRuntimeProbe{}, fmt.Errorf("sandbox: unknown container runtime %q", preferred)
		}
		probe := probeContainerRuntimeForOS(ctx, preferred, goos)
		if !probe.Available {
			return ContainerRuntimeProbe{}, fmt.Errorf("%w: %s is unavailable (%s); install or start %s to run container-isolated workloads",
				ErrNoContainerRuntime, preferred, probe.Detail, preferred)
		}
		return probe, nil
	}

	var details []string
	for _, kind := range candidateRuntimesForOS(goos) {
		probe := probeContainerRuntimeForOS(ctx, kind, goos)
		if probe.Available {
			return probe, nil
		}
		details = append(details, fmt.Sprintf("%s: %s", kind, probe.Detail))
	}
	return ContainerRuntimeProbe{}, fmt.Errorf("%w (%s); install and start Docker or Podman (%s)",
		ErrNoContainerRuntime, goos, strings.Join(details, "; "))
}

// EphemeralEnvFile is a temporary 0600 --env-file deleted on Close so secrets,
// proxy URLs, and EnvPassthrough values never appear on container CLI argv.
type EphemeralEnvFile struct {
	Path   string
	closed atomic.Bool
}

// CreateEphemeralEnvFile writes environ ("KEY=VALUE" entries) to a newly
// created 0600 file in os.TempDir(). Call Close after the container exits.
func CreateEphemeralEnvFile(prefix string, environ []string) (*EphemeralEnvFile, error) {
	cleanPrefix := sanitizeContainerToken(prefix, 24)
	if cleanPrefix == "" {
		cleanPrefix = "sandbox"
	}

	var body strings.Builder
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" ||
			strings.ContainsAny(k, "=\n\r\x00") ||
			strings.ContainsAny(v, "\n\r\x00") {
			return nil, fmt.Errorf("sandbox: invalid container environment entry for key %q", k)
		}
		body.WriteString(k)
		body.WriteByte('=')
		body.WriteString(v)
		body.WriteByte('\n')
	}

	seq := ephemeralEnvFileSeq.Add(1)
	name := fmt.Sprintf("manvi-env-%s-%d-%d.env", cleanPrefix, os.Getpid(), seq)
	envPath := filepath.Join(os.TempDir(), name)

	// #nosec G304 -- envPath is constructed from os.TempDir() and a sanitized fixed template with O_EXCL.
	f, err := os.OpenFile(envPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("sandbox: create ephemeral env file: %w", err)
	}
	if _, err := f.WriteString(body.String()); err != nil {
		_ = f.Close()
		_ = os.Remove(envPath)
		return nil, fmt.Errorf("sandbox: write ephemeral env file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(envPath)
		return nil, fmt.Errorf("sandbox: close ephemeral env file: %w", err)
	}
	return &EphemeralEnvFile{Path: envPath}, nil
}

// Close removes the ephemeral env file. It is safe to call more than once.
func (e *EphemeralEnvFile) Close() error {
	if e == nil || e.closed.Swap(true) {
		return nil
	}
	if err := os.Remove(e.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ephemeralMaskFile is a temporary 0-byte read-only host file deleted on Close,
// used on non-Linux hosts to bind-mount over repository secret files where
// /dev/null cannot be bind-mounted directly into a container VM.
type ephemeralMaskFile struct {
	Path   string
	closed atomic.Bool
}

func createEphemeralEmptyMaskFile() (*ephemeralMaskFile, error) {
	seq := ephemeralEnvFileSeq.Add(1)
	name := fmt.Sprintf("manvi-secret-mask-%d-%d.empty", os.Getpid(), seq)
	maskPath := filepath.Join(os.TempDir(), name)

	// #nosec G304 -- maskPath is constructed from os.TempDir() and a fixed template with O_EXCL.
	f, err := os.OpenFile(maskPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
	if err != nil {
		return nil, fmt.Errorf("sandbox: create ephemeral secret mask file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(maskPath)
		return nil, fmt.Errorf("sandbox: close ephemeral secret mask file: %w", err)
	}
	return &ephemeralMaskFile{Path: maskPath}, nil
}

func (e *ephemeralMaskFile) Close() error {
	if e == nil || e.closed.Swap(true) {
		return nil
	}
	if runtime.GOOS == "windows" {
		_ = os.Chmod(e.Path, 0o600)
	}
	if err := os.Remove(e.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ValidateContainerImage rejects empty, flag-like (leading '-'), whitespace, or
// control-character container image references.
func ValidateContainerImage(image string) error {
	trimmed := strings.TrimSpace(image)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("sandbox: invalid container image %q: must be non-empty and must not start with '-'", image)
	}
	for _, r := range trimmed {
		if r == 0 || r <= 0x20 || r == 0x7f {
			return fmt.Errorf("sandbox: invalid container image %q: contains whitespace or control characters", image)
		}
	}
	return nil
}

// ValidateContainerArgs enforces Waylode's defense-in-depth container flag
// invariants: zero --privileged, zero --net=host/--network=host, zero --pid=host.
func ValidateContainerArgs(args []string) error {
	for i, arg := range args {
		low := strings.ToLower(strings.TrimSpace(arg))
		if low == "--privileged" || strings.HasPrefix(low, "--privileged=") {
			return errors.New("sandbox: security violation: --privileged is forbidden")
		}
		if low == "--net=host" || low == "--network=host" ||
			((low == "--net" || low == "--network") && i+1 < len(args) && strings.EqualFold(strings.TrimSpace(args[i+1]), "host")) {
			return errors.New("sandbox: security violation: host networking (--network=host) is forbidden")
		}
		if low == "--pid=host" ||
			(low == "--pid" && i+1 < len(args) && strings.EqualFold(strings.TrimSpace(args[i+1]), "host")) {
			return errors.New("sandbox: security violation: --pid=host is forbidden")
		}
	}
	return nil
}

// ValidateContainerMounts enforces two security invariants over the final bind
// mounts:
//  1. When stagedRawRoots is non-empty (workspace staging is active), any bind
//     mount (writable or read-only) whose host source equals, lies inside, or
//     encloses any unstaged raw root is rejected so host secrets and symlinks
//     cannot bypass staging.
//  2. Any writable bind mount targeting, overlapping, or enclosing gitCommonDir
//     without a matching read-only overlay is rejected so container workloads
//     cannot tamper with host git hooks or repository configuration.
func ValidateContainerMounts(mounts []string, gitCommonDir string, stagedRawRoots ...string) error {
	for _, rawRoot := range stagedRawRoots {
		trimmedRaw := strings.TrimSpace(rawRoot)
		if trimmedRaw == "" {
			continue
		}
		cleanRaw := resolveExistingPrefix(filepath.Clean(trimmedRaw))
		for _, mount := range mounts {
			src, _, _ := parseBindMountSpec(mount)
			if strings.TrimSpace(src) == "" {
				continue
			}
			cleanSrc := resolveExistingPrefix(filepath.Clean(src))
			if cleanSrc == cleanRaw || isCleanedPathWithin(cleanSrc, cleanRaw) || isCleanedPathWithin(cleanRaw, cleanSrc) {
				return fmt.Errorf("sandbox: security violation: refusing container bind mount %q referencing unstaged host root %q while staging is active", mount, cleanRaw)
			}
		}
	}

	if strings.TrimSpace(gitCommonDir) == "" {
		return nil
	}
	cleanCommon := filepath.Clean(gitCommonDir)
	if realCommon, err := filepath.EvalSymlinks(cleanCommon); err == nil {
		cleanCommon = realCommon
	}

	var roDests []string
	for _, mount := range mounts {
		_, dst, readonly := parseBindMountSpec(mount)
		if readonly && strings.TrimSpace(dst) != "" {
			roDests = append(roDests, path.Clean(strings.TrimSpace(dst)))
		}
	}

	for _, mount := range mounts {
		src, dst, readonly := parseBindMountSpec(mount)
		if src == "" || readonly {
			continue
		}
		cleanSrc := filepath.Clean(src)
		if realSrc, err := filepath.EvalSymlinks(cleanSrc); err == nil {
			cleanSrc = realSrc
		}
		if cleanSrc == cleanCommon || isPathWithin(cleanSrc, cleanCommon) {
			return fmt.Errorf("sandbox: security violation: refusing writable container mount %q touching git common dir %q", mount, cleanCommon)
		}
		if isPathWithin(cleanCommon, cleanSrc) {
			rel, err := relPathWithin(cleanCommon, cleanSrc)
			if err != nil || strings.TrimSpace(dst) == "" {
				return fmt.Errorf("sandbox: security violation: refusing writable container mount %q enclosing git common dir %q", mount, cleanCommon)
			}
			expectedDst := path.Join(path.Clean(strings.TrimSpace(dst)), filepath.ToSlash(rel))
			covered := false
			for _, roDst := range roDests {
				if isPOSIXPathWithin(expectedDst, roDst) {
					covered = true
					break
				}
			}
			if !covered {
				return fmt.Errorf("sandbox: security violation: refusing writable container mount %q enclosing git common dir %q without read-only overlay", mount, cleanCommon)
			}
		}
	}
	return nil
}

func isPOSIXPathWithin(target, root string) bool {
	cleanTarget := path.Clean(strings.TrimSpace(target))
	cleanRoot := path.Clean(strings.TrimSpace(root))
	if cleanTarget == "" || cleanRoot == "" || cleanTarget == "." || cleanRoot == "." {
		return false
	}
	if cleanTarget == cleanRoot {
		return true
	}
	if cleanRoot == "/" {
		return strings.HasPrefix(cleanTarget, "/")
	}
	return strings.HasPrefix(cleanTarget, cleanRoot+"/")
}

func parseBindMountSpec(mount string) (src, dst string, readonly bool) {
	// Handle Windows drive letters (e.g. C:\repo:/workspace:rw) and POSIX paths.
	parts := strings.Split(mount, ":")
	if len(parts) < 2 {
		return "", "", false
	}
	var idx int
	if len(parts[0]) == 1 && ((parts[0][0] >= 'A' && parts[0][0] <= 'Z') || (parts[0][0] >= 'a' && parts[0][0] <= 'z')) && len(parts) >= 3 {
		src = parts[0] + ":" + parts[1]
		idx = 2
	} else {
		src = parts[0]
		idx = 1
	}
	if idx >= len(parts) {
		return "", "", false
	}
	dst = parts[idx]
	if idx+1 < len(parts) {
		if len(parts) > idx+2 {
			// Unexpected extra colon-delimited segments after the options field
			// (e.g. <host>:/workspace:ro:rw): fail closed as writable so
			// ValidateContainerMounts never skips git boundary checks or trusts
			// the mount as a read-only overlay.
			return src, dst, false
		}
		opts := strings.Split(parts[idx+1], ",")
		for _, o := range opts {
			opt := strings.TrimSpace(o)
			if strings.EqualFold(opt, "rw") || strings.EqualFold(opt, "readwrite") {
				return src, dst, false
			}
			if strings.EqualFold(opt, "ro") || strings.EqualFold(opt, "readonly") {
				readonly = true
			}
		}
	}
	return src, dst, readonly
}

func sanitizeContainerToken(raw string, maxLen int) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
		if maxLen > 0 && b.Len() >= maxLen {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func shortWorkspaceHash(workspace string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(workspace)))
	return hex.EncodeToString(sum[:6])
}

func sanitizeResourceLimits(limits ResourceLimits) ResourceLimits {
	out := limits
	if out.MemoryMiB <= 0 {
		out.MemoryMiB = defaultContainerMemoryMiB
	}
	if out.CPUs <= 0 {
		out.CPUs = defaultContainerCPUs
	}
	if out.PidsLimit <= 0 {
		out.PidsLimit = defaultContainerPidsLimit
	}
	return out
}

// ContainerSpec configures a Tier 2 OCI / devcontainer launch.
type ContainerSpec struct {
	WorktreeRoot           string
	ReadOnly               bool
	WritableRoots          []string
	DenyRead               []string
	DenyWrite              []string
	GitRepoRoot            string
	GitCommonDir           string
	GitDir                 string
	HooksPath              string
	GitPointerFile         bool
	Runtime                ContainerRuntimeKind
	Image                  string
	Limits                 ResourceLimits
	Egress                 EgressPolicy
	ProxyAddr              string
	ProxySocketPath        string
	ProxyBridgePath        string
	Env                    []string
	AllowDevcontainer      bool
	BreakGlassDevcontainer bool
	WorkspaceFolder        string
	// RepoSecretFiles and RepoSecretDirs hold resolved secret paths under
	// WorktreeRoot or WritableRoots to exclude from the staged container
	// workspace and mask with read-only overlays. When SecretDiscoveryMode is
	// SecretDiscoveryMerge (the zero value), WrapContainerCommand discovers
	// secrets using FindSecretPathsWithOptions and merges them with any
	// explicit entries.
	RepoSecretFiles     []string
	RepoSecretDirs      []string
	SecretDiscoveryMode SecretDiscoveryMode
	// SecretWalk optionally configures secret-path discovery when
	// SecretDiscoveryMode is SecretDiscoveryMerge. The zero value preserves
	// default pruning.
	SecretWalk SecretWalkOptions

	// secretFileMaskPath is an optional ephemeral empty host file created by
	// WrapContainerCommand on non-Linux hosts to bind-mount over secret files.
	secretFileMaskPath string

	// stagedWorktreeRoot is populated internally by WrapContainerCommand with
	// the secret-free temporary staging copy of WorktreeRoot.
	stagedWorktreeRoot string

	// stagedWritableRoots maps canonical host writable root paths to their
	// isolated secret-free staging directories, populated internally by
	// WrapContainerCommand.
	stagedWritableRoots map[string]string
}

// plannedContainerRoot represents a single canonicalized host root and its
// planned container bind mount (staged or direct).
type plannedContainerRoot struct {
	hostRoot         string
	canonHostRoot    string
	mountSource      string
	canonMountSource string
	containerRoot    string
	readOnly         bool
	isWorktree       bool
	staged           bool
}

// plannedContainerTarget maps a canonical host path into a specific planned
// container root, giving both the container destination and the safe host bind
// source (inside the staged directory when staging is active).
type plannedContainerTarget struct {
	root          plannedContainerRoot
	rel           string
	containerPath string
	bindSource    string
}

// containerMountPlan is the single source of truth for workspace mounts, extra
// writable roots, git boundary overlays, secret masks, and DenyRead/DenyWrite
// overlays.
type containerMountPlan struct {
	workspaceFolder string
	worktree        plannedContainerRoot
	roots           []plannedContainerRoot
}

// hasUnsafeMountSeparator reports whether p contains a character that would
// split an OCI --volume/--mount specification: any comma, or any colon other
// than a Windows drive-letter colon at index 1 (e.g. C:\foo).
func hasUnsafeMountSeparator(p string) bool {
	if strings.ContainsRune(p, ',') {
		return true
	}
	for i, r := range p {
		if r != ':' {
			continue
		}
		if i == 1 && len(p) >= 3 &&
			((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) &&
			(p[2] == '\\' || p[2] == '/') {
			continue
		}
		return true
	}
	return false
}

// validateContainerWorkspaceFolder validates an explicit container workspace
// folder path against control characters, OCI mount option separators (',' and
// ':'), parent-directory traversal ('..'), non-absolute paths, root '/', and
// reserved container runtime paths.
func validateContainerWorkspaceFolder(raw string) (string, error) {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("sandbox: container workspaceFolder %q contains invalid control characters", raw)
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("sandbox: container workspaceFolder %q must not be empty", raw)
	}
	if strings.ContainsAny(trimmed, ",:") {
		return "", fmt.Errorf("sandbox: container workspaceFolder %q contains invalid mount separator", raw)
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("sandbox: container workspaceFolder %q must be an absolute POSIX path", raw)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("sandbox: container workspaceFolder %q must not contain '..' path segments", raw)
		}
	}
	cleaned := path.Clean(trimmed)
	if !strings.HasPrefix(cleaned, "/") || cleaned == "/" {
		return "", fmt.Errorf("sandbox: container workspaceFolder %q must not be root '/'", raw)
	}
	reservedPaths := []string{
		"/run/manvi-proxy",
		"/proc",
		"/sys",
		"/dev",
		"/etc",
		"/run",
	}
	for _, reserved := range reservedPaths {
		if isPOSIXPathWithin(cleaned, reserved) || isPOSIXPathWithin(reserved, cleaned) {
			return "", fmt.Errorf("sandbox: container workspaceFolder %q overlaps reserved container path %q", raw, reserved)
		}
	}
	return cleaned, nil
}

// planContainerMounts canonicalizes spec.WorktreeRoot and spec.WritableRoots,
// collapses worktree subdirectories (and symlink aliases) into the worktree
// root, deduplicates nested extra writable roots, and rejects parent-directory
// overlaps that would enclose WorktreeRoot.
func planContainerMounts(spec ContainerSpec) (*containerMountPlan, error) {
	rawWorktree := strings.TrimSpace(spec.WorktreeRoot)
	if rawWorktree == "" {
		return nil, errors.New("sandbox: worktree root is required for container isolation")
	}
	cleanWorktree := filepath.Clean(rawWorktree)
	canonWorktree := resolveExistingPrefix(cleanWorktree)

	workspaceFolder := "/workspace"
	if spec.WorkspaceFolder != "" {
		validated, err := validateContainerWorkspaceFolder(spec.WorkspaceFolder)
		if err != nil {
			return nil, err
		}
		workspaceFolder = validated
	}

	stagingActive := strings.TrimSpace(spec.stagedWorktreeRoot) != ""
	wsMountSource := cleanWorktree
	if stagingActive {
		wsMountSource = filepath.Clean(strings.TrimSpace(spec.stagedWorktreeRoot))
	}

	wtRoot := plannedContainerRoot{
		hostRoot:         cleanWorktree,
		canonHostRoot:    canonWorktree,
		mountSource:      wsMountSource,
		canonMountSource: resolveExistingPrefix(wsMountSource),
		containerRoot:    workspaceFolder,
		readOnly:         spec.ReadOnly,
		isWorktree:       true,
		staged:           stagingActive,
	}

	plan := &containerMountPlan{
		workspaceFolder: workspaceFolder,
		worktree:        wtRoot,
		roots:           []plannedContainerRoot{wtRoot},
	}

	if spec.ReadOnly || len(spec.WritableRoots) == 0 {
		return plan, nil
	}

	type candidateExtra struct {
		raw   string
		clean string
		canon string
	}
	candidates := make([]candidateExtra, 0, len(spec.WritableRoots))
	for _, rawExtra := range spec.WritableRoots {
		trimmed := strings.TrimSpace(rawExtra)
		if trimmed == "" {
			continue
		}
		for _, r := range trimmed {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("sandbox: container writable root %q contains invalid control characters", rawExtra)
			}
		}
		if hasUnsafeMountSeparator(trimmed) {
			return nil, fmt.Errorf("sandbox: container writable root %q contains invalid mount separator", rawExtra)
		}
		cleanExtra := filepath.Clean(trimmed)
		if !filepath.IsAbs(cleanExtra) {
			return nil, fmt.Errorf("sandbox: container writable root %q must be an absolute path", rawExtra)
		}
		if info, lErr := os.Lstat(cleanExtra); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
			if _, eErr := filepath.EvalSymlinks(cleanExtra); eErr != nil {
				return nil, fmt.Errorf("sandbox: container writable root %q is an unresolvable symlink: %w", rawExtra, eErr)
			}
		}
		canonExtra := resolveExistingPrefix(cleanExtra)

		// Collapse worktree root, worktree subdirectories, and symlink aliases
		// pointing into the worktree into the primary worktree mount.
		if canonExtra == canonWorktree || isCleanedPathWithin(canonExtra, canonWorktree) {
			continue
		}
		// A path lexically inside WorktreeRoot whose canonical target lies
		// outside it traverses a symlink out of the worktree; fail closed.
		if isCleanedPathWithin(cleanExtra, cleanWorktree) {
			return nil, fmt.Errorf("sandbox: refusing container writable root %q that traverses a symlink outside worktree root %q", rawExtra, spec.WorktreeRoot)
		}
		// Reject any writable root that encloses WorktreeRoot, canonically or
		// lexically (parent-directory overlap would expose the unstaged host
		// worktree and its secrets).
		if isCleanedPathWithin(canonWorktree, canonExtra) ||
			(cleanExtra != cleanWorktree && isCleanedPathWithin(cleanWorktree, cleanExtra)) {
			return nil, fmt.Errorf("sandbox: container writable root %q encloses worktree root %q", rawExtra, spec.WorktreeRoot)
		}
		// Also skip if someone explicitly passed the staged worktree path itself.
		if stagingActive && (canonExtra == wtRoot.canonMountSource || isCleanedPathWithin(canonExtra, wtRoot.canonMountSource)) {
			continue
		}
		// Reject any writable root that encloses the staged workspace copy.
		if stagingActive && isCleanedPathWithin(wtRoot.canonMountSource, canonExtra) {
			return nil, fmt.Errorf("sandbox: refusing container writable root %q that encloses staged workspace %q", rawExtra, wtRoot.mountSource)
		}
		candidates = append(candidates, candidateExtra{
			raw:   rawExtra,
			clean: cleanExtra,
			canon: canonExtra,
		})
	}

	// Sort shallowest canonical paths first so nested extra writable roots
	// deterministically collapse into their enclosing extra root.
	sort.Slice(candidates, func(i, j int) bool {
		if len(candidates[i].canon) != len(candidates[j].canon) {
			return len(candidates[i].canon) < len(candidates[j].canon)
		}
		if candidates[i].canon != candidates[j].canon {
			return candidates[i].canon < candidates[j].canon
		}
		return candidates[i].clean < candidates[j].clean
	})

	for _, cand := range candidates {
		// Collapse duplicates or subdirectories of an already-planned extra root.
		covered := false
		for _, existing := range plan.roots[1:] {
			if cand.canon == existing.canonHostRoot || isCleanedPathWithin(cand.canon, existing.canonHostRoot) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}

		containerDst := path.Clean(filepath.ToSlash(cand.clean))
		if containerDst == workspaceFolder || isPOSIXPathWithin(containerDst, workspaceFolder) || isPOSIXPathWithin(workspaceFolder, containerDst) {
			return nil, fmt.Errorf("sandbox: container writable root %q overlaps workspace destination %q", cand.raw, workspaceFolder)
		}

		mountSrc := cand.clean
		rootStaged := false
		if stagingActive {
			stagedDir, ok := spec.stagedWritableRoots[cand.canon]
			if !ok || strings.TrimSpace(stagedDir) == "" {
				stagedDir, ok = spec.stagedWritableRoots[cand.clean]
			}
			if !ok || strings.TrimSpace(stagedDir) == "" {
				return nil, fmt.Errorf("sandbox: container writable root %q is missing a staged directory while staging is active", cand.raw)
			}
			mountSrc = filepath.Clean(strings.TrimSpace(stagedDir))
			rootStaged = true
		}

		plan.roots = append(plan.roots, plannedContainerRoot{
			hostRoot:         cand.clean,
			canonHostRoot:    cand.canon,
			mountSource:      mountSrc,
			canonMountSource: resolveExistingPrefix(mountSrc),
			containerRoot:    containerDst,
			readOnly:         false,
			isWorktree:       false,
			staged:           rootStaged,
		})
	}

	return plan, nil
}

// mapMountSourceToContainer maps a host path residing within any planned
// mountSource (staged when staging is active, raw otherwise) into its container
// destination.
func (p *containerMountPlan) mapMountSourceToContainer(hostPath string) (mountHostPath, containerPath string, ok bool) {
	for _, root := range p.roots {
		if rel, err := relPathWithin(hostPath, root.mountSource); err == nil {
			if rel == "." {
				return root.mountSource, root.containerRoot, true
			}
			return filepath.Join(root.mountSource, rel), path.Join(root.containerRoot, filepath.ToSlash(rel)), true
		}
	}
	return "", "", false
}

// mapHostPath maps a canonical host path across every matching planned root.
func (p *containerMountPlan) mapHostPath(canonHostPath string) []plannedContainerTarget {
	var targets []plannedContainerTarget
	for _, root := range p.roots {
		if !isCleanedPathWithin(canonHostPath, root.canonHostRoot) {
			continue
		}
		rel, err := filepath.Rel(root.canonHostRoot, canonHostPath)
		if err != nil {
			continue
		}
		cPath := root.containerRoot
		bindSrc := root.mountSource
		if rel != "." {
			cPath = path.Join(root.containerRoot, filepath.ToSlash(rel))
			bindSrc = filepath.Join(root.mountSource, rel)
		}
		targets = append(targets, plannedContainerTarget{
			root:          root,
			rel:           rel,
			containerPath: cPath,
			bindSource:    bindSrc,
		})
	}
	return targets
}

// stagedRawHostRoots returns the canonical raw host roots for every planned
// mount that is backed by a staged directory.
func (p *containerMountPlan) stagedRawHostRoots() []string {
	var raw []string
	for _, root := range p.roots {
		if root.staged {
			raw = append(raw, root.canonHostRoot)
		}
	}
	return raw
}

func validateContainerSecretDestination(dest string) error {
	if dest == "" || !path.IsAbs(dest) {
		return fmt.Errorf("sandbox: container secret mount destination %q must be an absolute POSIX path", dest)
	}
	for _, r := range dest {
		if r == 0 || r < 0x20 || r == 0x7f || r == ',' || r == ':' {
			return fmt.Errorf("sandbox: container secret mount destination %q contains unsafe character %q", dest, r)
		}
	}
	return nil
}

func isPOSIXPathWithinAny(p string, roots []string) bool {
	for _, r := range roots {
		if isPOSIXPathWithin(p, r) {
			return true
		}
	}
	return false
}

// resolveContainerSecretPath validates a configured secret host path and maps
// it into every matching container destination across all planned mounts. It
// fails closed on relative paths, symlinks (direct or intermediate inside a
// mounted root), paths outside all mounted roots, or paths whose container
// destination cannot be safely encoded in OCI --mount/--volume flags.
func resolveContainerSecretPath(rawPath string, roots []plannedContainerRoot) (hostClean string, containerPaths []string, info os.FileInfo, exists bool, err error) {
	if strings.ContainsAny(rawPath, "\x00\n\r") {
		return "", nil, nil, false, fmt.Errorf("sandbox: secret path %q contains invalid control characters", rawPath)
	}
	cleanPath := filepath.Clean(rawPath)
	if !filepath.IsAbs(cleanPath) {
		return "", nil, nil, false, fmt.Errorf("sandbox: secret path %q must be an absolute path", rawPath)
	}

	info, lErr := os.Lstat(cleanPath)
	if lErr != nil {
		if errors.Is(lErr, os.ErrNotExist) {
			return cleanPath, nil, nil, false, nil
		}
		return "", nil, nil, false, fmt.Errorf("sandbox: stat secret path %q: %w", rawPath, lErr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", nil, nil, false, fmt.Errorf("sandbox: refusing symlink secret path %q in container overlay", rawPath)
	}

	realPath, eErr := filepath.EvalSymlinks(cleanPath)
	if eErr != nil {
		return "", nil, nil, false, fmt.Errorf("sandbox: resolve secret path %q: %w", rawPath, eErr)
	}

	seenDests := make(map[string]bool)
	for _, root := range roots {
		rel := ""
		matched := false
		if candidate, rErr := filepath.Rel(root.hostRoot, cleanPath); rErr == nil &&
			candidate != "." && candidate != ".." && !strings.HasPrefix(candidate, ".."+string(filepath.Separator)) {
			rel = candidate
			matched = true
		} else if root.canonHostRoot != root.hostRoot {
			if candidate, rErr := filepath.Rel(root.canonHostRoot, cleanPath); rErr == nil &&
				candidate != "." && candidate != ".." && !strings.HasPrefix(candidate, ".."+string(filepath.Separator)) {
				rel = candidate
				matched = true
			}
		}
		// A secret named through a different spelling of the same directory
		// (a symlink alias collapsed by the planner) still maps by its
		// canonical location.
		if !matched && realPath != cleanPath {
			if candidate, rErr := filepath.Rel(root.canonHostRoot, realPath); rErr == nil &&
				candidate != "." && candidate != ".." && !strings.HasPrefix(candidate, ".."+string(filepath.Separator)) {
				rel = candidate
				matched = true
			}
		}
		if !matched {
			continue
		}

		expectedReal := filepath.Join(root.canonHostRoot, rel)
		if realPath != expectedReal {
			return "", nil, nil, false, fmt.Errorf("sandbox: refusing secret path %q that traverses a symlink inside mounted root %q", rawPath, root.hostRoot)
		}

		dest := path.Join(root.containerRoot, filepath.ToSlash(rel))
		if err := validateContainerSecretDestination(dest); err != nil {
			return "", nil, nil, false, err
		}
		if dest == root.containerRoot {
			return "", nil, nil, false, fmt.Errorf("sandbox: refusing secret path %q that resolves to mount root %q", rawPath, root.containerRoot)
		}
		if !seenDests[dest] {
			seenDests[dest] = true
			containerPaths = append(containerPaths, dest)
		}
	}

	if len(containerPaths) == 0 {
		return "", nil, nil, false, fmt.Errorf("sandbox: secret path %q cannot be mapped into container mount namespace (outside mounted roots)", rawPath)
	}
	return cleanPath, containerPaths, info, true, nil
}

// resolveContainerEgress normalizes empty Mode to EgressDenyAll and enforces
// EgressPolicy.Validate() so Tier 2 container entrypoints fail closed on
// un-enforceable egress policies with parity to Tier 1 sandboxes.
func resolveContainerEgress(ep EgressPolicy) (EgressPolicy, error) {
	if ep.Mode == "" {
		ep.Mode = EgressDenyAll
	}
	if err := ep.Validate(); err != nil {
		return EgressPolicy{}, err
	}
	return ep, nil
}

// BuildContainerRunArgs constructs validated OCI CLI arguments for `run`.
// Secrets and environment variables are passed only via envFilePath (`--env-file`).
func BuildContainerRunArgs(kind ContainerRuntimeKind, spec ContainerSpec, envFilePath string, argv []string) ([]string, error) {
	return buildContainerRunArgsForOS(kind, spec, envFilePath, argv, runtime.GOOS)
}

func buildContainerRunArgsForOS(kind ContainerRuntimeKind, spec ContainerSpec, envFilePath string, argv []string, goos string) ([]string, error) {
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	if strings.TrimSpace(spec.WorktreeRoot) == "" {
		return nil, errors.New("sandbox: worktree root is required for container isolation")
	}
	image := strings.TrimSpace(spec.Image)
	if image == "" {
		return nil, errNoContainerImage
	}
	if err := ValidateContainerImage(image); err != nil {
		return nil, err
	}

	egress, err := resolveContainerEgress(spec.Egress)
	if err != nil {
		return nil, err
	}

	var proxySocketMount, proxyBridgeMount string
	if egress.Mode == EgressAllowlist {
		if !supportsNativeContainerProxyBridge(goos, kind) {
			return nil, unsupportedContainerAllowlistError(goos, kind)
		}
		cleanSock, sErr := validatePOSIXSocketPath(spec.ProxySocketPath)
		if sErr != nil {
			return nil, fmt.Errorf("sandbox: container allowlist egress requires a valid ProxySocketPath: %w", sErr)
		}
		bridgePath := strings.TrimSpace(spec.ProxyBridgePath)
		if bridgePath == "" {
			resolved, rErr := containerProxyBridgeResolver(context.Background(), runtime.GOARCH, containerAgentRoots(spec)...)
			if rErr != nil {
				return nil, fmt.Errorf("sandbox: container allowlist egress requires a static Linux proxy bridge binary: %w", rErr)
			}
			bridgePath = resolved
		}
		cleanBridge, bErr := validateContainerBridgePath(bridgePath)
		if bErr != nil {
			return nil, fmt.Errorf("sandbox: container allowlist egress requires a valid ProxyBridgePath: %w", bErr)
		}
		proxySocketMount = fmt.Sprintf("%s:%s", cleanSock, containerProxySocketPath)
		proxyBridgeMount = fmt.Sprintf("%s:%s:ro", cleanBridge, containerProxyBridgePath)
	}

	plan, err := planContainerMounts(spec)
	if err != nil {
		return nil, err
	}
	workspaceFolder := plan.workspaceFolder

	mounts := make([]string, 0, len(plan.roots))
	var writableRoots []string
	for _, root := range plan.roots {
		mode := "rw"
		if root.readOnly {
			mode = "ro"
		} else {
			writableRoots = append(writableRoots, root.mountSource)
		}
		mounts = append(mounts, fmt.Sprintf("%s:%s:%s", root.mountSource, root.containerRoot, mode))
	}

	// Overlay git admin paths read-only inside the container using the shared
	// Tier 1/Tier 2 git boundary planner against the unified mount table. When
	// mounting a staged workspace copy, .git metadata is excluded from the
	// staged tree so host .git paths are not bind-mounted into workspaceFolder,
	// while any staged extra writable roots and staged custom hooks directories
	// remain protected.
	var tmpfsMounts []string
	seenTmpfs := map[string]bool{}
	if !spec.ReadOnly {
		if spec.GitDir == "" && spec.GitCommonDir == "" {
			if gb, err := ResolveGitBoundary(spec.WorktreeRoot, ""); err == nil {
				if spec.GitRepoRoot == "" {
					spec.GitRepoRoot = gb.RepoRoot
				}
				spec.GitDir = gb.GitDir
				spec.GitCommonDir = gb.GitCommonDir
				if spec.HooksPath == "" {
					spec.HooksPath = gb.HooksPath
				}
				spec.GitPointerFile = gb.PointerFile
			}
		}
		gitPlan, err := BuildGitBoundaryPlan(GitBoundaryInput{
			WorktreeRoot:   spec.WorktreeRoot,
			GitRepoRoot:    spec.GitRepoRoot,
			GitDir:         spec.GitDir,
			GitCommonDir:   spec.GitCommonDir,
			HooksPath:      spec.HooksPath,
			GitPointerFile: spec.GitPointerFile,
		}, writableRoots)
		if err != nil {
			return nil, err
		}

		seenMounts := make(map[string]bool, len(mounts))
		for _, m := range mounts {
			seenMounts[m] = true
		}
		appendROVolume := func(hostPath string) {
			mountHost, containerPath, ok := plan.mapMountSourceToContainer(hostPath)
			if !ok {
				return
			}
			m := fmt.Sprintf("%s:%s:ro", mountHost, containerPath)
			if !seenMounts[m] {
				mounts = append(mounts, m)
				seenMounts[m] = true
			}
		}
		for _, dir := range gitPlan.ReadOnlyDirBinds {
			appendROVolume(dir)
		}
		for _, bind := range gitPlan.ReadOnlyFileBinds {
			appendROVolume(bind.Target)
		}
		if plan.worktree.staged && spec.HooksPath != "" && isPathWithin(spec.HooksPath, plan.worktree.canonHostRoot) {
			if rel, relErr := relPathWithin(spec.HooksPath, plan.worktree.canonHostRoot); relErr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
				stagedHooks := filepath.Join(plan.worktree.mountSource, rel)
				if _, statErr := os.Lstat(stagedHooks); statErr == nil {
					appendROVolume(stagedHooks)
				}
			}
		}

		for _, dir := range gitPlan.ReadOnlyTmpfsDirs {
			_, containerPath, ok := plan.mapMountSourceToContainer(dir)
			if !ok || seenTmpfs[containerPath] {
				continue
			}
			tmpfsMounts = append(tmpfsMounts, "type=tmpfs,readonly,destination="+containerPath)
			seenTmpfs[containerPath] = true
		}
	}

	resolveEmptyFileMaskSrc := func(targetPath string) (string, error) {
		switch {
		case goos == "linux":
			return "/dev/null", nil
		case strings.TrimSpace(spec.secretFileMaskPath) != "":
			return spec.secretFileMaskPath, nil
		case goos != "windows":
			return "/dev/null", nil
		default:
			return "", fmt.Errorf("sandbox: masking secret file %q on %s requires an ephemeral empty host mask file (use WrapContainerCommand)", targetPath, goos)
		}
	}

	// Mask repository secret directories with read-only empty tmpfs overlays and
	// secret files with read-only /dev/null (or ephemeral empty file) masks
	// across every matching container destination in the unified mount plan,
	// skipping nested paths already hidden by a masked parent directory.
	var (
		secretTmpfsMounts   []string
		maskedContainerDirs []string
	)
	for _, sdir := range dedupeSorted(spec.RepoSecretDirs) {
		_, dests, info, exists, sErr := resolveContainerSecretPath(sdir, plan.roots)
		if sErr != nil {
			return nil, sErr
		}
		if !exists || !info.IsDir() {
			continue
		}
		for _, dest := range dests {
			if isPOSIXPathWithinAny(dest, maskedContainerDirs) {
				continue
			}
			if !seenTmpfs[dest] {
				secretTmpfsMounts = append(secretTmpfsMounts, fmt.Sprintf("type=tmpfs,destination=%s,readonly", dest))
				seenTmpfs[dest] = true
			}
			maskedContainerDirs = append(maskedContainerDirs, dest)
		}
	}
	maskedSecretFileDests := map[string]bool{}
	for _, sfile := range dedupeSorted(spec.RepoSecretFiles) {
		_, dests, info, exists, sErr := resolveContainerSecretPath(sfile, plan.roots)
		if sErr != nil {
			return nil, sErr
		}
		if !exists || info.IsDir() {
			continue
		}
		for _, dest := range dests {
			if isPOSIXPathWithinAny(dest, maskedContainerDirs) || maskedSecretFileDests[dest] {
				continue
			}
			maskSrc, mErr := resolveEmptyFileMaskSrc(sfile)
			if mErr != nil {
				return nil, mErr
			}
			mounts = append(mounts, fmt.Sprintf("%s:%s:ro", maskSrc, dest))
			maskedSecretFileDests[dest] = true
		}
	}

	if proxySocketMount != "" {
		mounts = append(mounts, proxySocketMount)
	}
	if proxyBridgeMount != "" {
		mounts = append(mounts, proxyBridgeMount)
	}

	// Enforce explicit DenyRead and DenyWrite rules against the unified mount
	// plan. Any deny path that lies outside mounted roots, is absent/symlinked
	// when needed for an overlay, or contains mount-option separators fails
	// closed. When staging is active, DenyWrite overlays bind the staged copy
	// (or a read-only empty mask if excluded during staging), never the raw
	// host path.
	var denyTmpfsMounts []string
	if len(spec.DenyRead) > 0 || len(spec.DenyWrite) > 0 {
		homeDir, _ := os.UserHomeDir()
		var maskedReadContainerDirs []string
		maskedReadContainerFiles := map[string]bool{}

		if len(spec.DenyRead) > 0 {
			denyReadPaths, dErr := normalizeDenyPaths("deny_read", spec.DenyRead, spec.WorktreeRoot, homeDir)
			if dErr != nil {
				return nil, dErr
			}
			for _, p := range denyReadPaths {
				if strings.ContainsAny(p, ":,") {
					return nil, fmt.Errorf("sandbox: container deny_read path %q contains invalid mount separator", p)
				}
				if p == plan.worktree.canonHostRoot {
					return nil, fmt.Errorf("sandbox: container backend cannot enforce deny_read on worktree root %q", p)
				}
				targets := plan.mapHostPath(p)
				if len(targets) == 0 {
					return nil, fmt.Errorf("sandbox: container backend cannot enforce deny_read path %q outside mounted workspace", p)
				}
				for _, t := range targets {
					if t.rel == "." {
						return nil, fmt.Errorf("sandbox: container backend cannot enforce deny_read on mounted root %q", p)
					}
					if strings.ContainsAny(t.containerPath, ":,") {
						return nil, fmt.Errorf("sandbox: container deny_read target %q contains invalid mount separator", t.containerPath)
					}
				}
				info, sErr := os.Lstat(p)
				if sErr != nil {
					return nil, fmt.Errorf("sandbox: container backend cannot enforce absent deny_read path %q: %w", p, sErr)
				}
				if info.Mode()&os.ModeSymlink != 0 {
					return nil, fmt.Errorf("sandbox: container backend cannot enforce symlinked deny_read path %q", p)
				}
				for _, t := range targets {
					if isPOSIXPathWithinAny(t.containerPath, maskedReadContainerDirs) || isPOSIXPathWithinAny(t.containerPath, maskedContainerDirs) {
						continue
					}
					if info.IsDir() {
						if !seenTmpfs[t.containerPath] {
							denyTmpfsMounts = append(denyTmpfsMounts, t.containerPath+":ro")
							seenTmpfs[t.containerPath] = true
						}
						maskedReadContainerDirs = append(maskedReadContainerDirs, t.containerPath)
					} else if !maskedReadContainerFiles[t.containerPath] && !maskedSecretFileDests[t.containerPath] {
						maskSrc, mErr := resolveEmptyFileMaskSrc(p)
						if mErr != nil {
							return nil, mErr
						}
						mounts = append(mounts, fmt.Sprintf("%s:%s:ro", maskSrc, t.containerPath))
						maskedReadContainerFiles[t.containerPath] = true
					}
				}
			}
		}

		var roWriteContainerDirs []string
		if len(spec.DenyWrite) > 0 {
			denyWritePaths, dErr := normalizeDenyPaths("deny_write", spec.DenyWrite, spec.WorktreeRoot, homeDir)
			if dErr != nil {
				return nil, dErr
			}
			for _, p := range denyWritePaths {
				if strings.ContainsAny(p, ":,") {
					return nil, fmt.Errorf("sandbox: container deny_write path %q contains invalid mount separator", p)
				}
				targets := plan.mapHostPath(p)
				if len(targets) == 0 {
					return nil, fmt.Errorf("sandbox: container backend cannot enforce deny_write path %q outside mounted workspace", p)
				}
				for _, t := range targets {
					if strings.ContainsAny(t.containerPath, ":,") {
						return nil, fmt.Errorf("sandbox: container deny_write target %q contains invalid mount separator", t.containerPath)
					}
				}
				info, sErr := os.Lstat(p)
				if sErr != nil {
					return nil, fmt.Errorf("sandbox: container backend cannot enforce absent deny_write path %q: %w", p, sErr)
				}
				if info.Mode()&os.ModeSymlink != 0 {
					return nil, fmt.Errorf("sandbox: container backend cannot enforce symlinked deny_write path %q", p)
				}
				for _, t := range targets {
					if t.root.readOnly ||
						maskedReadContainerFiles[t.containerPath] ||
						maskedSecretFileDests[t.containerPath] ||
						isPOSIXPathWithinAny(t.containerPath, maskedReadContainerDirs) ||
						isPOSIXPathWithinAny(t.containerPath, maskedContainerDirs) ||
						isPOSIXPathWithinAny(t.containerPath, roWriteContainerDirs) {
						continue
					}

					bindSrc := p
					if t.root.staged {
						bindSrc = t.bindSource
						stagedInfo, stErr := os.Lstat(bindSrc)
						if errors.Is(stErr, os.ErrNotExist) {
							// Path absent from the staged copy. Staging excludes .git
							// metadata and secrets by design; mask those read-only and
							// never bind-mount the raw host path. Any other absence is
							// unexplained (for example created after staging), so fail
							// closed rather than guess.
							slashRel := filepath.ToSlash(t.rel)
							excludedByDesign := isProtectedGitRel(slashRel) ||
								isProtectedGitAbs(p, t.root.canonHostRoot, spec.GitDir, spec.GitCommonDir, spec.HooksPath) ||
								isSecretRelPath(slashRel, info.IsDir()) ||
								isSecretAbsPath(p, spec.RepoSecretFiles, spec.RepoSecretDirs)
							if !excludedByDesign {
								return nil, fmt.Errorf("sandbox: container backend cannot enforce deny_write path %q absent from staged workspace", p)
							}
							if info.IsDir() {
								if !seenTmpfs[t.containerPath] {
									denyTmpfsMounts = append(denyTmpfsMounts, t.containerPath+":ro")
									seenTmpfs[t.containerPath] = true
								}
								roWriteContainerDirs = append(roWriteContainerDirs, t.containerPath)
							} else {
								maskSrc, mErr := resolveEmptyFileMaskSrc(p)
								if mErr != nil {
									return nil, mErr
								}
								mounts = append(mounts, fmt.Sprintf("%s:%s:ro", maskSrc, t.containerPath))
							}
							continue
						}
						if stErr != nil {
							return nil, fmt.Errorf("sandbox: container backend cannot stat staged deny_write path %q: %w", p, stErr)
						}
						if stagedInfo.Mode()&os.ModeSymlink != 0 {
							return nil, fmt.Errorf("sandbox: container backend cannot enforce symlinked staged deny_write path %q", p)
						}
						if strings.ContainsAny(bindSrc, ":,") {
							return nil, fmt.Errorf("sandbox: container staged deny_write path %q contains invalid mount separator", bindSrc)
						}
						// An intermediate symlink in the staged copy must not lead
						// the read-only bind outside the staged mount source.
						if evalStaged, eErr := filepath.EvalSymlinks(bindSrc); eErr != nil || !isCleanedPathWithin(evalStaged, t.root.canonMountSource) {
							return nil, fmt.Errorf("sandbox: container staged deny_write path %q escapes staged workspace", bindSrc)
						}
					}

					mounts = append(mounts, fmt.Sprintf("%s:%s:ro", bindSrc, t.containerPath))
					if info.IsDir() {
						roWriteContainerDirs = append(roWriteContainerDirs, t.containerPath)
					}
				}
			}
		}
	}

	if err := ValidateContainerMounts(mounts, spec.GitCommonDir, plan.stagedRawHostRoots()...); err != nil {
		return nil, err
	}

	limits := sanitizeResourceLimits(spec.Limits)
	memFlag := fmt.Sprintf("%dm", limits.MemoryMiB)
	cpuFlag := strconv.FormatFloat(limits.CPUs, 'f', -1, 64)
	pidsFlag := strconv.FormatInt(limits.PidsLimit, 10)
	repoHash := shortWorkspaceHash(spec.WorktreeRoot)

	args := []string{
		"run",
		"--rm",
		"--interactive",
		"--workdir", workspaceFolder,
		"--label", "manvi.managed=true",
		"--label", "manvi.posture=container",
		"--label", "manvi.workspace_hash=" + repoHash,
		"--memory", memFlag,
		"--memory-swap", memFlag,
		"--cpus", cpuFlag,
		"--pids-limit", pidsFlag,
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges:true",
	}

	switch egress.Mode {
	case EgressDenyAll, EgressAllowlist:
		args = append(args, "--network=none")
	case EgressOpen:
		// Default bridge network.
	}

	for _, m := range mounts {
		args = append(args, "--volume", m)
	}
	for _, tm := range tmpfsMounts {
		args = append(args, "--mount", tm)
	}
	for _, tm := range secretTmpfsMounts {
		args = append(args, "--mount", tm)
	}
	for _, tm := range denyTmpfsMounts {
		args = append(args, "--tmpfs", tm)
	}

	if strings.TrimSpace(envFilePath) != "" {
		args = append(args, "--env-file", envFilePath)
	}

	// An image that is not pinned by digest runs only from the local store: a
	// mutable tag is never resolved against a registry here.
	if !imageDigestPinned(image) && pullNeverSupported(kind) {
		args = append(args, "--pull=never")
	}
	if egress.Mode == EgressAllowlist {
		args = append(args, "--entrypoint", containerProxyBridgePath)
		args = append(args, image, containerProxySocketPath, "--")
		args = append(args, argv...)
	} else {
		args = append(args, image)
		args = append(args, argv...)
	}

	if err := ValidateContainerArgs(args); err != nil {
		return nil, err
	}
	return args, nil
}

// collectContainerEnv merges sanitized caller env and devcontainer env into a
// deduplicated KEY=VALUE slice. Under EgressAllowlist, any pre-existing proxy
// variables are stripped so the in-container loopback forwarder exclusively
// configures HTTP_PROXY/HTTPS_PROXY/ALL_PROXY to its local listener.
func collectContainerEnv(baseEnv []string, extraEnv map[string]string, egressMode EgressMode) []string {
	ordered := make(map[string]string)
	for _, entry := range SanitizedSandboxEnv(baseEnv) {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		ordered[k] = v
	}
	for k, v := range extraEnv {
		if k == "" {
			continue
		}
		if _, exists := ordered[k]; !exists {
			ordered[k] = v
		}
	}
	if egressMode == EgressAllowlist {
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
			delete(ordered, k)
		}
	}
	keys := make([]string, 0, len(ordered))
	for k := range ordered {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+ordered[k])
	}
	return out
}

// WrapContainerCommand wraps argv for Tier 2 OCI / devcontainer execution.
// It probes an available container runtime, evaluates .devcontainer/devcontainer.json
// when AllowDevcontainer is enabled, writes sanitized env vars to an ephemeral
// 0600 --env-file, validates all OCI flags and mounts, and returns a WrappedCommand
// whose Close() deletes the ephemeral --env-file.
func WrapContainerCommand(ctx context.Context, spec ContainerSpec, argv []string) (*WrappedCommand, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	if strings.TrimSpace(spec.WorktreeRoot) == "" {
		return nil, errors.New("sandbox: worktree root is required for container isolation")
	}
	egress, err := resolveContainerEgress(spec.Egress)
	if err != nil {
		return nil, err
	}
	spec.Egress = egress
	if realRoot, err := filepath.EvalSymlinks(spec.WorktreeRoot); err == nil {
		spec.WorktreeRoot = realRoot
	} else {
		spec.WorktreeRoot = filepath.Clean(spec.WorktreeRoot)
	}

	if err := spec.SecretDiscoveryMode.Validate(); err != nil {
		return nil, err
	}

	preStagePlan, err := planContainerMounts(spec)
	if err != nil {
		return nil, err
	}

	if spec.SecretDiscoveryMode == SecretDiscoveryMerge {
		var files, dirs []string
		for _, root := range preStagePlan.roots {
			if !root.isWorktree {
				info, statErr := os.Stat(root.canonHostRoot)
				if statErr != nil || !info.IsDir() {
					continue
				}
			}
			rFiles, rDirs, sErr := FindSecretPathsWithOptions(ctx, root.canonHostRoot, nil, spec.SecretWalk)
			if sErr != nil {
				return nil, sErr
			}
			files = append(files, rFiles...)
			dirs = append(dirs, rDirs...)
		}
		spec.RepoSecretFiles = mergeSecretPaths(spec.RepoSecretFiles, files)
		spec.RepoSecretDirs = mergeSecretPaths(spec.RepoSecretDirs, dirs)
	}

	if spec.GitDir == "" && spec.GitCommonDir == "" {
		homeDir, _ := os.UserHomeDir()
		if gb, err := ResolveGitBoundary(spec.WorktreeRoot, homeDir); err == nil {
			spec.GitRepoRoot = gb.RepoRoot
			spec.GitDir = gb.GitDir
			spec.GitCommonDir = gb.GitCommonDir
			spec.HooksPath = gb.HooksPath
			spec.GitPointerFile = gb.PointerFile
		}
	}

	var devEnv map[string]string
	if spec.AllowDevcontainer {
		res, err := ResolveDevcontainer(spec.WorktreeRoot, spec.AllowDevcontainer, spec.BreakGlassDevcontainer)
		if err != nil {
			return nil, err
		}
		if res != nil {
			if spec.Image == "" && res.Image != "" {
				spec.Image = res.Image
			}
			if spec.WorkspaceFolder == "" && res.WorkspaceFolder != "" {
				spec.WorkspaceFolder = res.WorkspaceFolder
			}
			devEnv = res.Env
		}
	}

	spec.Image = strings.TrimSpace(spec.Image)
	if spec.Image == "" {
		return nil, errNoContainerImage
	}
	if err := ValidateContainerImage(spec.Image); err != nil {
		return nil, err
	}

	probe, err := ResolveAvailableContainerRuntime(ctx, spec.Runtime)
	if err != nil {
		return nil, err
	}
	if !imageDigestPinned(spec.Image) {
		inspectCtx, cancel := context.WithTimeout(ctx, probeCommandTimeout)
		_, inspectErr, inspectRunErr := containerExecRunner(inspectCtx, probe.Binary, []string{"image", "inspect", spec.Image})
		cancel()
		if inspectRunErr != nil {
			detail := inspectRunErr.Error()
			if inspectErr != "" {
				detail = inspectErr
			}
			return nil, fmt.Errorf("sandbox: image %q is not digest-pinned and is not present locally (%s); "+
				"pull it yourself or pin it as NAME@sha256:<digest>", spec.Image, detail)
		}
	}

	if spec.Egress.Mode == EgressAllowlist {
		if !supportsNativeContainerProxyBridge(runtime.GOOS, probe.Kind) {
			return nil, unsupportedContainerAllowlistError(runtime.GOOS, probe.Kind)
		}
		if _, sErr := validatePOSIXSocketPath(spec.ProxySocketPath); sErr != nil {
			return nil, fmt.Errorf("sandbox: container allowlist egress requires a valid ProxySocketPath: %w", sErr)
		}
		if strings.TrimSpace(spec.ProxyBridgePath) == "" {
			bridgePath, bErr := containerProxyBridgeResolver(ctx, runtime.GOARCH, containerAgentRoots(spec)...)
			if bErr != nil {
				return nil, fmt.Errorf("sandbox: container allowlist egress requires a static Linux proxy bridge binary: %w", bErr)
			}
			spec.ProxyBridgePath = bridgePath
		}
	}

	staged, err := stageContainerWorkspace(ctx, spec)
	if err != nil {
		return nil, err
	}
	spec.stagedWorktreeRoot = staged.stagedDir
	spec.stagedWritableRoots = staged.stagedWritableRootMap()

	envEntries := collectContainerEnv(spec.Env, devEnv, spec.Egress.Mode)
	var envFile *EphemeralEnvFile
	envFilePath := ""
	if len(envEntries) > 0 {
		envFile, err = CreateEphemeralEnvFile("oci", envEntries)
		if err != nil {
			_ = staged.Discard()
			return nil, err
		}
		envFilePath = envFile.Path
	}

	var maskFile *ephemeralMaskFile
	if runtime.GOOS != "linux" && (len(spec.RepoSecretFiles) > 0 || len(spec.DenyRead) > 0 || len(spec.DenyWrite) > 0) {
		maskFile, err = createEphemeralEmptyMaskFile()
		if err != nil {
			_ = staged.Discard()
			if envFile != nil {
				_ = envFile.Close()
			}
			return nil, err
		}
		spec.secretFileMaskPath = maskFile.Path
	}

	runArgs, err := BuildContainerRunArgs(probe.Kind, spec, envFilePath, argv)
	if err != nil {
		_ = staged.Discard()
		if envFile != nil {
			_ = envFile.Close()
		}
		if maskFile != nil {
			_ = maskFile.Close()
		}
		return nil, err
	}

	fullArgv := make([]string, 0, 1+len(runArgs))
	fullArgv = append(fullArgv, probe.Binary)
	fullArgv = append(fullArgv, runArgs...)

	return &WrappedCommand{
		Argv: fullArgv,
		cleanup: func() error {
			syncErr := staged.Close()
			var envErr error
			if envFile != nil {
				envErr = envFile.Close()
			}
			var maskErr error
			if maskFile != nil {
				maskErr = maskFile.Close()
			}
			return errors.Join(syncErr, envErr, maskErr)
		},
	}, nil
}

// validatePOSIXSocketPath validates the host proxy socket path the container
// runtime bind-mounts into the container. The docker/podman -v source on the
// hosts that support the bridge (see supportsNativeContainerProxyBridge) is a
// POSIX path, so it is cleaned and checked with POSIX rules (path, not
// path/filepath) whatever the host OS building the argv: on Linux this is
// identical to validateProxySocketPath; on Windows filepath.Clean would turn
// "/tmp/x" into "\tmp\x" and filepath.IsAbs would call it relative.
// validateProxySocketPath stays the check for a socket the host itself dials.
func validatePOSIXSocketPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("sandbox: proxy socket path must not be empty")
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", errors.New("sandbox: proxy socket path contains NUL byte")
	}
	clean := path.Clean(trimmed)
	if !path.IsAbs(clean) {
		return "", fmt.Errorf("sandbox: proxy socket path %q must be absolute", raw)
	}
	return clean, nil
}
