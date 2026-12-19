package devcouncil

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/artifacts"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

const (
	// WorkspaceInherit runs the sub-agent in the parent's working tree (default).
	WorkspaceInherit = "inherit"
	// WorkspaceWorktree provisions an isolated git worktree with a stacked DevMap
	// seed so parallel mutating sub-agents never race on the parent checkout.
	WorkspaceWorktree = "worktree"

	worktreeProvisionTimeout = 60 * time.Second
	devmapSeedTimeout        = 30 * time.Second
)

var worktreeSeq atomic.Uint64

// WorkspaceLease describes an isolated git worktree provisioned for one child.
type WorkspaceLease struct {
	// Path is the canonical filesystem root of the provisioned worktree.
	Path string
	// ContainerDir is the private 0700 parent directory allocated for Path, if
	// created by GitWorktreeCoordinator in temp-dir layout. Empty for Waylode
	// named-branch worktrees under <root>/.gitpulse/worktrees/.
	ContainerDir string
	// Branch is the named git branch checked out in Path when provisioned under
	// the Waylode layout (`manvi/<slug>-...`), or empty for detached worktrees.
	Branch string
	// HeadSHA is the commit Path was branched or detached at when provisioned.
	HeadSHA string
	// DevmapSeeded reports whether `devmap seed --stacked` succeeded.
	DevmapSeeded bool
	// DevmapNote records why DevMap seeding was skipped or failed when
	// DevmapSeeded is false.
	DevmapNote string
}

// WorkspaceCoordinator provisions and reclaims isolated git worktrees for
// sub-agents dispatched with `workspace: "worktree"`.
type WorkspaceCoordinator interface {
	ProvisionWorktree(ctx context.Context, label string) (*WorkspaceLease, error)
	ReleaseWorktree(ctx context.Context, lease *WorkspaceLease, retainDirty bool) (retained bool, err error)
}

// GitWorktreeCoordinator provisions isolated git worktrees from Root and seeds
// each worktree's DevMap overlay via `devmap seed --stacked`.
//
// When WaylodeLayout is true, MANVI_WORKTREE_LAYOUT=waylode is set, or BaseDir
// is empty and `<Root>/.gitpulse/worktrees` exists, it provisions a named-branch
// worktree under `<Root>/.gitpulse/worktrees/manvi-<slug>-<pid>-<seq>` on branch
// `manvi/<slug>-<pid>-<seq>` so Waylode's collision radar and landing workflow
// see the sub-agent lane directly. Otherwise it uses an owner-only detached
// temporary directory under BaseDir (or os.TempDir()).
type GitWorktreeCoordinator struct {
	Root          string
	BaseDir       string
	DevmapBinary  string
	WaylodeLayout bool

	// gitMu serializes `git worktree add` and `git worktree remove`
	// against Root's shared `.git/worktrees` admin directory so an 8-way
	// concurrent fan-out never hits `.git/config.lock` contention or prunes a
	// sibling's half-initialized admin entry. Sub-agent turns and stacked DevMap
	// seeding run outside gitMu.
	gitMu sync.Mutex
}

func (c *GitWorktreeCoordinator) useWaylodeLayout() bool {
	if c.WaylodeLayout {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("MANVI_WORKTREE_LAYOUT")), "waylode") {
		return true
	}
	if strings.TrimSpace(c.BaseDir) != "" {
		return false
	}
	info, err := os.Stat(filepath.Join(c.Root, ".gitpulse", "worktrees"))
	return err == nil && info != nil && info.IsDir()
}

