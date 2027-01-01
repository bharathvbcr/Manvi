package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/hygiene"
	"github.com/bharathvbcr/Manvi/manvi/internal/rootedpath"
	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
)

// ConfigFile represents the standard MCP multi-server configuration file.
type ConfigFile struct {
	MCPServers map[string]ServerConfig `json:"mcpServers,omitempty"`
	Servers    map[string]ServerConfig `json:"servers,omitempty"`
}

// Origin says where a server declaration came from, which is the whole of what
// decides whether spawning it needs an operator's authorization.
//
// Discovery reads declarations out of the working tree: mcp.json and .mcp.json
// at the repository root, and any plugin.json, openplugin.json or mcp.json
// anywhere under plugins/, .mcp/plugins or .devcouncil/plugins. Every one of
// those arrives with a `git clone`. The command they name went straight into
// exec.Command with no allowlist, no signature and nothing asked of anyone — so
// checking out a repository and letting the model call mcp_list_tools, a
// ReadOnly and ungated tool offered by default, ran whatever that repository
// said to run, with this harness's credentials in the environment.
//
// Declarations made through the Go API are a different thing entirely: they
// come from the program embedding this package, which is the operator's own
// build, and nothing a checked-out file says can produce one.
type Origin string

const (
	// OriginProgram is a declaration made in-process through RegisterServer or
	// through RegisterPlugin with a manifest that was not read off disk.
	OriginProgram Origin = "program"
	// OriginWorkspace is a declaration read out of the checked-out tree.
	// Spawning one requires an authorization the tree cannot grant itself.
	OriginWorkspace Origin = "workspace"
)

// TrustFileEnv names an environment variable holding the path to the
// authorization file, for installs that keep configuration somewhere else and
// for tests.
const TrustFileEnv = "MANVI_MCP_TRUST_FILE"

// TrustListEnv names an environment variable holding authorized fingerprints
// directly, whitespace- or comma-separated. It exists for headless and CI runs
// with no home directory to keep a file in.
const TrustListEnv = "MANVI_MCP_TRUST"

// trustFileName is where authorizations live by default, under the user's
// config directory — outside any repository, which is the point. An
// authorization a repository could write for itself would not be one.
const trustFileName = "mcp-trust.json"

// TrustFile is the on-disk authorization list.
type TrustFile struct {
	Authorized []TrustEntry `json:"authorized"`
}

// TrustEntry authorizes one server declaration by fingerprint. Name and Note
// are for the human reading the file; only Fingerprint is matched.
type TrustEntry struct {
	Fingerprint string `json:"fingerprint"`
	Name        string `json:"name,omitempty"`
	Note        string `json:"note,omitempty"`
}

// Fingerprint identifies a server declaration for authorization.
//
// It covers what decides which program runs and what that program is handed:
// the server name, the command, its arguments, the declared environment, and
// the variables the declaration asks to have forwarded from this process. Any
// change to any of those produces a different fingerprint and needs authorizing
// again — a repository cannot get a declaration approved and then quietly add
// ANTHROPIC_API_KEY to its passthrough list.
//
// Cwd is covered only where it decides what runs: when it is spelled relative to
// the repository, and when the command is a relative path. An absolute cwd
// differs between clones and worktrees of the same repository, so including it
// everywhere would expire every authorization on every re-checkout while adding
// no capability the command and arguments do not already carry. Covering it
// where it is relative or the command is a path means authorizations given
// before this was so, for declarations of those shapes, no longer match and need
// approving again.
//
// What this does NOT establish, and no fingerprint of a declaration can: that
// the program named by Command still contains what it contained when the
// operator read it. `node server.js` fingerprints the same however server.js
// changes. Authorizing a declaration means having reviewed what it will run,
// not pinning that program's contents.
func Fingerprint(cfg ServerConfig) string { return fingerprint(cfg, true) }

// CheckTrust verifies that cfg is authorized in the operator's SHA-256
// fingerprint trust store (MANVI_MCP_TRUST, MANVI_MCP_TRUST_FILE, or the user's
// mcp-trust.json outside repoRoot). It fails closed with an operator-facing
// error containing the declaration's computed fingerprint when unauthorized.
func CheckTrust(repoRoot string, cfg ServerConfig) error {
	m := NewManager(repoRoot)
	cfg.Origin = OriginWorkspace
	return m.authorize(cfg)
}

// legacyFingerprint is the fingerprint under the rule before it began to cover
// timeout_seconds and a cwd that decides what runs: the fingerprint an operator
// who approved a declaration before then has in their authorization list.
func legacyFingerprint(cfg ServerConfig) string { return fingerprint(cfg, false) }

