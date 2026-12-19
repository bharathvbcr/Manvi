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
	"sync/atomic"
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

// outerContainerMarkerPresent reports whether a container marker file exists as
// a regular file at the filesystem root. Replaced only in tests.
var outerContainerMarkerPresent = func() bool {
	for _, marker := range outerContainerMarkers {
		if info, err := os.Lstat(marker); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// DetectOuterContainer reports whether this process is already running inside a
// verified outer container boundary. A caller that gets true skips its own
// wrapper, so the answer must not be one the process environment or the
// workspace can produce on its own: it is true only when a runtime-written
// marker exists at the filesystem root. The WAYLODE_* variables then say which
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
		if strings.TrimSpace(os.Getenv("WAYLODE_CONTAINER_RUNTIME")) == string(RuntimeAppleContainer) {
			return OwnerAppleMicroVM, true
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

// CurrentIsolationPosture returns the active containment posture of the current
// process so monotonic containment (CanSpawnChild) can prevent contained or
// container parents from spawning less-isolated children.
func CurrentIsolationPosture() IsolationPosture {
	if _, ok := DetectOuterContainer(); ok {
		return PostureContainer
	}
	if raw := IsolationPosture(strings.TrimSpace(os.Getenv("WAYLODE_ISOLATION_POSTURE"))); raw.Valid() {
		return raw
	}
	if owner := SandboxOwner(strings.TrimSpace(os.Getenv("WAYLODE_SANDBOX_OWNER"))); owner.Valid() && owner != OwnerNone {
		switch owner {
		case OwnerOCIContainer, OwnerAppleMicroVM, OwnerRemoteContainer:
			return PostureContainer
		default:
			return PostureContained
		}
	}
	return PostureNative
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

type parsedContainerMount struct {
	raw      string
	cleanSrc string
	cleanDst string
	readonly bool
}

type containerWritableMount struct {
	hostRoot      string
	containerRoot string
}

// mapHostPathToContainer maps a host path within hostRoot onto its
// corresponding POSIX container path under containerRoot.
func mapHostPathToContainer(hostPath, hostRoot, containerRoot string) (string, bool) {
	if hostPath == "" || hostRoot == "" || containerRoot == "" {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(hostRoot), filepath.Clean(hostPath))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		rel, err = filepath.Rel(resolveExistingPrefix(hostRoot), resolveExistingPrefix(hostPath))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", false
		}
	}
	cleanContainerRoot := path.Clean(strings.TrimSpace(containerRoot))
	if rel == "." {
		return cleanContainerRoot, true
	}
	return path.Join(cleanContainerRoot, filepath.ToSlash(rel)), true
}

// ValidateContainerMounts refuses any writable bind mount targeting or
// overlapping gitCommonDir (in either containment direction) so container
// workloads cannot tamper with host git hooks or repository configuration.
// A writable mount enclosing gitCommonDir is allowed only when a matching
// read-only overlay mount explicitly covers gitCommonDir at the same container
// destination inside the same mount list.
func ValidateContainerMounts(mounts []string, gitCommonDir string) error {
	if strings.TrimSpace(gitCommonDir) == "" {
		return nil
	}
	cleanCommon := filepath.Clean(gitCommonDir)
	if realCommon, err := filepath.EvalSymlinks(cleanCommon); err == nil {
		cleanCommon = realCommon
	}

	parsed := make([]parsedContainerMount, 0, len(mounts))
	for _, mount := range mounts {
		src, dst, readonly := parseBindMountSpec(mount)
		if src == "" {
			continue
		}
		cleanSrc := filepath.Clean(src)
		if realSrc, err := filepath.EvalSymlinks(cleanSrc); err == nil {
			cleanSrc = realSrc
		}
		cleanDst := ""
		if strings.TrimSpace(dst) != "" {
			cleanDst = path.Clean(strings.TrimSpace(dst))
		}
		parsed = append(parsed, parsedContainerMount{
			raw:      mount,
			cleanSrc: cleanSrc,
			cleanDst: cleanDst,
			readonly: readonly,
		})
	}

	for _, m := range parsed {
		if m.readonly {
			continue
		}
		if m.cleanSrc == cleanCommon || isPathWithin(m.cleanSrc, cleanCommon) {
			return fmt.Errorf("sandbox: security violation: refusing writable container mount %q touching git common dir %q", m.raw, cleanCommon)
		}
		if isPathWithin(cleanCommon, m.cleanSrc) {
			expectedDst, ok := mapHostPathToContainer(cleanCommon, m.cleanSrc, m.cleanDst)
			if !ok || !hasReadOnlyOverlayCovering(parsed, cleanCommon, expectedDst) {
				return fmt.Errorf("sandbox: security violation: refusing writable container mount %q enclosing git common dir %q without read-only overlay", m.raw, cleanCommon)
			}
		}
	}
	return nil
}

func hasReadOnlyOverlayCovering(mounts []parsedContainerMount, targetHostPath, targetContainerDst string) bool {
	wantDst := path.Clean(targetContainerDst)
	for _, m := range mounts {
		if !m.readonly || m.cleanDst == "" {
			continue
		}
		if !isPathWithin(targetHostPath, m.cleanSrc) {
			continue
		}
		mappedDst, ok := mapHostPathToContainer(targetHostPath, m.cleanSrc, m.cleanDst)
		if ok && path.Clean(mappedDst) == wantDst {
			return true
		}
	}
	return false
}

func parseBindMountSpec(mount string) (src, dst string, readonly bool) {
	// Handle Windows drive letters (e.g. C:\repo:/workspace:rw) and POSIX paths.
	parts := strings.Split(mount, ":")
	if len(parts) < 2 {
		return "", "", false
	}
	idx := 0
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
		opts := strings.Split(parts[idx+1], ",")
		for _, o := range opts {
			if strings.EqualFold(strings.TrimSpace(o), "ro") || strings.EqualFold(strings.TrimSpace(o), "readonly") {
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
	GitCommonDir           string
	GitDir                 string
	GitRepoRoot            string
	GitPointerFile         bool
	HooksPath              string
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

	egress := spec.Egress
	if egress.Mode == "" {
		egress.Mode = EgressDenyAll
	}
	if !egress.Mode.Valid() {
		return nil, fmt.Errorf("sandbox: unknown egress mode %q", egress.Mode)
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
			resolved, rErr := containerProxyBridgeResolver(context.Background(), runtime.GOARCH)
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

	workspaceFolder := strings.TrimSpace(spec.WorkspaceFolder)
	if workspaceFolder == "" {
		workspaceFolder = "/workspace"
	}

	wsMode := "rw"
	if spec.ReadOnly {
		wsMode = "ro"
	}
	workspaceMount := fmt.Sprintf("%s:%s:%s", spec.WorktreeRoot, workspaceFolder, wsMode)
	mounts := []string{workspaceMount}

	var writableMounts []containerWritableMount
	var writableRoots []string
	if !spec.ReadOnly {
		writableMounts = append(writableMounts, containerWritableMount{
			hostRoot:      spec.WorktreeRoot,
			containerRoot: workspaceFolder,
		})
		writableRoots = append(writableRoots, spec.WorktreeRoot)
		for _, extra := range dedupeSorted(spec.WritableRoots) {
			if extra == "" || extra == spec.WorktreeRoot {
				continue
			}
			mounts = append(mounts, fmt.Sprintf("%s:%s:rw", extra, extra))
			writableMounts = append(writableMounts, containerWritableMount{
				hostRoot:      extra,
				containerRoot: extra,
			})
			writableRoots = append(writableRoots, extra)
		}
	}

	// Overlay git metadata directories, hooks, modules, core.hooksPath, config
	// files, and .git pointer files read-only inside writable container mounts.
	// Never leave nonexistent or symlinked git admin paths writable under
	// WorktreeRoot or WritableRoots, and never mutate the host filesystem.
	if !spec.ReadOnly {
		wsSpec := WorkspaceSpec{
			WorktreeRoot:   spec.WorktreeRoot,
			GitRepoRoot:    spec.GitRepoRoot,
			GitDir:         spec.GitDir,
			GitCommonDir:   spec.GitCommonDir,
			GitPointerFile: spec.GitPointerFile,
			HooksPath:      spec.HooksPath,
		}
		gitProtectedDirs, gitProtectedFiles := protectedGitPaths(wsSpec)
		repoDotGit := ""
		if repoRoot := gitRepoRootOf(wsSpec); repoRoot != "" {
			repoDotGit = filepath.Join(repoRoot, ".git")
		}
		hasGitRepo := spec.GitDir != "" || spec.GitCommonDir != "" || spec.GitPointerFile
		if !hasGitRepo && repoDotGit != "" {
			if _, err := os.Lstat(repoDotGit); err == nil {
				hasGitRepo = true
			}
		}

		var roProtected []string
		mountedFiles := map[string]bool{}
		mountedSpecs := map[string]bool{}
		addROOverlay := func(hostPath string) bool {
			added := false
			for _, wm := range writableMounts {
				containerPath, ok := mapHostPathToContainer(hostPath, wm.hostRoot, wm.containerRoot)
				if !ok {
					continue
				}
				mountSpec := fmt.Sprintf("%s:%s:ro", hostPath, containerPath)
				if !mountedSpecs[mountSpec] {
					mounts = append(mounts, mountSpec)
					mountedSpecs[mountSpec] = true
				}
				added = true
			}
			return added
		}

		// First, if repoDotGit is an existing non-symlink file (e.g. linked
		// worktree pointer file), bind-mount it read-only before inspecting
		// children under it.
		if repoDotGit != "" && isPathWithinAny(repoDotGit, writableRoots) {
			if info, err := os.Lstat(repoDotGit); err == nil && !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
				if addROOverlay(repoDotGit) {
					roProtected = append(roProtected, repoDotGit)
					mountedFiles[repoDotGit] = true
				}
			}
		}

		// Overlay existing git metadata directories that lie inside writable
		// mounts read-only so absent children (hooks, modules, config.worktree,
		// commondir, etc.) cannot be created without mutating the host repo.
		for _, metaDir := range dedupeSorted([]string{repoDotGit, spec.GitDir, spec.GitCommonDir}) {
			if !isPathWithinAny(metaDir, writableRoots) || isPathWithinAny(metaDir, roProtected) {
				continue
			}
			if info, err := os.Lstat(metaDir); err == nil && info.IsDir() {
				if addROOverlay(metaDir) {
					roProtected = append(roProtected, metaDir)
				}
			}
		}

		isSyntheticNonGitPath := func(p string) bool {
			return !hasGitRepo && repoDotGit != "" && isPathWithin(p, repoDotGit)
		}

		for _, hdir := range gitProtectedDirs {
			if !isPathWithinAny(hdir, writableRoots) {
				continue
			}
			info, err := os.Lstat(hdir)
			if err == nil && (info.IsDir() || info.Mode()&os.ModeSymlink == 0) {
				if addROOverlay(hdir) {
					roProtected = append(roProtected, hdir)
				}
				continue
			}
			if isPathWithinAny(hdir, roProtected) || isSyntheticNonGitPath(hdir) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("sandbox: cannot protect absent writable git path %q in container without mutating host workspace: %w", hdir, err)
			}
			return nil, fmt.Errorf("sandbox: cannot protect symlinked writable git path %q in container", hdir)
		}

		for _, cfgFile := range gitProtectedFiles {
			if mountedFiles[cfgFile] || !isPathWithinAny(cfgFile, writableRoots) {
				continue
			}
			info, err := os.Lstat(cfgFile)
			if err == nil && ((!info.IsDir() && info.Mode()&os.ModeSymlink == 0) || info.IsDir()) {
				if addROOverlay(cfgFile) {
					roProtected = append(roProtected, cfgFile)
				}
				continue
			}
			if isPathWithinAny(cfgFile, roProtected) || isSyntheticNonGitPath(cfgFile) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("sandbox: cannot protect absent writable git path %q in container without mutating host workspace: %w", cfgFile, err)
			}
			return nil, fmt.Errorf("sandbox: cannot protect symlinked writable git path %q in container", cfgFile)
		}
	}

	if proxySocketMount != "" {
		mounts = append(mounts, proxySocketMount)
	}
	if proxyBridgeMount != "" {
		mounts = append(mounts, proxyBridgeMount)
	}

	if err := ValidateContainerMounts(mounts, spec.GitCommonDir); err != nil {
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
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	if strings.TrimSpace(spec.WorktreeRoot) == "" {
		return nil, errors.New("sandbox: worktree root is required for container isolation")
	}
	if realRoot, err := filepath.EvalSymlinks(spec.WorktreeRoot); err == nil {
		spec.WorktreeRoot = realRoot
	} else {
		spec.WorktreeRoot = filepath.Clean(spec.WorktreeRoot)
	}

	if spec.GitDir == "" && spec.GitCommonDir == "" {
		homeDir, _ := os.UserHomeDir()
		if gb, err := ResolveGitBoundary(spec.WorktreeRoot, homeDir); err == nil {
			spec.GitDir = gb.GitDir
			spec.GitCommonDir = gb.GitCommonDir
			spec.GitRepoRoot = gb.RepoRoot
			spec.GitPointerFile = gb.PointerFile
			spec.HooksPath = gb.HooksPath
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
			bridgePath, bErr := containerProxyBridgeResolver(ctx, runtime.GOARCH)
			if bErr != nil {
				return nil, fmt.Errorf("sandbox: container allowlist egress requires a static Linux proxy bridge binary: %w", bErr)
			}
			spec.ProxyBridgePath = bridgePath
		}
	}

	envEntries := collectContainerEnv(spec.Env, devEnv, spec.Egress.Mode)
	var envFile *EphemeralEnvFile
	envFilePath := ""
	if len(envEntries) > 0 {
		envFile, err = CreateEphemeralEnvFile("oci", envEntries)
		if err != nil {
			return nil, err
		}
		envFilePath = envFile.Path
	}

	runArgs, err := BuildContainerRunArgs(probe.Kind, spec, envFilePath, argv)
	if err != nil {
		if envFile != nil {
			_ = envFile.Close()
		}
		return nil, err
	}

	fullArgv := make([]string, 0, 1+len(runArgs))
	fullArgv = append(fullArgv, probe.Binary)
	fullArgv = append(fullArgv, runArgs...)

	return &WrappedCommand{
		Argv: fullArgv,
		cleanup: func() error {
			if envFile != nil {
				return envFile.Close()
			}
			return nil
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