// ProvisionWorktree creates an isolated git worktree at Root's HEAD and seeds a
// zero-copy stacked DevMap lease when Root has an index and DevmapBinary is
// reachable.
func (c *GitWorktreeCoordinator) ProvisionWorktree(ctx context.Context, label string) (*WorkspaceLease, error) {
	if c == nil || strings.TrimSpace(c.Root) == "" {
		return nil, fmt.Errorf("workspace coordinator has no repository root configured")
	}
	provCtx, cancel := context.WithTimeout(ctx, worktreeProvisionTimeout)
	defer cancel()

	slug := sanitizeWorktreeSlug(label)
	seq := worktreeSeq.Add(1)

	var container, wtRaw, branch string
	if c.useWaylodeLayout() {
		wtBase := filepath.Join(c.Root, ".gitpulse", "worktrees")
		if err := os.MkdirAll(wtBase, 0o750); err != nil {
			return nil, fmt.Errorf("preparing Waylode worktrees directory: %w", err)
		}
		tag := fmt.Sprintf("%s-%d-%d", slug, os.Getpid(), seq)
		wtRaw = filepath.Join(wtBase, "manvi-"+tag)
		branch = "manvi/" + tag
	} else {
		var err error
		container, err = os.MkdirTemp(c.BaseDir, fmt.Sprintf("manvi-wt-%s-%d-", slug, seq))
		if err != nil {
			return nil, fmt.Errorf("allocating isolated worktree container: %w", err)
		}
		if err := os.Chmod(container, 0o700); err != nil { //nolint:gosec // G302: a directory needs its search bit, and 0700 is owner-only
			_ = os.RemoveAll(container)
			return nil, fmt.Errorf("securing isolated worktree container: %w", err)
		}
		wtRaw = filepath.Join(container, "checkout")
	}

	c.gitMu.Lock()
	headOut, headErr := runGit(provCtx, c.Root, "rev-parse", "--verify", "HEAD")
	var headSHA string
	var addErr error
	if headErr == nil {
		headSHA = strings.TrimSpace(headOut)
		addArgs := []string{"worktree", "add"}
		if gitSupportsRelativeWorktreePaths(provCtx, c.Root) {
			addArgs = append(addArgs, "--relative-paths")
		}
		if branch != "" {
			addArgs = append(addArgs, "-b", branch, wtRaw, headSHA)
		} else {
			addArgs = append(addArgs, "--detach", wtRaw, headSHA)
		}
		_, addErr = runGit(provCtx, c.Root, addArgs...)
	}
	c.gitMu.Unlock()

	if headErr != nil {
		if container != "" {
			_ = os.RemoveAll(container)
		}
		return nil, fmt.Errorf("cannot provision isolated worktree from %s (repository must have a committed HEAD): %w", c.Root, headErr)
	}
	if addErr != nil {
		if container != "" {
			_ = os.RemoveAll(container)
		}
		return nil, fmt.Errorf("git worktree add failed for %q: %w", label, addErr)
	}
	wtCanon := wtRaw
	if resolved, evalErr := filepath.EvalSymlinks(wtRaw); evalErr == nil {
		wtCanon = resolved
	}

	seeded, note := c.seedDevmapStacked(provCtx, wtCanon)
	return &WorkspaceLease{
		Path:         wtCanon,
		ContainerDir: container,
		Branch:       branch,
		HeadSHA:      headSHA,
		DevmapSeeded: seeded,
		DevmapNote:   note,
	}, nil
}

// ReleaseWorktree inspects the worktree for uncommitted or untracked changes or
// new commits relative to Lease.HeadSHA. When retainDirty is true and work
// exists in the worktree, the checkout (and its named branch, if any) is
// preserved so the parent, Waylode, or operator can inspect and integrate it;
// otherwise the worktree's registration, temporary branch, and container
// directory are removed. Registrations that are not this lease's are left alone.
func (c *GitWorktreeCoordinator) ReleaseWorktree(ctx context.Context, lease *WorkspaceLease, retainDirty bool) (bool, error) {
	if c == nil || lease == nil || strings.TrimSpace(lease.Path) == "" {
		return false, nil
	}
	relCtx, cancel := context.WithTimeout(ctx, worktreeProvisionTimeout)
	defer cancel()

	if retainDirty {
		dirty, checkErr := c.worktreeHasChanges(relCtx, lease)
		if checkErr != nil {
			// Fail closed toward preservation: if we cannot prove the worktree is
			// clean, never delete bytes a sub-agent may have written.
			return true, fmt.Errorf("preserving worktree %s because cleanliness check failed: %w", lease.Path, checkErr)
		}
		if dirty {
			return true, nil
		}
	}

	c.gitMu.Lock()
	// Only this lease's own registration is the release's to drop, and `worktree
	// remove` drops it. `worktree prune` is repository-wide: it would also forget
	// every registration of the operator's whose directory is missing for now (an
	// unmounted volume, a move in progress).
	_, removeErr := runGit(relCtx, c.Root, "worktree", "remove", "--force", lease.Path)
	var branchErr error
	if removeErr == nil && strings.TrimSpace(lease.Branch) != "" {
		_, branchErr = runGit(relCtx, c.Root, "branch", "-D", lease.Branch)
	}
	c.gitMu.Unlock()

	if lease.ContainerDir != "" {
		_ = os.RemoveAll(lease.ContainerDir)
	}
	if removeErr != nil {
		return false, fmt.Errorf("removing clean worktree %s: %w", lease.Path, removeErr)
	}
	if branchErr != nil {
		return false, fmt.Errorf("removing temporary worktree branch %s: %w", lease.Branch, branchErr)
	}
	return false, nil
}