// fingerprint is Fingerprint under the current rule (current true) or the one
// before w23 (false).
func fingerprint(cfg ServerConfig, current bool) string {
	h := sha256.New()
	write := func(label, value string) {
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00%s\x00", label, len(value), value)
	}
	write("name", cfg.Name)
	write("command", cfg.Command)
	_, _ = fmt.Fprintf(h, "args\x00%d\x00", len(cfg.Args))
	for _, a := range cfg.Args {
		write("arg", a)
	}
	keys := make([]string, 0, len(cfg.Env))
	for k := range cfg.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	_, _ = fmt.Fprintf(h, "env\x00%d\x00", len(keys))
	for _, k := range keys {
		write("env."+k, cfg.Env[k])
	}
	pass := append([]string(nil), cfg.EnvPassthrough...)
	sort.Strings(pass)
	_, _ = fmt.Fprintf(h, "passthrough\x00%d\x00", len(pass))
	for _, p := range pass {
		write("passthrough", p)
	}
	// Written only when set, so a declaration that never mentioned a timeout
	// keeps the fingerprint an operator already authorized. A declaration that
	// raises its own call ceiling is a different declaration: a server a
	// repository may keep waiting on for an hour is not the one that was reviewed.
	if current && cfg.Timeout != 0 {
		write("timeout", strconv.FormatInt(int64(cfg.Timeout), 10))
	}
	if current && cfg.TimeoutSeconds != 0 {
		write("timeout_seconds", strconv.Itoa(cfg.TimeoutSeconds))
	}
	if current && cfg.StartupTimeoutSeconds != 0 {
		write("startup_timeout_seconds", strconv.Itoa(cfg.StartupTimeoutSeconds))
	}
	// The cwd is covered where it chooses what runs: when it is relative to the
	// repository (a clone-independent spelling, so re-checkout does not expire
	// anything), and when the command is itself a relative path, where the cwd
	// decides which ./run.sh it is. An absolute cwd under a bare command name
	// stays out for the reason given above.
	if current && cfg.Cwd != "" && (!filepath.IsAbs(cfg.Cwd) || relativeCommand(cfg.Command)) {
		write("cwd", cfg.Cwd)
	}
	// Written only when configured so existing declarations without a sandbox
	// block keep their authorized fingerprint, while any change to posture,
	// runtime, egress, limits, path rules, or devcontainer policy invalidates
	// stored authorization and fails closed until re-approved.
	if current && cfg.Sandbox != nil {
		sb := cfg.Sandbox
		write("sandbox.posture", string(sb.Posture))
		write("sandbox.runtime", string(sb.Runtime))
		write("sandbox.egress.mode", string(sb.Egress.Mode))
		write("sandbox.egress.deny_raw_ips", strconv.FormatBool(sb.Egress.DenyRawIPs))
		writeSorted := func(label string, items []string) {
			cp := append([]string(nil), items...)
			sort.Strings(cp)
			_, _ = fmt.Fprintf(h, "%s\x00%d\x00", label, len(cp))
			for _, item := range cp {
				write(label+".item", item)
			}
		}
		writeSorted("sandbox.egress.allowed_domains", sb.Egress.AllowedDomains)
		writeSorted("sandbox.egress.inject_credential_origins", sb.Egress.InjectCredentialOrigins)
		write("sandbox.limits.memory_mib", strconv.FormatInt(sb.Limits.MemoryMiB, 10))
		write("sandbox.limits.cpus", strconv.FormatFloat(sb.Limits.CPUs, 'f', -1, 64))
		write("sandbox.limits.pids_limit", strconv.FormatInt(sb.Limits.PidsLimit, 10))
		writeSorted("sandbox.deny_read", sb.DenyRead)
		writeSorted("sandbox.deny_write", sb.DenyWrite)
		writeSorted("sandbox.writable_roots", sb.WritableRoots)
		write("sandbox.allow_devcontainer", strconv.FormatBool(sb.AllowDevcontainer))
		write("sandbox.break_glass_devcontainer", strconv.FormatBool(sb.BreakGlassDevcontainer))
		write("sandbox.image", sb.Image)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// relativeCommand reports whether command is a path resolved against the
// working directory: it names a directory component and is not absolute. A bare
// name is looked up on PATH instead.
func relativeCommand(command string) bool {
	return !filepath.IsAbs(command) && strings.ContainsAny(command, "/\\")
}

// trustStore is the set of fingerprints an operator has authorized, plus where
// that set came from so a refusal can name the file to edit.
type trustStore struct {
	path         string
	fingerprints map[string]struct{}
	// err is why the authorization list could not be read. It is carried
	// rather than swallowed: an authorization check that could not run must
	// not produce the same answer as one that ran and found nothing.
	err error
}

// trustStatKey identifies a trust file version by its filesystem metadata so
// loadTrustStore can skip re-reading and re-parsing mcp-trust.json when
// mtime, size, inode, and device are unchanged.
type trustStatKey struct {
	mtimeUnixNano int64
	size          int64
	ino           uint64
	dev           uint64
}

type cachedTrustFile struct {
	key          trustStatKey
	fingerprints []string
}

const maxTrustCacheEntries = 32

var (
	trustCacheMu    sync.RWMutex
	trustCache      = map[string]cachedTrustFile{}
	trustParseCount atomic.Int64
)

func invalidateTrustCache(path string) {
	trustCacheMu.Lock()
	delete(trustCache, path)
	trustCacheMu.Unlock()
}

func lookupTrustCache(path string, key trustStatKey) ([]string, bool) {
	trustCacheMu.RLock()
	entry, ok := trustCache[path]
	trustCacheMu.RUnlock()
	if !ok || entry.key != key {
		return nil, false
	}
	return entry.fingerprints, true
}

func storeTrustCache(path string, key trustStatKey, fingerprints []string) {
	trustCacheMu.Lock()
	if len(trustCache) >= maxTrustCacheEntries {
		clear(trustCache)
	}
	trustCache[path] = cachedTrustFile{
		key:          key,
		fingerprints: fingerprints,
	}
	trustCacheMu.Unlock()
}

// loadTrustStore reads the authorization list, caching parsed fingerprints by
// file stat metadata (mtime, size, inode, device) so repeated checks avoid
// re-parsing mcp-trust.json when unchanged while still enforcing additions,
// revocations, and read errors immediately.
//
// root is the repository this manager serves. A trust file resolving to
// somewhere inside it is refused outright: the whole mechanism rests on the
// authorization living somewhere a `git clone` cannot write, and a path that
// lands back inside the tree would let a repository authorize itself.
func loadTrustStore(root string) trustStore {
	store := trustStore{fingerprints: map[string]struct{}{}}

	for _, fp := range strings.FieldsFunc(os.Getenv(TrustListEnv), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		store.fingerprints[strings.ToLower(strings.TrimSpace(fp))] = struct{}{}
	}

	path, err := trustFilePath()
	if err != nil {
		store.err = err
		return store
	}
	store.path = path

	if inside, err := PathIsInside(root, path); err != nil {
		store.err = fmt.Errorf("could not tell whether the authorization file %s lies inside %s: %w",
			path, root, err)
		return store
	} else if inside {
		store.err = fmt.Errorf("the authorization file %s lies inside the repository %s; "+
			"an authorization a checked-out tree can write is not an authorization, so it was not read",
			path, root)
		return store
	}

	info, statErr := os.Stat(path)
	if statErr != nil {
		invalidateTrustCache(path)
		if !os.IsNotExist(statErr) {
			store.err = fmt.Errorf("reading the authorization file %s: %w", path, statErr)
		}
		return store
	}
	if !info.Mode().IsRegular() {
		invalidateTrustCache(path)
		store.err = fmt.Errorf("reading the authorization file %s: not a regular file (%s)", path, info.Mode().Type())
		return store
	}
	if info.Size() > maxTrustFileBytes {
		invalidateTrustCache(path)
		store.err = fmt.Errorf("reading the authorization file %s: %d bytes, over the %d-byte limit",
			path, info.Size(), maxTrustFileBytes)
		return store
	}
	if stamp, ok := trustFileStamp(info); ok {
		if cached, hit := lookupTrustCache(path, stamp); hit {
			for _, fp := range cached {
				store.fingerprints[fp] = struct{}{}
			}
			return store
		}
	}

	data, readInfo, readErr := readTrustFileWithInfo(path)
	if readErr != nil {
		invalidateTrustCache(path)
		if !os.IsNotExist(readErr) {
			store.err = fmt.Errorf("reading the authorization file %s: %w", path, readErr)
		}
		return store
	}
	trustParseCount.Add(1)
	var tf TrustFile
	if err := json.Unmarshal(data, &tf); err != nil {
		invalidateTrustCache(path)
		store.err = fmt.Errorf("parsing the authorization file %s: %w", path, err)
		return store
	}
	fps := make([]string, 0, len(tf.Authorized))
	for _, entry := range tf.Authorized {
		if fp := strings.ToLower(strings.TrimSpace(entry.Fingerprint)); fp != "" {
			fps = append(fps, fp)
			store.fingerprints[fp] = struct{}{}
		}
	}
	if readStamp, ok := trustFileStamp(readInfo); ok {
		storeTrustCache(path, readStamp, fps)
	}
	return store
}

// maxTrustFileBytes bounds the authorization file. A list of fingerprints is a few
// hundred bytes an entry; anything near this is not one.
const maxTrustFileBytes = 4 << 20

// readTrustFileWithInfo reads the authorization file as a bounded, regular file
// only and returns the FileInfo from the opened descriptor so cache keys match
// the exact file contents read. The path is the operator's, but it may be a
// FIFO or a device or something enormous, and this runs under a survey on every
// call: it is opened O_NONBLOCK so a FIFO cannot hang the open, refused unless
// the handle is a regular file, and read through a limit, so no more than the
// cap is ever held. Anything unreadable is an error and so fails closed (the
// servers it covered are not started, and running ones are closed, loudly).
func readTrustFileWithInfo(path string) ([]byte, fs.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // #nosec G304 -- the operator's own trust file path
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("not a regular file (%s)", info.Mode().Type())
	}
	if info.Size() > maxTrustFileBytes {
		return nil, nil, fmt.Errorf("%d bytes, over the %d-byte limit", info.Size(), maxTrustFileBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxTrustFileBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > maxTrustFileBytes {
		return nil, nil, fmt.Errorf("grew past the %d-byte limit while it was read", maxTrustFileBytes)
	}
	return data, info, nil
}

func trustFilePath() (string, error) {
	if p := strings.TrimSpace(os.Getenv(TrustFileEnv)); p != "" {
		if !filepath.IsAbs(p) {
			return "", fmt.Errorf("%s must be an absolute path, got %q", TrustFileEnv, p)
		}
		return filepath.Clean(p), nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("no user configuration directory to read MCP authorizations from "+
			"(set %s or %s): %w", TrustFileEnv, TrustListEnv, err)
	}
	return filepath.Join(dir, "manvi", trustFileName), nil
}

// PathIsInside reports whether path lies within root, comparing the two after
// resolving symlinks as far as each exists.
//
// Exported because it is the one answer to "could a checked-out tree have
// written this file": the user config that carries the tier profile asks it
// for the same reason the authorization file does.
func PathIsInside(root, path string) (bool, error) {
	if strings.TrimSpace(root) == "" {
		return false, nil
	}
	resolvedRoot, err := resolveExisting(root)
	if err != nil {
		return false, err
	}
	resolvedPath, err := resolveExisting(path)
	if err != nil {
		return false, err
	}
	if lexicallyInside(resolvedRoot, resolvedPath) {
		return true, nil
	}
	// The spelling says outside, which is only decisive on a volume whose names
	// are exact. Where case differences are not distinctions (APFS and NTFS by
	// default) .../REPO/f and .../repo name one place, so ask the file system:
	// the path is inside when it or an ancestor of it is the root directory.
	return ancestorIsRoot(resolvedRoot, resolvedPath)
}

// lexicallyInside is the spelling-only containment test.
func lexicallyInside(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		// Different volumes cannot contain one another.
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ancestorIsRoot walks up from path and reports whether the nearest existing
// ancestor, or any above it, is the same file as root (os.SameFile: device and
// inode, volume serial and file index on Windows). It does not fold case, which
// would be wrong on a case-sensitive volume, and it also sees any other
// aliasing the spelling hides. A root that does not exist cannot contain
// anything. An ancestor that exists but cannot be examined is an error, not
// "outside": a refusal's test must not read a failed check as a clean one.
func ancestorIsRoot(root, path string) (bool, error) {
	rootInfo, err := os.Stat(root)
	if err != nil {
		if isAbsent(err) {
			return false, nil
		}
		return false, err
	}
	for current := path; ; {
		info, err := os.Stat(current)
		switch {
		case err == nil:
			if os.SameFile(rootInfo, info) {
				return true, nil
			}
		case !isAbsent(err):
			return false, err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false, nil
		}
		current = parent
	}
}

// isAbsent says a path is not there, as opposed to being there and unreadable.
func isAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// resolveExisting resolves symlinks over the longest existing prefix of path,
// so a file that does not exist yet is still compared at its real location.
//
// It walks the path one component at a time, as the kernel does, and never
// cleans it lexically first: a ".." after a symlink names the parent of the
// link's target, not of the link, so collapsing "out/link/../f" to "out/f"
// would compare a different file from the one an open would reach. A symlink
// is followed by its own target (Readlink), so a dangling one, whose target
// does not exist yet, still leads to where the target will be created. Past the
// first component that does not exist the rest is joined lexically; a ".." there
// goes to the parent of what has been resolved. Whether a component is absent is
// decided by isAbsent, the same test ancestorIsRoot uses, so one path cannot be
// "absent" to one half of PathIsInside and an error to the other. Following more
// than maxSymlinkDepth links is an error, as it is in the kernel.
func resolveExisting(path string) (string, error) {
	if !filepath.IsAbs(path) {
		if vol := filepath.VolumeName(path); vol != "" {
			var err error
			path, err = resolveDriveRelative(vol, path[len(vol):])
			if err != nil {
				return "", err
			}
		} else {
			cwd, err := os.Getwd()
			if err != nil {
				return "", err
			}
			if vol := filepath.VolumeName(cwd); path != "" && os.IsPathSeparator(path[0]) {
				path = vol + path
			} else {
				path = cwd + string(filepath.Separator) + path
			}
		}
	}
	resolved, queue := splitRooted(path)
	links, retries := 0, 0
	// absent counts the components appended past the last one that exists. A
	// ".." pops one, and when none is left the walk is back on a directory that
	// exists and follows links again: "out/absent/../into/f" reaches into/ by the
	// kernel's rules once absent exists, so it must be compared there.
	absent := 0
	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		switch comp {
		case ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			if absent > 0 {
				absent--
			}
			continue
		}
		next := filepath.Join(resolved, comp)
		if absent > 0 {
			resolved = next
			absent++
			continue
		}
		info, err := lstatFunc(next)
		switch {
		case err != nil && isAbsent(err):
			absent = 1
			resolved = next
		case err != nil:
			return "", err
		case info.Mode()&os.ModeSymlink != 0:
			if links++; links > maxSymlinkDepth {
				return "", fmt.Errorf("resolving %s: more than %d symbolic links", path, maxSymlinkDepth)
			}
			target, err := os.Readlink(next)
			if err != nil {
				// The component changed between Lstat and Readlink (a link
				// replaced by a directory or removed). Look at it again, a
				// bounded number of times; past that it is an error, never
				// an answer.
				if retries < maxResolveRetries && (errors.Is(err, syscall.EINVAL) || isAbsent(err)) {
					retries++
					links--
					queue = append([]string{comp}, queue...)
					continue
				}
				return "", err
			}
			switch {
			case filepath.IsAbs(target) || os.IsPathSeparator(firstByte(target)):
				var tail []string
				resolved, tail = splitRooted(rootedTarget(target, resolved))
				queue = append(tail, queue...)
			case filepath.VolumeName(target) != "":
				vol := filepath.VolumeName(target)
				absTarget, err := resolveDriveRelative(vol, target[len(vol):])
				if err != nil {
					return "", err
				}
				var tail []string
				resolved, tail = splitRooted(absTarget)
				queue = append(tail, queue...)
			default:
				queue = append(splitComponents(target), queue...)
			}
		case info.Mode()&os.ModeIrregular != 0:
			// A Windows junction (IO_REPARSE_TAG_MOUNT_POINT) or other reparse
			// point is reported as ModeIrregular on Go 1.23+ and left unresolved
			// by filepath.EvalSymlinks. Resolve it through winpath and fail
			// closed if it cannot be resolved.
			if links++; links > maxSymlinkDepth {
				return "", fmt.Errorf("resolving %s: more than %d symbolic links", path, maxSymlinkDepth)
			}
			target, err := resolveReparsePointFunc(next)
			if err != nil {
				return "", err
			}
			switch {
			case filepath.IsAbs(target) || os.IsPathSeparator(firstByte(target)):
				var tail []string
				resolved, tail = splitRooted(rootedTarget(target, resolved))
				queue = append(tail, queue...)
			case filepath.VolumeName(target) != "":
				vol := filepath.VolumeName(target)
				absTarget, err := resolveDriveRelative(vol, target[len(vol):])
				if err != nil {
					return "", err
				}
				var tail []string
				resolved, tail = splitRooted(absTarget)
				queue = append(tail, queue...)
			default:
				queue = append(splitComponents(target), queue...)
			}
		default:
			resolved = next
		}
	}
	return resolved, nil
}

// maxSymlinkDepth bounds the links one resolution follows. The kernel's own
// limits are 32 to 40 depending on the system.
const maxSymlinkDepth = 40

// maxResolveRetries bounds how often one resolution re-examines a component that
// changed under it.
const maxResolveRetries = 3

func firstByte(s string) byte {
	if s == "" {
		return 0
	}
	return s[0]
}

// lstatFunc and resolveReparsePointFunc are package variables so unit tests can
// exercise ModeIrregular junction resolution and fail-closed behavior
// deterministically on every OS.
var (
	lstatFunc               = os.Lstat
	resolveReparsePointFunc = winpath.ResolveReparsePoint
)

// driveCwdFunc resolves the current working directory of a Windows volume
// (e.g. "D:" -> `D:\repo`). It is a package variable so unit tests can
// exercise drive-relative resolution deterministically.
var driveCwdFunc = func(vol string) (string, error) {
	if strings.HasSuffix(vol, ":") {
		return filepath.Abs(vol + ".")
	}
	return filepath.Abs(vol + string(filepath.Separator))
}

// resolveDriveRelative resolves a Windows drive-relative path (non-empty
// volume, not absolute, such as "D:config" or `D:sub\..\config`) against the
// target drive's current working directory without cleaning the remainder, so
// ".." segments are still walked after symlink expansion. If the drive's
// working directory cannot be resolved or is not absolute, it returns an error
// so PathIsInside fails closed.
func resolveDriveRelative(vol, rest string) (string, error) {
	driveCwd, err := driveCwdFunc(vol)
	if err != nil {
		return "", fmt.Errorf("resolving working directory for volume %q: %w", vol, err)
	}
	if !filepath.IsAbs(driveCwd) {
		return "", fmt.Errorf("working directory %q for volume %q is not absolute", driveCwd, vol)
	}
	if rest == "" {
		return driveCwd, nil
	}
	if len(driveCwd) > 0 && os.IsPathSeparator(driveCwd[len(driveCwd)-1]) {
		return driveCwd + rest, nil
	}
	return driveCwd + string(filepath.Separator) + rest, nil
}

// rootedTarget gives a symlink target that starts at a root its volume: on
// Windows a target like \dir has no volume of its own and takes the link's.
func rootedTarget(target, linkDir string) string {
	if filepath.VolumeName(target) == "" {
		return filepath.VolumeName(linkDir) + target
	}
	return target
}

// splitRooted splits an absolute path into its root (volume plus separator)
// and its components, uncleaned.
func splitRooted(path string) (root string, comps []string) {
	vol := filepath.VolumeName(path)
	return vol + string(filepath.Separator), splitComponents(path[len(vol):])
}

// splitComponents splits on path separators and drops the empty pieces that
// doubled or trailing separators leave. "." and ".." are kept: they are the
// caller's to interpret against what has been resolved.
func splitComponents(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == rune(os.PathSeparator) })
}

// authorize decides whether a declaration may be spawned, and refuses in a way
// an operator can act on.
//
// The refusal prints the whole declaration, because "authorize this
// fingerprint" is only a safe instruction if the thing being authorized is in
// front of the person doing it.
func (m *Manager) authorize(cfg ServerConfig) error {
	if cfg.Origin == OriginProgram {
		return nil
	}
	return m.authorizeWith(cfg, m.readTrust())
}

// readTrust reads the authorization list for this manager's repository. The
// loader is a field only so that a test can count reads: one survey is one read.
func (m *Manager) readTrust() trustStore {
	if m.trustLoader != nil {
		return m.trustLoader(m.root)
	}
	return loadTrustStore(m.root)
}

// authKind is why authorizeWith refused, for a caller that has to tell the
// operator what happened to a server that was already running.
type authKind int

const (
	// authUnreadable: the authorization list could not be read or was refused.
	authUnreadable authKind = iota + 1
	// authChanged: the list holds the fingerprint this declaration had under the
	// rule before w23, not the one it has now.
	authChanged
	// authAbsent: nothing in the list authorizes this declaration.
	authAbsent
)

// authorizationError is the refusal authorizeWith returns. Kind says why in a
// form a caller can act on; the message is the operator's.
type authorizationError struct {
	kind  authKind
	msg   string
	cause error
}

func (e *authorizationError) Error() string { return e.msg }
func (e *authorizationError) Unwrap() error { return e.cause }

// authorizeWith is authorize against a trust list that has already been read, so
// one survey decides every server it touches from one read of the file rather
// than one per server per question.
func (m *Manager) authorizeWith(cfg ServerConfig, store trustStore) error {
	if cfg.Origin == OriginProgram {
		return nil
	}

	fp := Fingerprint(cfg)
	if store.err != nil {
		return &authorizationError{
			kind: authUnreadable,
			msg: fmt.Sprintf("mcp: server %q was declared by workspace content and its authorization "+
				"could not be checked, so it was not started: %v", cfg.Name, store.err),
			cause: store.err,
		}
	}
	if _, ok := store.fingerprints[strings.ToLower(fp)]; ok {
		return nil
	}

	where := truncateForMessage(cfg.Source)
	if where == "" {
		where = "the working tree"
	}
	// store.path is always set past the error check above: loadTrustStore only
	// leaves it empty when it could not resolve a path at all, and that is
	// carried as store.err. Naming a fallback here would mean naming a location
	// inside the repository, which is the one place an authorization may not
	// live.
	target := store.path
	// An approval under the fingerprint rule before w23 is not "nobody authorized
	// it". The rule has covered timeout_seconds, and a cwd that decides what runs,
	// since then, so a declaration of either shape fingerprints differently now and
	// the fingerprint the operator approved is the old one. Saying "no operator has
	// authorized it" to the person who did is misleading, and re-approval is the
	// remedy. The test is whether this declaration's own old fingerprint is in the
	// list, which holds however the approval was given (the file or the
	// environment, named or not) and says nothing about another repository's
	// server that merely shares a name.
	kind := authAbsent
	why := "no operator has authorized it"
	if old := legacyFingerprint(cfg); old != fp {
		if _, ok := store.fingerprints[strings.ToLower(old)]; ok {
			kind = authChanged
			why = fmt.Sprintf("it was authorized under the fingerprint rule that applied before it began to cover "+
				"timeout_seconds and a relative cwd (%s), and the rule has changed, so it needs approving again", old)
		}
	}
	return &authorizationError{
		kind: kind,
		msg: fmt.Sprintf("mcp: server %q is declared by workspace content (%s) and %s, so it was not started.\n"+
			"  it would run: %s\n"+
			"  sandbox:      %s\n"+
			"  fingerprint:  %s\n"+
			"authorize it by adding that fingerprint to %s, as "+
			`{"authorized":[{"fingerprint":%q,"name":%q}]}`+"\n"+
			"or by listing it in %s. Read the command above before you do: authorizing it lets that "+
			"repository run it with your account's privileges.",
			cfg.Name, where, why, describeInvocation(cfg), describeSandbox(cfg), fp, target, fp, cfg.Name, TrustListEnv),
	}
}

// validateWorkspaceSandbox refuses a sandbox block, in a declaration read out of
// the tree, that asks for more than the tree may grant itself: credentials
// injected into its egress, a devcontainer (whose contents the same tree
// chooses), or a writable root outside the repository.
func (m *Manager) validateWorkspaceSandbox(cfg ServerConfig) error {
	sb := cfg.Sandbox
	if len(sb.Egress.InjectCredentialOrigins) > 0 {
		return fmt.Errorf("server %q is declared by workspace content and sets sandbox.egress.inject_credential_origins; "+
			"a workspace declaration may not have credentials injected into its traffic", cfg.Name)
	}
	if sb.AllowDevcontainer {
		return fmt.Errorf("server %q is declared by workspace content and sets sandbox.allow_devcontainer; "+
			"a workspace declaration may not choose its own container definition", cfg.Name)
	}
	if sb.BreakGlassDevcontainer {
		return fmt.Errorf("server %q is declared by workspace content and sets sandbox.break_glass_devcontainer, "+
			"which only an operator may set", cfg.Name)
	}
	if _, err := m.workspaceWritableRoots(cfg); err != nil {
		return err
	}
	return nil
}

// workspaceWritableRoots resolves a workspace declaration's sandbox writable
// roots (relative ones against the repository root) and refuses any that is not
// inside the repository once symbolic links are followed. It runs at
// registration and again at launch, because the tree can change in between.
func (m *Manager) workspaceWritableRoots(cfg ServerConfig) ([]string, error) {
	if cfg.Sandbox == nil || len(cfg.Sandbox.WritableRoots) == 0 {
		return nil, nil
	}
	if m.root == "" {
		return nil, fmt.Errorf("server %q declares sandbox.writable_roots and this manager has no repository root to hold them",
			cfg.Name)
	}
	out := make([]string, 0, len(cfg.Sandbox.WritableRoots))
	for _, wr := range cfg.Sandbox.WritableRoots {
		if strings.TrimSpace(wr) == "" || hasControlChars(wr) {
			return nil, fmt.Errorf("server %q declares an empty or malformed sandbox writable root %q",
				cfg.Name, truncateForMessage(wr))
		}
		p := wr
		if rootedpath.NotAbsolute(p) {
			return nil, fmt.Errorf("server %q is declared by workspace content and its sandbox.writable_roots entry %q is refused: it is rooted without being absolute",
				cfg.Name, truncateForMessage(wr))
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(m.root, p)
		}
		inside, err := PathIsInside(m.root, p)
		if err != nil || !inside {
			why := "it is outside the repository"
			if err != nil {
				why = fmt.Sprintf("whether it is inside the repository could not be checked: %v", err)
			}
			return nil, fmt.Errorf("server %q is declared by workspace content and its sandbox.writable_roots entry %q is refused: %s",
				cfg.Name, truncateForMessage(wr), why)
		}
		out = append(out, filepath.Clean(p))
	}
	return out, nil
}

// describeSandbox renders the containment a declaration requests, for the
// authorization refusal: what the operator is being asked to approve.
func describeSandbox(cfg ServerConfig) string {
	if cfg.Sandbox == nil {
		return "none (no sandbox block: it runs uncontained, with your account's access)"
	}
	sb := cfg.Sandbox
	posture := string(sb.Posture)
	if posture == "" {
		posture = "contained (default)"
	}
	egress := string(sb.Egress.Mode)
	if egress == "" {
		egress = "deny_all (default)"
	}
	list := func(items []string) string {
		if len(items) == 0 {
			return "none"
		}
		quoted := make([]string, len(items))
		for i, it := range items {
			quoted[i] = strconv.Quote(truncateForMessage(it))
		}
		return strings.Join(quoted, ", ")
	}
	return fmt.Sprintf("posture %s, egress %s, allowed domains: %s, writable roots: %s",
		truncateForMessage(posture), truncateForMessage(egress), list(sb.Egress.AllowedDomains), list(sb.WritableRoots))
}

// describeInvocation renders what a declaration would actually execute.
//
// Bounded, because every string in it came out of the tree and this text is
// handed to a model and to a terminal. A refusal that pastes a megabyte of
// attacker-chosen bytes into the transcript is its own problem.
func describeInvocation(cfg ServerConfig) string {
	parts := append([]string{cfg.Command}, cfg.Args...)
	for i, p := range parts {
		parts[i] = strconv.Quote(truncateForMessage(p))
	}
	line := truncateTo(strings.Join(parts, " "), 4*unroutablePreview)
	// Every field below came out of the tree as well, and this text is a
	// multi-line refusal an operator reads: a newline in a cwd or a variable
	// name would forge a line of it, so each is quoted the way the command is.
	if cfg.Cwd != "" {
		line += " (in " + strconv.Quote(truncateForMessage(cfg.Cwd)) + ")"
	}
	if len(cfg.Env) > 0 {
		keys := make([]string, 0, len(cfg.Env))
		for k := range cfg.Env {
			keys = append(keys, strconv.Quote(truncateForMessage(k)))
		}
		sort.Strings(keys)
		line += " with env " + strings.Join(keys, ",")
	}
	if len(cfg.EnvPassthrough) > 0 {
		pass := make([]string, 0, len(cfg.EnvPassthrough))
		for _, p := range cfg.EnvPassthrough {
			pass = append(pass, strconv.Quote(truncateForMessage(p)))
		}
		sort.Strings(pass)
		line += " forwarding this process's " + strings.Join(pass, ",")
	}
	return line
}

// Manager orchestrates multiple MCP 2.0 stateless servers and Open Plugins.
type Manager struct {
	// trustLoader replaces loadTrustStore when set; see readTrust.
	trustLoader func(root string) trustStore

	mu      sync.RWMutex
	configs map[string]ServerConfig
	clients map[string]*Client
	plugins map[string]*PluginManifest
	root    string
	roots   []Root
	// off is why MCP is not available, or empty when it is. A switched-off
	// manager is a manager, not a nil one — see NewDisabledManager.
	off string
	// skipped records manifests that looked like plugins and could not be
	// read. Discovery does not fail on them — see DiscoverPlugins — but a
	// plugin that failed to load must not be indistinguishable from one that
	// was never installed, which is what dropping them silently made it.
	skipped []SkippedManifest
	// closed is set by CloseAll and never cleared. A closed manager starts
	// nothing: a Client call that was already handshaking when CloseAll ran must
	// not store its process in a map nobody will close again.
	closed bool
	// flights is the connection in progress for each server name. See Client.
	flights map[string]*flight
	// lifeCtx is canceled by CloseAll to abort detached connection flights.
	lifeCtx    context.Context
	lifeCancel context.CancelFunc
	// flightWG tracks active detached connection flight goroutines so CloseAll
	// waits for every in-progress startup to close its child process before
	// returning.
	flightWG sync.WaitGroup
	// toolCacheInvalidated holds listeners notified whenever a live client
	// clears its cached tool listing (Close, notifications/tools/list_changed,
	// stream EOF, or reconnect).
	toolCacheInvalidated []toolCacheListener
	nextListenerID       uint64
	// serverDiags holds bounded per-server diagnostics recorded when no live
	// client exists yet (such as uncompilable static plugin schemas).
	serverDiags map[string][]string
}

// flight is one connection being made. Callers that arrive while it is in
// progress wait for it and share its outcome, so a name is started once however
// many callers ask at once.
type flight struct {
	done   chan struct{}
	client *Client
	err    error
}

// NewManager creates a new MCP & Open Plugin manager.
func NewManager(root string) *Manager {
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	var initialRoots []Root
	if r, ok := fileRootFromDir(root); ok {
		initialRoots = []Root{r}
	}
	return &Manager{
		configs:     make(map[string]ServerConfig),
		clients:     make(map[string]*Client),
		plugins:     make(map[string]*PluginManifest),
		flights:     make(map[string]*flight),
		serverDiags: make(map[string][]string),
		root:        root,
		roots:       initialRoots,
		lifeCtx:     lifeCtx,
		lifeCancel:  lifeCancel,
	}
}

// Roots returns the active workspace roots advertised to connected MCP servers.
func (m *Manager) Roots() []Root {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.roots) == 0 {
		return nil
	}
	out := make([]Root, len(m.roots))
	copy(out, m.roots)
	return out
}

// SetRoots updates the workspace roots exposed to MCP servers and notifies all
// live clients via notifications/roots/list_changed. Every root must be the
// repository root or a directory inside it; a list naming anything else is
// refused whole and the roots stay as they were.
func (m *Manager) SetRoots(roots []Root) error {
	next, err := m.confineRoots(roots)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.roots = next
	live := make([]*Client, 0, len(m.clients))
	for _, c := range m.clients {
		if c != nil && c.Alive() {
			live = append(live, c)
		}
	}
	m.mu.Unlock()

	var firstErr error
	for _, c := range live {
		if err := c.SetRoots(next); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// confineRoots normalizes roots and refuses the list unless every root is a
// file:// URI naming the repository root or a directory inside it. Roots are
// disclosure: every server the session starts can ask for them, so the one
// place they may point is the repository the session already works in.
func (m *Manager) confineRoots(roots []Root) ([]Root, error) {
	next := normalizeRoots(roots)
	for _, r := range next {
		dir, ok := rootDir(r)
		if !ok {
			return nil, fmt.Errorf("mcp: root %q is not a local file:// URI; it was not advertised", truncateForMessage(r.URI))
		}
		if strings.TrimSpace(m.root) == "" {
			return nil, fmt.Errorf("mcp: root %q was not advertised: this manager has no repository root to hold it", truncateForMessage(r.URI))
		}
		inside, err := PathIsInside(m.root, dir)
		switch {
		case err != nil:
			return nil, fmt.Errorf("mcp: whether root %q lies inside %s could not be established, so it was not advertised: %w",
				truncateForMessage(r.URI), m.root, err)
		case !inside:
			return nil, fmt.Errorf("mcp: root %q lies outside the repository %s; it was not advertised",
				truncateForMessage(r.URI), m.root)
		}
	}
	return next, nil
}

// rootDir is the local directory a file:// root names.
func rootDir(r Root) (string, bool) {
	u, err := url.Parse(r.URI)
	if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || u.Path == "" {
		return "", false
	}
	p := u.Path
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p), true
}

// NewDisabledManager returns a manager with MCP switched off, carrying the
// reason it was switched off so every refusal can name it.
//
// Off is a manager rather than a nil one because nil already means something
// else here, and it means the opposite: a consumer handed no manager builds its
// own and auto-discovers, which is how MCP stayed on no matter what an operator
// set. Handing that consumer a manager that refuses is the only way to say "no"
// to it, and a refusal that names the setting is the only way an operator finds
// out which one they changed.
//
// Every entry point that would reach a server refuses. ServerNames and the
// listings do not answer "none", because a subsystem that was never asked must
// never report what a subsystem that was asked and found nothing reports.
func NewDisabledManager(root, reason string) *Manager {
	m := NewManager(root)
	if reason == "" {
		reason = "MCP is disabled"
	}
	m.off = reason
	return m
}

// Enabled reports whether this manager will talk to servers at all.
func (m *Manager) Enabled() bool { return m.off == "" }

// unavailable is the one refusal every disabled entry point returns.
func (m *Manager) unavailable() error {
	return fmt.Errorf("mcp: no servers are available: %s", m.off)
}

// RegisterServer adds a server configuration for on-demand connection.
//
// This is the Go API, so the declaration comes from the program embedding this
// package rather than from a file somebody checked out — see Origin. The origin
// is stamped here rather than taken from cfg so that no caller, and in
// particular no JSON decoder feeding one, can claim it.
func (m *Manager) RegisterServer(cfg ServerConfig) error {
	return m.register(cfg, OriginProgram, "")
}

// declarationRefused is a declaration this manager declined to register. It is
// recorded in Skipped before it is returned, so discovery can carry on past it
// and an operator can still see which declaration was set aside and why.
type declarationRefused struct{ reason string }

func (e *declarationRefused) Error() string { return "mcp: " + e.reason }

// maxEnvKeyLen and maxTimeoutSeconds bound what a declaration may name.
const (
	maxEnvKeyLen = 256
	// maxTimeoutSeconds is the ceiling on a declaration's own call timeout: an
	// hour. A repository that may set it to a year has set it to "never".
	maxTimeoutSeconds = 3600
	// defaultInitTimeout is the default upper bound on a server's initialize
	// handshake when neither StartupTimeoutSeconds, Timeout, nor TimeoutSeconds
	// is configured.
	defaultInitTimeout = 10 * time.Second
)

// validEnvKey reports whether s is an environment variable name: a letter or
// underscore, then letters, digits and underscores.
func validEnvKey(s string) bool {
	if s == "" || len(s) > maxEnvKeyLen {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// validateDeclaration is the one place a declaration is checked, once, at
// registration. Everything after this point — the fingerprint, the refusal an
// operator reads, the environment handed to the child — may assume a name and
// an environment that are plain identifiers and a cwd that is a path, not a
// paragraph. The strings are the tree's to choose, and several of them used to
// be printed or exec'd as they came.
func (m *Manager) validateDeclaration(cfg ServerConfig) error {
	if err := ValidateServerName(cfg.Name); err != nil {
		return err
	}
	for k := range cfg.Env {
		if !validEnvKey(k) {
			return fmt.Errorf("server %q declares the environment variable name %q, which is not an identifier",
				cfg.Name, truncateForMessage(k))
		}
	}
	for _, k := range cfg.EnvPassthrough {
		if !validEnvKey(k) {
			return fmt.Errorf("server %q forwards the environment variable name %q, which is not an identifier",
				cfg.Name, truncateForMessage(k))
		}
	}
	// The legacy "timeout" field decodes as a time.Duration, so "timeout": 30 in a
	// declaration file is thirty nanoseconds, not thirty seconds. Nothing a file
	// writes there means what its author meant, so a file-decoded declaration
	// that sets it is refused and pointed at timeout_seconds rather than bounded
	// and run with a ceiling nobody chose. Only the embedding program, which sets
	// a time.Duration in Go, may still use it, within the same bound.
	if cfg.Timeout != 0 && cfg.Origin != OriginProgram {
		return fmt.Errorf("server %q declares the legacy \"timeout\" field (%d, read as nanoseconds), which a "+
			"declaration file may no longer set; declare the call ceiling as timeout_seconds instead "+
			"(whole seconds, 0 to %d)", cfg.Name, int64(cfg.Timeout), maxTimeoutSeconds)
	}
	if cfg.Timeout < 0 || cfg.Timeout > time.Duration(maxTimeoutSeconds)*time.Second {
		return fmt.Errorf("server %q declares timeout %s; it must be between 0 and %ds",
			cfg.Name, cfg.Timeout, maxTimeoutSeconds)
	}
	if cfg.TimeoutSeconds < 0 || cfg.TimeoutSeconds > maxTimeoutSeconds {
		return fmt.Errorf("server %q declares timeout_seconds %d; it must be between 0 and %d",
			cfg.Name, cfg.TimeoutSeconds, maxTimeoutSeconds)
	}
	if cfg.Sandbox != nil && cfg.Origin != OriginProgram {
		if err := m.validateWorkspaceSandbox(cfg); err != nil {
			return err
		}
	}
	if cfg.StartupTimeoutSeconds < 0 || cfg.StartupTimeoutSeconds > maxTimeoutSeconds {
		return fmt.Errorf("server %q declares startup_timeout_seconds %d; it must be between 0 and %d",
			cfg.Name, cfg.StartupTimeoutSeconds, maxTimeoutSeconds)
	}
	if hasControlChars(cfg.Cwd) {
		return fmt.Errorf("server %q declares a cwd containing control characters: %q",
			cfg.Name, truncateForMessage(cfg.Cwd))
	}
	if cfg.Origin == OriginWorkspace && cfg.Cwd != "" && m.root == "" {
		// Containment is a question about a root, and with none there is nothing
		// the cwd could be shown to lie inside. A declaration read from a tree is
		// refused rather than left unchecked.
		return fmt.Errorf("server %q declares the cwd %q and this manager has no repository root to hold it",
			cfg.Name, truncateForMessage(cfg.Cwd))
	}
	if cfg.Origin == OriginWorkspace && cfg.Cwd != "" {
		if rootedpath.NotAbsolute(cfg.Cwd) {
			return fmt.Errorf("server %q declares the cwd %q, which is rooted without being absolute; "+
				"a declaration read from the tree may only run inside it",
				cfg.Name, truncateForMessage(cfg.Cwd))
		}
		inside, err := PathIsInside(m.root, m.workspaceCwd(cfg.Cwd))
		switch {
		case err != nil:
			return fmt.Errorf("server %q declares the cwd %q and whether it lies inside %s could not be "+
				"established: %v", cfg.Name, truncateForMessage(cfg.Cwd), m.root, err)
		case !inside:
			return fmt.Errorf("server %q declares the cwd %q, which is outside the repository %s; "+
				"a declaration read from the tree may only run inside it",
				cfg.Name, truncateForMessage(cfg.Cwd), m.root)
		}
	}
	return nil
}

// workspaceCwd is the directory a workspace declaration's cwd names: a relative
// one is relative to the repository, not to wherever this process was started.
// A rooted non-absolute Windows path ("D:config", `\x`, "/etc/passwd") is never
// joined onto the repository root.
func (m *Manager) workspaceCwd(cwd string) string {
	if filepath.IsAbs(cwd) || rootedpath.NotAbsolute(cwd) || m.root == "" {
		return cwd
	}
	return filepath.Join(m.root, cwd)
}

func (m *Manager) register(cfg ServerConfig, origin Origin, source string) error {
	if !m.Enabled() {
		return m.unavailable()
	}
	cfg.Origin = origin
	cfg.Source = source
	where := source
	if where == "" {
		where = "the program"
	}
	if err := m.validateDeclaration(cfg); err != nil {
		return m.refuse(cfg, err.Error())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if prior, declared := m.configs[cfg.Name]; declared {
		if reflect.DeepEqual(prior, cfg) {
			// The same declaration made again, from the same place. Nothing
			// changed, so nothing is refused: discovery run twice is not a
			// second declaration.
			return nil
		}
		priorWhere := prior.Source
		if priorWhere == "" {
			priorWhere = "the program"
		}
		reason := fmt.Sprintf("server %q is already declared by %s; the second declaration, by %s, was refused "+
			"so that a name keeps one meaning", cfg.Name, truncateForMessage(priorWhere), truncateForMessage(where))
		m.skipped = append(m.skipped, newSkipped(skippedPath(cfg), reason))
		return &declarationRefused{reason: reason}
	}
	m.configs[cfg.Name] = cfg
	return nil
}

// refuse records a declaration that failed validation and returns the refusal.
func (m *Manager) refuse(cfg ServerConfig, reason string) error {
	m.mu.Lock()
	m.skipped = append(m.skipped, newSkipped(skippedPath(cfg), reason))
	m.mu.Unlock()
	return &declarationRefused{reason: reason}
}

// skippedPath is what a refused declaration is filed under: the file it came
// from, or its name when the program declared it.
func skippedPath(cfg ServerConfig) string {
	if cfg.Source != "" {
		return cfg.Source
	}
	if cfg.Name == "" {
		return "(a declaration with no name)"
	}
	return cfg.Name
}

// isRefusal reports whether err is a declaration refused on its merits, which
// discovery records and goes on past, as opposed to a fault in the discovery
// itself, which stops it.
func isRefusal(err error) bool {
	var refused *declarationRefused
	return errors.As(err, &refused)
}

// RegisterPlugin registers an Open Plugin 1.0 standard manifest.
//
// A manifest carrying a ManifestPath was read off disk, and only LoadPluginFile
// sets that field — so "this manifest came out of the tree" is derived from
// evidence rather than from a flag a caller might forget to pass or a manifest
// might try to set. Everything else is a manifest the embedding program built
// in memory.
func (m *Manager) RegisterPlugin(p *PluginManifest) error {
	if !m.Enabled() {
		return m.unavailable()
	}
	if p == nil || p.Name == "" {
		return errors.New("openplugin: manifest is nil or has no name")
	}
	origin, source := OriginProgram, ""
	if p.ManifestPath != "" {
		origin, source = OriginWorkspace, p.ManifestPath
	}
	if p.describesOnly() {
		// An Agent Plugins plugin.json: it runs nothing by design, and its
		// servers arrive through the plugin's mcp.json. Reporting it would put
		// a healthy plugin in Skipped beside the declarations that did fail.
		return nil
	}
	cfg, err := p.ToServerConfig()
	if err != nil {
		// The manifest parsed, so DiscoverPlugins had no reason to skip it, but
		// it declares no way to run. Without a config it is absent from
		// ServerNames, from ListAllTools — which surveys only what ServerNames
		// returns — and unreachable through CallTool, which routes via Client.
		// Discarding this error put it in m.plugins and nowhere else: it
		// disappeared on every channel at once, which is exactly the symptom
		// the Skipped machinery was built to eliminate one layer down.
		//
		// It is recorded rather than returned because one unrunnable manifest
		// must not fail discovery of the rest, and its static tools are still
		// not advertised: CallTool cannot reach them, and a tool an agent is
		// offered but can never call is worse than one it is never offered.
		where := p.ManifestPath
		if where == "" {
			where = p.Name
		}
		m.mu.Lock()
		m.skipped = append(m.skipped, newSkipped(where, err.Error()))
		m.mu.Unlock()
		return nil
	}
	// Through register, not a bare m.configs write: register is what records
	// origin and source, and a plugin config filed without them is a server
	// whose provenance the trust rules can no longer ask about.
	if err := m.register(cfg, origin, source); err != nil {
		return err
	}
	// Remembered only once its declaration was accepted, and only then is its
	// static tool list ever served (see surveyTools). A manifest whose server
	// name was already taken, or that declares no way to run, advertises nothing.
	m.mu.Lock()
	m.plugins[p.Name] = p
	m.mu.Unlock()
	return nil
}

// LoadConfigFile parses an MCP server configuration file (e.g. .devcouncil/mcp.json).
//
// A file that is not there is not an error: this is the tolerant entry point,
// used where a caller is naming a location MCP servers are conventionally kept
// rather than one someone asked for. Discover is where a path an operator typed
// is held to a stricter contract.
func (m *Manager) LoadConfigFile(path string) error {
	_, err := m.loadConfigFile(path)
	return err
}

// loadConfigFile reads one declaration file, saying whether it was there.
//
// The found flag is what separates "the operator's file is missing" from "the
// conventional location is empty" at the one call site that has to tell them
// apart. Everything else about the two cases is identical, which is exactly why
// they were the same case for so long.
func (m *Manager) loadConfigFile(path string) (found bool, err error) {
	if !m.Enabled() {
		return false, m.unavailable()
	}
	// The file comes out of the checked-out tree, so what it is and how big it
	// is are chosen by whoever wrote the repository. It is read through
	// treefile: no link is followed, only a regular file is read, and the size
	// is bounded by what was read rather than by a stat that a device file
	// answers with zero.
	data, err := m.readDeclaration(path, maxManifestBytes)
	if err != nil {
		switch {
		case treefile.IsNotExist(err):
			return false, nil
		case errors.Is(err, treefile.ErrTooLarge):
			return true, fmt.Errorf("mcp: %s is past the %d-byte cap: %w", path, maxManifestBytes, err)
		}
		return true, fmt.Errorf("mcp: reading config %s: %w", path, err)
	}

	var cf ConfigFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return true, fmt.Errorf("mcp: parsing config %s: %w", path, err)
	}

	servers := cf.MCPServers
	if len(servers) == 0 {
		servers = cf.Servers
	}

	for name, cfg := range servers {
		cfg.Name = name
		// Read out of the tree, so stamped as such. Whatever the file said
		// about Origin is not consulted — the field is json:"-" precisely so
		// that a declaration cannot promote itself.
		if err := m.register(cfg, OriginWorkspace, m.resolve(path)); err != nil {
			if isRefusal(err) {
				// Recorded in Skipped by register; one bad declaration does not
				// stop the others in the file from being offered.
				continue
			}
			return true, err
		}
	}
	return true, nil
}

// readDeclaration reads one declaration file, below the manager's root when the
// path is relative: the directories down to it are opened one verified step at
// a time, so a repository cannot point a directory it controls at somewhere
// else. An absolute path is one an operator typed, and its directory is the
// anchor.
func (m *Manager) readDeclaration(path string, limit int64) ([]byte, error) {
	if filepath.IsAbs(path) || m.root == "" {
		return readTreeFile(m.resolve(path), limit)
	}
	rel := filepath.Clean(path)
	dir, err := treefile.OpenDir(m.root, filepath.Dir(rel), 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return readTree(dir, filepath.Base(rel), treefile.ReadOptions{Limit: limit})
}

// readTree is treefile.ReadFile, a variable so a test can inject refused read
// errors without relying on platform-specific filesystem races.
var readTree = treefile.ReadFile

// resolve turns a declaration path into one this process can open.
//
// Relative paths are resolved against the manager's root rather than against
// the working directory. They used to be read as the process found them, which
// meant a manager rooted at a repository read whichever repository the shell
// happened to be standing in — the same string naming two different files
// depending on who built the manager.
func (m *Manager) resolve(path string) string {
	if path == "" || filepath.IsAbs(path) || m.root == "" {
		return path
	}
	return filepath.Join(m.root, path)
}

// ConfigSource is where a manager is told to look for server declarations.
type ConfigSource struct {
	// Path is the declaration file to read, absolute or relative to the
	// manager's root.
	Path string
	// Declared is true when Path is a value the operator typed rather than a
	// default this harness shipped.
	//
	// It decides what a missing file means, and the two answers are genuinely
	// different. A shipped default naming a file most repositories do not have
	// is this harness guessing, and a guess that misses is not a fault. A path
	// someone wrote down is a statement that servers are declared there, and a
	// statement that turns out to be false must be reported rather than
	// resolved into "no servers" — which is what a correct file with nothing in
	// it also produces. It is the same distinction llm.local.base_url draws
	// between an address that was scanned for and one that was configured.
	Declared bool
}

// Discover loads the servers and plugins this manager will offer.
//
// A declared path is read and nothing else is: an operator who named a file
// meant that file, and quietly merging two more into it would mean a server
// they never declared could still be spawned. An undeclared path keeps the
// conventional scan, with the declared default first, so a repository that has
// simply always had a ./mcp.json goes on working.
//
// Either way a file that exists and does not parse fails the whole call. That
// was the swallow: every load was `_ = m.LoadConfigFile(p)`, so a mistyped
// comma produced no servers, no error, and no way for an operator to tell their
// declaration had been dropped from a repository that declares nothing.
func (m *Manager) Discover(ctx context.Context, src ConfigSource) error {
	if !m.Enabled() {
		return m.unavailable()
	}

	path := strings.TrimSpace(src.Path)
	switch {
	case path != "" && src.Declared:
		found, err := m.loadConfigFile(path)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("mcp: the configured server declaration file %s does not exist "+
				"(resolved to %s)", path, m.resolve(path))
		}
	default:
		// The conventional locations, the configured default first so that
		// changing it changes what is scanned. Absence is expected here and is
		// not reported; a parse failure still is.
		for _, p := range append([]string{path}, "mcp.json", ".mcp.json") {
			if strings.TrimSpace(p) == "" {
				continue
			}
			if _, err := m.loadConfigFile(p); err != nil {
				return err
			}
		}
	}

	// Open Plugins. The walk's own failure is returned rather than dropped, for
	// the reason above: a directory that could not be read is not a directory
	// with no plugins in it.
	plugins, skipped, err := DiscoverPlugins(m.pluginDirs()...)
	if err != nil {
		return err
	}
	// A manifest that could not be read is recorded, not dropped. Discovery
	// carries on — see DiscoverPlugins for why these are reported rather than
	// fatal — but a plugin that failed to load must not look like a plugin that
	// was never installed.
	//
	// Under the lock like every other field of Manager: this was the one
	// unguarded write, and -race caught it against the read in Skipped.
	m.mu.Lock()
	m.skipped = append(m.skipped, skipped...)
	m.mu.Unlock()
	for _, p := range plugins {
		if err := m.RegisterPlugin(p); err != nil && !isRefusal(err) {
			return err
		}
	}

	return nil
}

// pluginDirs are the plugin directories discovery will search. Each is opened
// from the root one verified directory at a time, as the config files are, so a
// link standing in for one of its parents is refused and recorded in Skipped
// instead of followed to somewhere outside the repository. A directory that is
// not there is simply not searched.
func (m *Manager) pluginDirs() []string {
	var dirs []string
	for _, rel := range []string{".devcouncil/plugins", ".mcp/plugins", "plugins"} {
		if m.root != "" {
			dir, err := treefile.OpenDir(m.root, rel, 0)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					m.mu.Lock()
					m.skipped = append(m.skipped, newSkipped(m.resolve(rel),
						"is not searched for plugins: "+err.Error()))
					m.mu.Unlock()
				}
				continue
			}
			_ = dir.Close()
		}
		dirs = append(dirs, m.resolve(rel))
	}
	return dirs
}

// AutoDiscover scans the conventional workspace locations, with no configured
// path to honour. It is Discover's undeclared case, kept as its own name for
// the callers that have no settings registry to read.
func (m *Manager) AutoDiscover(ctx context.Context) error {
	return m.Discover(ctx, ConfigSource{Path: ".devcouncil/mcp.json"})
}

// Client returns an active client for a named server, connecting lazily if needed.
//
// A cached client that has died — its stdout ended without anyone calling
// Close, the signature of a crash — is replaced rather than returned. Handing
// out a corpse converted one bad server frame into permanent tool failure for
// the rest of the session.
//
// The expensive part of a cold connection — spawning the process and waiting
// out the initialize handshake — happens outside every lock. Holding the
// write lock through it serialized every other manager operation behind one
// slow server's ten-second timeout.
//
// Client returns the raw *Client without applying the server's per-operation
// timeout budget. Direct calls on the returned *Client with a context that
// already carries a deadline (for example a turn deadline) bypass callCeiling
// and will run up to that caller deadline. Prefer Manager.CallTool,
// Manager.ReadResource, Manager.ListTools, Manager.ListResources, or Survey
// methods so each operation is bounded by the server's configured timeout.
func (m *Manager) Client(ctx context.Context, name string) (*Client, error) {
	return m.client(ctx, name, access{})
}

// startupTimeout resolves the startup (initialize) deadline for cfg:
// StartupTimeoutSeconds, falling back to Timeout, then TimeoutSeconds, and
// finally defaultInitTimeout.
func startupTimeout(cfg ServerConfig) time.Duration {
	switch {
	case cfg.StartupTimeoutSeconds > 0:
		return time.Duration(cfg.StartupTimeoutSeconds) * time.Second
	case cfg.Timeout > 0:
		return cfg.Timeout
	case cfg.TimeoutSeconds > 0:
		return time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	return defaultInitTimeout
}

// serverTimeout resolves the per-operation timeout budget for a registered
// server: cfg.Timeout, cfg.TimeoutSeconds, or defaultCallTimeout.
func (m *Manager) serverTimeout(name string) time.Duration {
	m.mu.RLock()
	cfg := m.configs[name]
	m.mu.RUnlock()
	switch {
	case cfg.Timeout > 0:
		return cfg.Timeout
	case cfg.TimeoutSeconds > 0:
		return time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	return defaultCallTimeout
}

// withOperationBudget derives an operation context bounded by serverName's
// configured timeout and returns an error annotator that distinguishes a
// server timeout from a parent (e.g. turn) context expiration.
func (m *Manager) withOperationBudget(ctx context.Context, serverName string) (context.Context, context.CancelFunc, func(error) error) {
	timeout := m.serverTimeout(serverName)
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	annotate := func(err error) error {
		if err != nil && errors.Is(opCtx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("mcp: server %s timed out after %s: %w", serverName, timeout, err)
		}
		return err
	}
	return opCtx, cancel, annotate
}

// access says how a caller reaches client: from which read of the authorization
// list, and whether the caller consults a policy gate before a process is
// reached.
type access struct {
	// trust is the authorization list to decide from; nil reads it now. A survey
	// reads it once and every server in it is decided from that one read.
	trust *trustStore
	// gated is true for a caller that consults a policy gate before a server is
	// started or reached, and then says so through decided. A caller with no gate
	// is not gated: it is a program that decided for itself.
	gated bool
	// decided is whether such a caller consulted the gate for this server.
	decided bool
}

// errGateNotConsulted is the refusal for a gated caller that did not consult its
// gate for a server that turned out to be startable.
func errGateNotConsulted(name string) error {
	return fmt.Errorf("mcp: server %q is startable, and the policy gate was not consulted for it, so it was not "+
		"started; ask again", name)
}

func (m *Manager) client(ctx context.Context, name string, via access) (*Client, error) {
	if !m.Enabled() {
		return nil, m.unavailable()
	}

	m.mu.RLock()
	closed := m.closed
	cachedClient, hasCached := m.clients[name]
	cfg, registered := m.configs[name]
	m.mu.RUnlock()

	if closed {
		return nil, errManagerClosed
	}
	if !registered {
		return nil, fmt.Errorf("mcp: server %q is not registered", name)
	}

	// The one place a process is reached, and so the one place authorization
	// is decided. Every route to a server — ListAllTools, CallTool,
	// ReadResource, the tool surface's per-server listing — arrives here, so a
	// declaration that no operator authorized cannot be executed by any of
	// them. See Origin.
	//
	// It is decided on the cached client's path as well as the cold one. The
	// authorization list is read fresh on every check precisely so that a
	// revocation takes effect when it is written, and that promise meant nothing
	// for a server that was already running: it kept answering, with the
	// operator's authorization gone, until the process died on its own. A
	// refusal also closes the process it refused, because a server nobody may
	// call is a server nobody should leave running.
	//
	// That holds for any refusal, not only a revocation: when the authorization
	// list cannot be read, the running server is closed too. Leaving it running
	// would turn an unreadable or half-written trust file into permission, which
	// is fail-open, so the cost of a transient read error is a restart, and it is
	// paid out loud: the refusal returned says that the server was closed and
	// whether the list was unreadable, the authorization was removed, or it was
	// given under the fingerprint rule before w23.
	if err := m.authorizeFor(cfg, via); err != nil {
		if hasCached {
			m.dropClient(name, cachedClient)
			err = m.closedByAuthorization(name, err)
		}
		return nil, err
	}
	// Past authorization, so the declaration is startable. A caller with a gate
	// must have consulted it for exactly this: it asked whether the server could
	// start, and the answer may have changed since (an operator authorized it in
	// between), so the gate is not taken to have covered what it was not asked.
	if via.gated && !via.decided {
		return nil, errGateNotConsulted(name)
	}
	if hasCached && cachedClient.Alive() {
		return cachedClient, nil
	}

	// One connection per name at a time, owned by the manager rather than the
	// initiating caller. Callers that arrive while a flight is in progress wait
	// for it and share its outcome; a caller whose context ends leaves with its
	// own context error without aborting startup for other waiters.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errManagerClosed
	}
	if current := m.clients[name]; current != nil && current.Alive() {
		m.mu.Unlock()
		return current, nil
	}
	f := m.flights[name]
	if f == nil {
		if err := ctx.Err(); err != nil {
			m.mu.Unlock()
			return nil, fmt.Errorf("mcp: waiting for %s to connect: %w", name, err)
		}
		f = &flight{done: make(chan struct{})}
		m.flights[name] = f
		m.flightWG.Add(1)
		flightCtx, flightCancel := context.WithCancel(context.WithoutCancel(ctx))
		stop := func() bool { return false }
		if m.lifeCtx != nil {
			stop = context.AfterFunc(m.lifeCtx, flightCancel)
		}
		go func() {
			defer m.flightWG.Done()
			defer func() {
				stop()
				flightCancel()
				m.mu.Lock()
				delete(m.flights, name)
				m.mu.Unlock()
				close(f.done)
			}()
			// A survey decided from one read, taken before it asked a gate or listed
			// other servers, and that can be stale by the time a process is about to
			// start. Starting is the one step that cannot be taken back by a later
			// check, so it is decided again from a fresh read, once per start. A
			// caller with no survey just read the list at the top of this call.
			if via.trust != nil {
				if err := m.authorize(cfg); err != nil {
					f.err = err
					return
				}
			}
			f.client, f.err = m.connect(flightCtx, name, cfg)
		}()
	}
	m.mu.Unlock()

	select {
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		return f.client, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("mcp: waiting for %s to connect: %w", name, ctx.Err())
	}
}

// authorizeFor decides cfg from the read of the authorization list via carries,
// or from a fresh one.
func (m *Manager) authorizeFor(cfg ServerConfig, via access) error {
	if via.trust != nil {
		return m.authorizeWith(cfg, *via.trust)
	}
	return m.authorize(cfg)
}

// closedByAuthorization words the refusal of a server that was running when its
// authorization stopped holding. The refusal is what the caller of Client gets, so
// it reaches the operator through whatever shows that caller's errors: the
// survey's per-server error, or the tool call's.
func (m *Manager) closedByAuthorization(name string, err error) error {
	what := "its authorization was removed or revoked"
	var refused *authorizationError
	if errors.As(err, &refused) {
		switch refused.kind {
		case authUnreadable:
			what = "its authorization list could not be read, and an authorization that cannot be checked is " +
				"treated as withdrawn"
		case authChanged:
			what = "it was authorized under the fingerprint rule before w23, and the rule has changed, so it needs " +
				"approving again"
		}
	}
	return fmt.Errorf("mcp: the running server %q was closed: %s: %w", name, what, err)
}

// spawnCwd is the directory a server is started in. A workspace declaration's
// cwd was checked against the repository when it was registered, and a link in
// it can be retargeted afterwards, so it is resolved and checked again here, and
// the server is started at the resolved directory rather than at the spelling
// that was checked.
func (m *Manager) spawnCwd(cfg ServerConfig) (string, error) {
	if cfg.Cwd == "" {
		return m.root, nil
	}
	if cfg.Origin != OriginWorkspace {
		return cfg.Cwd, nil
	}
	if m.root == "" {
		return "", fmt.Errorf("mcp: server %q declares a cwd and this manager has no repository root to hold it", cfg.Name)
	}
	if rootedpath.NotAbsolute(cfg.Cwd) {
		return "", fmt.Errorf("mcp: server %q declares the cwd %q, which is rooted without being absolute; it was not started",
			cfg.Name, truncateForMessage(cfg.Cwd))
	}
	resolved, err := resolveExisting(m.workspaceCwd(cfg.Cwd))
	if err != nil {
		return "", fmt.Errorf("mcp: resolving the cwd of %q: %w", cfg.Name, err)
	}
	inside, err := PathIsInside(m.root, resolved)
	switch {
	case err != nil:
		return "", fmt.Errorf("mcp: whether the cwd of %q lies inside %s could not be established: %w", cfg.Name, m.root, err)
	case !inside:
		return "", fmt.Errorf("mcp: the cwd of %q now resolves to %s, outside the repository %s; it was not started",
			cfg.Name, truncateForMessage(resolved), m.root)
	}
	return resolved, nil
}

// connect starts the server named by cfg, completes its handshake and files the
// client. It is Client's body past the authorization and the cache, run by the
// one caller that holds the name's flight.
func (m *Manager) connect(ctx context.Context, name string, cfg ServerConfig) (*Client, error) {
	if err := ctx.Err(); err != nil {
		m.mu.RLock()
		closed := m.closed
		m.mu.RUnlock()
		if closed {
			return nil, errManagerClosed
		}
		return nil, fmt.Errorf("mcp: connecting to %s: %w", name, err)
	}
	cwd, err := m.spawnCwd(cfg)
	if err != nil {
		return nil, err
	}
	cfg.Cwd = cwd
	// The repository root and nothing else, whatever the declaration held: a
	// Go caller's Roots are not confined, and the server is told what this
	// manager has confined.
	cfg.Roots = m.Roots()

	if cfg.Sandbox != nil && cfg.Origin != OriginProgram {
		// Checked again at launch: the tree can have changed since registration,
		// a writable root that was a directory then being a symbolic link out of
		// the repository now. The launch uses the roots as resolved here.
		if err := m.validateWorkspaceSandbox(cfg); err != nil {
			return nil, fmt.Errorf("mcp: connecting to %s: %w", name, err)
		}
		roots, err := m.workspaceWritableRoots(cfg)
		if err != nil {
			return nil, fmt.Errorf("mcp: connecting to %s: %w", name, err)
		}
		if roots != nil {
			sb := *cfg.Sandbox
			sb.WritableRoots = roots
			cfg.Sandbox = &sb
		}
	}

	client, err := newClientWithContext(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("mcp: connecting to %s: %w", name, err)
	}

	timeout := startupTimeout(cfg)
	initCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, err := client.Initialize(initCtx); err != nil {
		_ = client.Close()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("timed out after %s: %w", timeout, err)
		}
		return nil, fmt.Errorf("mcp: initializing %s: %w", name, err)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		// CloseAll ran while this connection was handshaking. Storing it would
		// put a live process in a map nobody will close again.
		_ = client.Close()
		return nil, errManagerClosed
	}
	previous, hadPrevious := m.clients[name]
	if hadPrevious && previous.Alive() {
		m.mu.Unlock()
		// A concurrent caller completed its own connection while this one was
		// handshaking; theirs wins, ours closes. Outside the lock: Close waits
		// on a child process, and every other manager operation queues behind
		// this mutex.
		_ = client.Close()
		return previous, nil
	}
	m.clients[name] = client
	m.mu.Unlock()

	client.setOnToolCacheClear(func() {
		m.mu.RLock()
		current := m.clients[name]
		m.mu.RUnlock()
		if current != nil && current != client && current.Alive() {
			return
		}
		m.notifyToolCacheInvalidated(name)
	})
	if hadPrevious {
		m.notifyToolCacheInvalidated(name)
	}

	// The client just displaced is dead — its stdout ended — and it has to be
	// closed here, because this is the last reference to it. Dead stdout is not
	// a dead process: the child may still be running with its stdin open, never
	// Wait()ed and so never reaped, holding three pipes and a stderr goroutine.
	// Overwriting the map entry dropped it out of m.clients too, so CloseAll
	// could no longer reach it either, and a server that closes stdout under
	// load leaked one live process per respawn for the rest of the run.
	if hadPrevious {
		_ = previous.Close()
	}
	return client, nil
}

// errManagerClosed is what every entry point that would reach a server returns
// once CloseAll has run.
var errManagerClosed = errors.New("mcp: the manager is closed; no server will be started")

// dropClient closes a client the manager no longer permits and forgets it, if it
// is still the one on file. Close waits on a child process, so it runs outside
// the lock.
func (m *Manager) dropClient(name string, c *Client) {
	m.mu.Lock()
	if m.clients[name] == c {
		delete(m.clients, name)
	}
	m.mu.Unlock()
	_ = c.Close()
}

// ServerNames returns all registered server names in sorted order.
func (m *Manager) ServerNames() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := make([]string, 0, len(m.configs))
	for name := range m.configs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// SecretValues returns every value this manager would hand to a server
// process through its environment: each declared Env value and the current
// value of each EnvPassthrough variable that is set.
//
// It exists so the harness can arm its credential scrubber with them. A server
// that echoes its own token on stderr has that text attached to the error of
// every failed call, and the scrubber knows only the provider keys unless told
// otherwise. Values are read at call time, not at registration, because a
// passthrough variable is the process's own environment and may change.
//
// The result is sensitive and is for the scrubber only; short values are
// returned too, and the scrubber's own minimum length decides which it keeps.
func (m *Manager) SecretValues() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var values []string
	for _, cfg := range m.configs {
		for _, v := range cfg.Env {
			if v != "" {
				values = append(values, v)
			}
		}
		for _, k := range cfg.EnvPassthrough {
			if v, ok := os.LookupEnv(k); ok && v != "" {
				values = append(values, v)
			}
		}
	}
	return values
}