func (c *GitWorktreeCoordinator) worktreeHasChanges(ctx context.Context, lease *WorkspaceLease) (bool, error) {
	porcelain, err := runGit(ctx, lease.Path, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return true, err
	}
	if porcelainHasUserChanges(porcelain) {
		return true, nil
	}
	if lease.HeadSHA != "" {
		curHead, headErr := runGit(ctx, lease.Path, "rev-parse", "--verify", "HEAD")
		if headErr != nil {
			return true, headErr
		}
		if strings.TrimSpace(curHead) != lease.HeadSHA {
			return true, nil
		}
	}
	return false, nil
}

func porcelainHasUserChanges(porcelain string) bool {
	entries := strings.Split(porcelain, "\x00")
	for _, rec := range entries {
		if rec == "" {
			continue
		}
		if len(rec) < 4 || rec[2] != ' ' {
			return true
		}
		xy := rec[:2]
		path := rec[3:]
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			// A rename or copy is a user change; the record that follows names
			// the origin and is not read.
			return true
		}
		if xy == "??" && isHarnessStateRelPath(path) {
			continue
		}
		return true
	}
	return false
}

func isHarnessStateRelPath(rel string) bool {
	clean := strings.TrimPrefix(filepath.ToSlash(rel), "./")
	return clean == ".devcouncil" || strings.HasPrefix(clean, ".devcouncil/") ||
		clean == ".devmap" || strings.HasPrefix(clean, ".devmap/") ||
		clean == ".gitpulse" || strings.HasPrefix(clean, ".gitpulse/")
}

func (c *GitWorktreeCoordinator) seedDevmapStacked(ctx context.Context, wtPath string) (bool, string) {
	if !hasParentDevmapIndex(c.Root) {
		return false, "parent checkout has no DevMap index to seed from"
	}
	bin := strings.TrimSpace(c.DevmapBinary)
	if bin == "" {
		return false, "no devmap binary configured"
	}
	resolvedBin, err := exec.LookPath(bin)
	if err != nil {
		return false, fmt.Sprintf("devmap binary %q not found: %v", bin, err)
	}

	res := runProc(ctx, procSpec{
		argv:        []string{resolvedBin, "seed", "--stacked", "--from", c.Root, "--json", wtPath},
		dir:         wtPath,
		env:         childenv.Inherit(),
		timeout:     devmapSeedTimeout,
		stdoutLimit: 64 << 10,
		stderrLimit: 64 << 10,
	})
	if res.timedOut {
		return false, fmt.Sprintf("devmap seed timed out after %s", devmapSeedTimeout)
	}
	if res.err != nil {
		detail := strings.TrimSpace(string(res.stderr))
		if detail == "" {
			detail = strings.TrimSpace(string(res.stdout))
		}
		if detail == "" {
			detail = res.err.Error()
		}
		return false, fmt.Sprintf("devmap seed failed: %s", detail)
	}
	return true, ""
}