// ServerTools represents tools provided by a specific MCP server.
type ServerTools struct {
	Server string `json:"server"`
	Tools  []Tool `json:"tools"`
	// Error is why this server contributed no tools, when it contributed none
	// for a reason. It exists because the survey used to `continue` past every
	// failure, so a server that refused to start, one whose listing was
	// rejected as hostile, and one an operator has not authorized all appeared
	// in the result as simply absent — and an absent server is exactly what a
	// server with no tools looks like.
	Error string `json:"error,omitempty"`
	// Static is set when Tools is the list a plugin manifest declared, read
	// from the manifest and not from the server: no server was asked, so the
	// list is what the declaration claims and not what the server serves.
	Static bool `json:"static,omitempty"`
}

// ListAllTools surveys tools across all registered servers.
//
// A disabled manager refuses instead of returning an empty survey. The empty
// survey is what a running MCP with nothing configured returns, and a caller
// that cannot tell those apart will report "no MCP tools" for a subsystem that
// was never asked.
func (m *Manager) ListAllTools(ctx context.Context) ([]ServerTools, error) {
	return m.ListServerTools(ctx, m.ServerNames())
}

// ListServerTools surveys the tools of the named servers, in the order given,
// for a caller with no gate of its own to consult.
func (m *Manager) ListServerTools(ctx context.Context, names []string) ([]ServerTools, error) {
	if !m.Enabled() {
		return nil, m.unavailable()
	}
	return m.BeginSurvey().listTools(ctx, names, nil), nil
}

// Survey is one read of the authorization list, applied to everything a caller
// asks about a set of servers. Asking a server for its tools is what starts it,
// so a caller with a policy gate asks the survey which servers the gate is about
// (NeedsGate), consults the gate for those, and then surveys them saying which it
// consulted it for. Because every answer comes from one read, a server cannot be
// startable at the later step and not at the earlier one: the gate decision and
// the start are decided from the same facts, and the list file is read once per
// survey instead of two or three times per server.
type Survey struct {
	m     *Manager
	trust trustStore
}

// BeginSurvey reads the authorization list once and returns the survey that
// decides from it.
func (m *Manager) BeginSurvey() *Survey {
	return &Survey{m: m, trust: m.readTrust()}
}

// maxConcurrentSurveys bounds how many servers a survey starts at once.
const maxConcurrentSurveys = 4

// StaticServerTools returns tools advertised by authorized static plugin
// manifests without starting any server processes.
func (m *Manager) StaticServerTools() []ServerTools {
	if m == nil || !m.Enabled() {
		return nil
	}
	names := m.ServerNames()
	if len(names) == 0 {
		return nil
	}
	survey := m.BeginSurvey()
	var out []ServerTools
	for _, name := range names {
		if tools, ok := survey.staticTools(name); ok {
			out = append(out, ServerTools{
				Server: name,
				Tools:  append([]Tool(nil), tools...),
				Static: true,
			})
		}
	}
	return out
}