func hasParentDevmapIndex(root string) bool {
	for _, state := range []string{".devcouncil", ".devmap"} {
		ci := filepath.Join(root, state, "codeintel")
		if info, err := os.Stat(filepath.Join(ci, "devmap.sqlite")); err == nil && !info.IsDir() {
			return true
		}
		if info, err := os.Stat(filepath.Join(ci, "stack_lease.json")); err == nil && !info.IsDir() {
			return true
		}
		if info, err := os.Stat(filepath.Join(ci, "base_store_ref.json")); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func sanitizeWorktreeSlug(raw string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
			if b.Len() >= 24 {
				break
			}
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "subagent"
	}
	return slug
}

func validateWorkspaceMode(coordinator WorkspaceCoordinator, raw string) (string, error) {
	mode := strings.TrimSpace(raw)
	if mode == "" {
		return "", nil
	}
	if coordinator == nil {
		return "", fmt.Errorf("%s", unimplementedWorkspace)
	}
	switch mode {
	case WorkspaceInherit:
		return WorkspaceInherit, nil
	case WorkspaceWorktree:
		return WorkspaceWorktree, nil
	default:
		return "", fmt.Errorf(
			"workspace %q is not supported: valid modes are %q (parent tree) or %q (isolated git worktree). Nothing was dispatched",
			mode, WorkspaceInherit, WorkspaceWorktree)
	}
}

// WorktreeDeps holds the per-worktree dependencies required to build an
// isolated child Registry via ForWorktree. Every root-scoped dependency
// (Root, Gate, Map, Grep, Artifacts/ArtifactsErr, MCP) must be explicitly
// supplied so a parent-rooted instance never leaks into a worktree child.
type WorktreeDeps struct {
	Root         string
	Gate         *gate.Gate
	Map          *devmap.Client
	Grep         *dcgrep.Client
	Artifacts    *artifacts.Store
	ArtifactsErr error
	MCP          *mcp.Manager
}

// ForWorktree builds a child Registry whose filesystem, git, policy gate,
// navigator, repository search, artifact store, and MCP manager are
// hermetically rooted at wt.Root, while sharing the parent's task/lease Store,
// role catalogue, instance manager, and secret scrubbers.
func (r *Registry) ForWorktree(wt WorktreeDeps) (*Registry, error) {
	if r == nil {
		return nil, fmt.Errorf("devcouncil: nil parent registry")
	}
	if strings.TrimSpace(wt.Root) == "" {
		return nil, fmt.Errorf("devcouncil: empty worktree root")
	}
	if wt.Gate == nil {
		return nil, fmt.Errorf("devcouncil: nil worktree gate")
	}
	if wt.Artifacts == nil && wt.ArtifactsErr == nil {
		return nil, fmt.Errorf("devcouncil: nil worktree artifact store")
	}
	if r.deps.Artifacts != nil && wt.Artifacts == r.deps.Artifacts {
		return nil, fmt.Errorf("devcouncil: worktree artifact store must not be shared with parent")
	}
	if wt.MCP == nil {
		return nil, fmt.Errorf("devcouncil: nil worktree MCP manager")
	}
	if r.deps.MCP != nil && wt.MCP == r.deps.MCP {
		return nil, fmt.Errorf("devcouncil: worktree MCP manager must not be shared with parent")
	}
	deps := r.deps
	deps.Root = wt.Root
	deps.Gate = wt.Gate
	deps.Map = wt.Map
	deps.Grep = wt.Grep
	deps.Artifacts = wt.Artifacts
	deps.ArtifactsErr = wt.ArtifactsErr
	deps.MCP = wt.MCP
	// Child registries never dispatch nested sub-agents (enforced structurally by
	// floor), so clear Workspaces and SubAgent on the child surface too.
	deps.SubAgent = nil
	deps.Workspaces = nil
	return New(deps)
}

// gitSupportsRelativeWorktreePaths reports whether the local git binary is 2.48
// or newer (the release that introduced `git worktree add --relative-paths`).
// Fails closed (false) if version detection fails or cannot be parsed.
func gitSupportsRelativeWorktreePaths(ctx context.Context, root string) bool {
	out, err := runGit(ctx, root, "--version")
	if err != nil {
		return false
	}
	major, minor, ok := parseGitMajorMinor(out)
	if !ok {
		return false
	}
	return major > 2 || (major == 2 && minor >= 48)
}

// parseGitMajorMinor parses major and minor version numbers from `git --version`
// output (e.g. "git version 2.48.0", "git version 2.39.3 (Apple Git-146)",
// "git version 2.48.1.windows.1").
func parseGitMajorMinor(raw string) (int, int, bool) {
	line := strings.TrimSpace(raw)
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	rest, ok := strings.CutPrefix(line, "git version ")
	if !ok {
		return 0, 0, false
	}
	fields := strings.FieldsFunc(rest, func(r rune) bool {
		return r < '0' || r > '9'
	})
	if len(fields) == 0 {
		return 0, 0, false
	}
	major, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, 0, false
	}
	minor := 0
	if len(fields) >= 2 {
		minor, err = strconv.Atoi(fields[1])
		if err != nil {
			return 0, 0, false
		}
	}
	return major, minor, true
}