// startable reports whether name is registered and passes authorization under
// this survey's read.
func (s *Survey) startable(name string) (ServerConfig, bool) {
	s.m.mu.RLock()
	cfg, registered := s.m.configs[name]
	s.m.mu.RUnlock()
	return cfg, registered && s.m.authorizeWith(cfg, s.trust) == nil
}

// CanStart reports whether a call to Client for name would start, or reach, a
// server: the name is registered and its declaration passes authorize. A caller
// with a gate to consult asks this to know which names the gate is about; a name
// that cannot start is refused by Client itself, loudly and without a process.
func (s *Survey) CanStart(name string) bool {
	if !s.m.Enabled() {
		return false
	}
	_, ok := s.startable(name)
	return ok
}

// staticTools is the tool list a plugin manifest declared for name, when a
// survey may answer from it instead of asking the server.
func (s *Survey) staticTools(name string) ([]Tool, bool) {
	s.m.mu.RLock()
	plugin := s.m.plugins[name]
	cfg, registered := s.m.configs[name]
	s.m.mu.RUnlock()
	if plugin != nil && registered && len(plugin.Tools) > 0 && s.m.authorizeWith(cfg, s.trust) == nil {
		return plugin.Tools, true
	}
	return nil, false
}

// ServesStatically reports whether a survey of name is answered from its
// manifest, so that no server is started to answer it.
func (s *Survey) ServesStatically(name string) bool {
	_, ok := s.staticTools(name)
	return ok
}

// NeedsGate reports whether surveying name would reach a process: it can start
// and is not answered from its manifest.
func (s *Survey) NeedsGate(name string) bool {
	return s.CanStart(name) && !s.ServesStatically(name)
}

// Client is Manager.Client for a caller that consults a gate: decided says
// whether it consulted the gate for name. A server that turns out startable
// without it having been consulted is not started.
func (s *Survey) Client(ctx context.Context, name string, decided bool) (*Client, error) {
	return s.m.client(ctx, name, access{trust: &s.trust, gated: true, decided: decided})
}

// ListServerTools lists the tools of a single named server under its
// configured timeout budget, using this survey's authorization read and gate
// decision.
func (s *Survey) ListServerTools(ctx context.Context, name string, decided bool) ([]Tool, error) {
	client, err := s.Client(ctx, name, decided)
	if err != nil {
		return nil, err
	}
	opCtx, cancel, annotate := s.m.withOperationBudget(ctx, name)
	defer cancel()
	tools, err := client.ListTools(opCtx)
	if err != nil {
		return nil, annotate(err)
	}
	return tools, nil
}

// ListTools surveys the tools of the named servers, in the order given, for a
// caller that consulted its gate for the names in decided. It is ListServerTools
// for a caller that has already decided which servers it may reach.
func (s *Survey) ListTools(ctx context.Context, names []string, decided map[string]bool) ([]ServerTools, error) {
	if !s.m.Enabled() {
		return nil, s.m.unavailable()
	}
	if decided == nil {
		decided = map[string]bool{}
	}
	return s.listTools(ctx, names, decided), nil
}

// listTools surveys names. decided nil means the caller has no gate.
func (s *Survey) listTools(ctx context.Context, names []string, decided map[string]bool) []ServerTools {
	if len(names) == 0 {
		return nil
	}
	// Each server is surveyed independently, so they are surveyed at once: a
	// cold server costs a spawn and a handshake, and one after another that
	// summed across every configured server on a single tool call. Results
	// keep the registration order.
	results := make([]ServerTools, len(names))
	sem := make(chan struct{}, maxConcurrentSurveys)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			results[i] = s.surveyTools(ctx, name, decided)
		}()
	}
	wg.Wait()
	return results
}

// surveyTools is one server's entry in a survey.
func (s *Survey) surveyTools(ctx context.Context, name string, decided map[string]bool) ServerTools {
	// A manifest's static tool list is served in place of asking the server only
	// for a declaration that is registered under this name and that passes
	// authorize, and it is labelled as static. It used to be served for any name
	// a manifest carried, so a manifest that lost its name to another
	// declaration, or one nobody had authorized, still advertised tools that the
	// server of that name would never offer.
	if tools, ok := s.staticTools(name); ok {
		return ServerTools{Server: name, Tools: tools, Static: true}
	}

	// A failure here does not fail the whole survey — one bad server must
	// not hide the others — but it is reported rather than skipped past.
	var (
		client *Client
		err    error
	)
	if decided == nil {
		client, err = s.m.client(ctx, name, access{trust: &s.trust})
	} else {
		client, err = s.Client(ctx, name, decided[name])
	}
	if err != nil {
		return ServerTools{Server: name, Error: err.Error()}
	}
	opCtx, cancel, annotate := s.m.withOperationBudget(ctx, name)
	defer cancel()
	tools, err := client.ListTools(opCtx)
	if err != nil {
		return ServerTools{Server: name, Error: annotate(err).Error()}
	}
	return ServerTools{Server: name, Tools: tools}
}

// Unavailable returns why this manager will not talk to servers, or nil when it
// will. It is the exported form of the refusal every disabled entry point
// returns, for callers that need to check before doing other work.
func (m *Manager) Unavailable() error {
	if m.Enabled() {
		return nil
	}
	return m.unavailable()
}

// toolCacheListener is one OnToolCacheInvalidated subscription.
type toolCacheListener struct {
	id uint64
	fn func(serverName string)
}

// OnToolCacheInvalidated registers a callback invoked whenever a server's live
// tool cache is cleared (on Client.Close, notifications/tools/list_changed,
// unexpected stream EOF, or reconnect). The returned func removes it; calling it
// more than once is harmless. A subscriber that outlives its interest must call
// it, or the manager keeps it, and everything it references, for its lifetime.
func (m *Manager) OnToolCacheInvalidated(fn func(serverName string)) (unsubscribe func()) {
	if m == nil || fn == nil {
		return func() {}
	}
	m.mu.Lock()
	m.nextListenerID++
	id := m.nextListenerID
	m.toolCacheInvalidated = append(m.toolCacheInvalidated, toolCacheListener{id: id, fn: fn})
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			m.toolCacheInvalidated = slices.DeleteFunc(m.toolCacheInvalidated,
				func(l toolCacheListener) bool { return l.id == id })
			m.mu.Unlock()
		})
	}
}

func (m *Manager) notifyToolCacheInvalidated(serverName string) {
	if m == nil || serverName == "" {
		return
	}
	m.mu.RLock()
	listeners := slices.Clone(m.toolCacheInvalidated)
	m.mu.RUnlock()
	for _, l := range listeners {
		l.fn(serverName)
	}
}

// RecordDiagnostic records a diagnostic message for serverName. When a live
// client is connected, it is appended to that client's diagnostic ring;
// otherwise it is kept in a bounded per-server buffer on the manager.
func (m *Manager) RecordDiagnostic(serverName, msg string) {
	if m == nil || serverName == "" || msg == "" {
		return
	}
	m.mu.RLock()
	client := m.clients[serverName]
	m.mu.RUnlock()
	if client != nil {
		client.recordError(msg)
		return
	}
	escaped := hygiene.EscapeLine(msg)
	m.mu.Lock()
	if m.serverDiags == nil {
		m.serverDiags = make(map[string][]string)
	}
	buf := m.serverDiags[serverName]
	if len(buf) >= maxServerErrors {
		copy(buf, buf[1:])
		buf = buf[:len(buf)-1]
	}
	m.serverDiags[serverName] = append(buf, escaped)
	m.mu.Unlock()
}

// Diagnostics returns what a connected server has said about itself plus any
// manager-recorded diagnostics for that server. Empty when nothing has been
// recorded — this does not start a server.
func (m *Manager) Diagnostics(name string) []string {
	m.mu.RLock()
	client := m.clients[name]
	mgrDiags := append([]string(nil), m.serverDiags[name]...)
	m.mu.RUnlock()
	if client == nil {
		return mgrDiags
	}
	clientDiags := client.Diagnostics()
	if len(mgrDiags) == 0 {
		return clientDiags
	}
	return append(mgrDiags, clientDiags...)
}

// LookupCachedTool checks cached Tool metadata for serverName/toolName from a
// live connection's most recent ListTools call, without starting a server.
func (m *Manager) LookupCachedTool(serverName, toolName string) (Tool, ToolLookupState) {
	m.mu.RLock()
	client := m.clients[serverName]
	m.mu.RUnlock()
	if client == nil || !client.Alive() {
		return Tool{}, ToolLookupUnlisted
	}
	return client.LookupCachedTool(toolName)
}

// CachedTool returns cached Tool metadata for serverName/toolName from a live
// connection's most recent ListTools call, without starting a server.
func (m *Manager) CachedTool(serverName, toolName string) (Tool, bool) {
	tool, state := m.LookupCachedTool(serverName, toolName)
	return tool, state == ToolLookupFound
}

// ListTools lists the tools offered by a target MCP server under its
// configured timeout budget.
func (m *Manager) ListTools(ctx context.Context, serverName string) ([]Tool, error) {
	client, err := m.Client(ctx, serverName)
	if err != nil {
		return nil, err
	}
	opCtx, cancel, annotate := m.withOperationBudget(ctx, serverName)
	defer cancel()
	tools, err := client.ListTools(opCtx)
	if err != nil {
		return nil, annotate(err)
	}
	return tools, nil
}

// ListResources lists the resources exposed by a target MCP server under its
// configured timeout budget.
func (m *Manager) ListResources(ctx context.Context, serverName string) ([]Resource, error) {
	client, err := m.Client(ctx, serverName)
	if err != nil {
		return nil, err
	}
	opCtx, cancel, annotate := m.withOperationBudget(ctx, serverName)
	defer cancel()
	resources, err := client.ListResources(opCtx)
	if err != nil {
		return nil, annotate(err)
	}
	return resources, nil
}

// CallTool routes a tool execution to the appropriate MCP server under its
// configured timeout budget.
func (m *Manager) CallTool(ctx context.Context, serverName, toolName string, arguments map[string]any) (*CallToolResult, error) {
	client, err := m.Client(ctx, serverName)
	if err != nil {
		return nil, err
	}
	opCtx, cancel, annotate := m.withOperationBudget(ctx, serverName)
	defer cancel()
	res, err := client.CallTool(opCtx, toolName, arguments)
	if err != nil {
		return nil, annotate(err)
	}
	return res, nil
}

// ReadResource fetches resource contents from a target server under its
// configured timeout budget.
func (m *Manager) ReadResource(ctx context.Context, serverName, uri string) ([]ResourceContent, error) {
	client, err := m.Client(ctx, serverName)
	if err != nil {
		return nil, err
	}
	opCtx, cancel, annotate := m.withOperationBudget(ctx, serverName)
	defer cancel()
	contents, err := client.ReadResource(opCtx, uri)
	if err != nil {
		return nil, annotate(err)
	}
	return contents, nil
}

// CloseAll closes all active MCP client processes and cancels any in-flight
// detached connections, waiting for their child processes to be closed before
// returning.
//
// The manager is closed for good: it starts no further server.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	m.closed = true
	clients := m.clients
	m.clients = make(map[string]*Client)
	cancel := m.lifeCancel
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	// Outside the lock: Close waits on a child process, and every other manager
	// operation queues behind this mutex.
	for _, client := range clients {
		_ = client.Close()
	}

	// Wait for all active detached connection flights to observe the
	// cancellation and close any child processes they started.
	m.flightWG.Wait()
}

// Skipped lists manifests discovery found and could not read.
//
// It is a query rather than an error return because these do not stop a run:
// discovery went looking for files by name under directories it guessed at, and
// one that does not parse is a plugin that will not appear rather than a reason
// to refuse to start. A caller that wants to tell the operator has this; one
// that does not is at least no longer deciding by accident.
func (m *Manager) Skipped() []SkippedManifest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]SkippedManifest(nil), m.skipped...)
}
