package codingagent

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ClaudeBinaryVariable names the environment variable that selects the Claude
// executable. The serve host reads it; the refusal below names it so a person
// who hits the refusal is told what to change.
const ClaudeBinaryVariable = "MANVI_CLAUDE_BINARY"

// AgyBinaryVariable names the environment variable that selects the Antigravity
// CLI executable (`agy`).
const AgyBinaryVariable = "MANVI_AGY_BINARY"

// ClaudeWrapperError is the typed refusal for a configured Claude program that
// is not the CLI itself, or a launcher the kernel runs in place of it.
//
// The managed lane holds the Claude CLI to the process this host started: the
// session's own report of its pid has to equal the pid that was spawned. A
// script run directly keeps that pid (the kernel executes its interpreter in
// place), so an npm install's `#!/usr/bin/env node` launcher passes. A wrapper
// that runs the real CLI as a child (an account picker, an nvm or asdf shim)
// does not: the CLI reports a pid the host never started, and the run is
// refused only after it has begun. That check stays exactly as strict; this
// error states the same rule early, before any process exists.
type ClaudeWrapperError struct {
	// Path is the program as it was looked up; Resolved is where it led after
	// symlinks, and equals Path when it was not one.
	Path, Resolved string
	// Reason says what it is instead.
	Reason string
}

func (e *ClaudeWrapperError) Error() string {
	where := e.Path
	if e.Resolved != "" && e.Resolved != e.Path {
		where = e.Path + " (resolved to " + e.Resolved + ")"
	}
	return fmt.Sprintf("the configured claude at %s is %s; a wrapper that starts the CLI as a child process "+
		"fails Manvi's process-identity check. Set %s to the Claude Code executable "+
		"(for example the file under ~/.local/share/claude/versions/, or the npm cli.js-backed claude)",
		where, e.Reason, ClaudeBinaryVariable)
}

// AgyWrapperError is the typed refusal for a configured Antigravity (`agy`)
// program that is a shell wrapper rather than a native binary or runtime script.
type AgyWrapperError struct {
	Path, Resolved string
	Reason         string
}

func (e *AgyWrapperError) Error() string {
	where := e.Path
	if e.Resolved != "" && e.Resolved != e.Path {
		where = e.Path + " (resolved to " + e.Resolved + ")"
	}
	return fmt.Sprintf("the configured agy at %s is %s; a wrapper that starts the CLI as a child process "+
		"leaves the process id Manvi records describing the wrapper, not the CLI (agy reports no pid to compare). "+
		"Set %s to the Antigravity CLI executable itself",
		where, e.Reason, AgyBinaryVariable)
}

// headBytes is how much of the file is read: a universal Mach-O header needs
// eight, a `#!` line has to fit in all of it, and a hostile file can inflate
// neither.
const headBytes = 256

// shimMaxBytes bounds how much of a shell shim is inspected when resolving a
// known version-manager shim (nvm, asdf, mise, volta).
const shimMaxBytes = 4096

// Interpreters of the CLI's own runtimes: a script they run in place is the
// CLI. Shells are the wrappers this check exists for.
var (
	cliRuntimes = map[string]bool{"node": true, "bun": true, "deno": true}
	shells      = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true, "csh": true, "tcsh": true}
)

// CheckLaunchableClaude reports whether program is a direct Claude Code image,
// runtime script, or verified version-manager shim rather than an untrusted
// shell wrapper.
func CheckLaunchableClaude(program string) error {
	_, err := resolveLaunchableClaude(program)
	return err
}

// ResolveLaunchableClaude verifies program and returns the direct Claude Code
// executable path to launch (resolving known nvm, asdf, mise, and volta shims
// to their underlying native binary or node/bun/deno entrypoint).
func ResolveLaunchableClaude(program string) (string, error) {
	return resolveLaunchableClaude(program)
}

// CheckLaunchableAgy reports whether program is a direct Antigravity CLI image,
// runtime script, or verified version-manager shim rather than an untrusted
// shell wrapper.
func CheckLaunchableAgy(program string) error {
	_, err := resolveLaunchableAgy(program)
	return err
}

// ResolveLaunchableAgy verifies program and returns the direct Antigravity CLI
// executable path to launch (resolving known nvm, asdf, mise, and volta shims
// to their underlying native binary or node/bun/deno entrypoint).
func ResolveLaunchableAgy(program string) (string, error) {
	return resolveLaunchableAgy(program)
}

func requireLaunchableClaude(program string) error {
	_, err := resolveLaunchableClaude(program)
	return err
}

func requireLaunchableAgy(program string) error {
	_, err := resolveLaunchableAgy(program)
	return err
}

func resolveLaunchableClaude(program string) (string, error) {
	return resolveLaunchableExecutable("Claude", program, true, func(resolved, reason string) error {
		return &ClaudeWrapperError{Path: program, Resolved: resolved, Reason: reason}
	})
}

func resolveLaunchableAgy(program string) (string, error) {
	return resolveLaunchableExecutable("Antigravity", program, true, func(resolved, reason string) error {
		return &AgyWrapperError{Path: program, Resolved: resolved, Reason: reason}
	})
}

// resolveLaunchableExecutable reads at most headBytes from the program and
// accepts a Mach-O, ELF or PE image, or a `#!` script whose interpreter is one
// of the CLI's runtimes. When allowShim is true, a recognized version-manager
// shim (nvm, asdf, mise, volta) whose file and parent directory are owner-owned
// and not group- or world-writable is statically resolved (never executed) to
// its underlying native binary or node/bun/deno entrypoint. Any unrecognized or
// writable shell wrapper is refused with makeRefusal.
func resolveLaunchableExecutable(label, program string, allowShim bool, makeRefusal func(resolved, reason string) error) (string, error) {
	resolved, err := filepath.EvalSymlinks(program)
	if err != nil {
		return "", fmt.Errorf("resolve managed %s executable: %w", label, err)
	}
	refuse := func(reason string) error {
		return makeRefusal(resolved, reason)
	}
	info, err := os.Stat(resolved) //nolint:gosec // inspect only: the path is the operator-configured provider executable, resolved above
	if err != nil {
		return "", fmt.Errorf("inspect managed %s executable: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return "", refuse("not a regular file")
	}
	if info.Mode().Perm()&0o111 == 0 && !executableWithoutMode() {
		return "", refuse("not marked executable")
	}
	file, err := openNonBlocking(resolved)
	if err != nil {
		return "", fmt.Errorf("open managed %s executable: %w", label, err)
	}
	defer func() { _ = file.Close() }()
	// A path swapped for a FIFO or device between the stat and the open is
	// caught here rather than read from.
	if opened, err := file.Stat(); err != nil || !opened.Mode().IsRegular() {
		return "", refuse("not a regular file")
	}
	head := make([]byte, headBytes)
	n, err := io.ReadFull(file, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read managed %s executable: %w", label, err)
	}
	head = head[:n]
	if nativeImage(head) {
		return resolved, nil
	}
	if !bytes.HasPrefix(head, []byte("#!")) {
		return "", refuse("neither a Mach-O, ELF or PE executable nor a script")
	}
	interpreter, ok := shebangInterpreter(head)
	switch {
	case !ok:
		return "", refuse("a script whose interpreter line Manvi cannot read")
	case cliRuntimes[interpreter]:
		return resolved, nil
	case shells[interpreter]:
		if allowShim {
			rest, _ := io.ReadAll(io.LimitReader(file, shimMaxBytes-int64(len(head))))
			script := append(append([]byte(nil), head...), rest...)
			if manager := detectVersionManagerShim(resolved, script); manager != "" {
				if problem := shimTrustProblem(resolved); problem != "" {
					return "", refuse(problem)
				}
				for _, cand := range versionManagerShimCandidates(manager, resolved, script) {
					target, cErr := resolveLaunchableExecutable(label, cand, false, makeRefusal)
					if cErr == nil {
						return target, nil
					}
				}
				return "", refuse("a " + manager + " shim whose underlying executable could not be resolved")
			}
		}
		return "", refuse("a shell wrapper (interpreter " + interpreter + ")")
	default:
		return "", refuse("a script run by " + interpreter + ", a launch shape Manvi cannot verify")
	}
}

// detectVersionManagerShim reports which known version manager ("nvm", "asdf",
// "mise", or "volta") owns resolved, or "" if it is an unrecognized shell script.
func detectVersionManagerShim(resolved string, script []byte) string {
	slash := filepath.ToSlash(resolved)
	text := string(script)

	if isUnderEnvSubdir(resolved, "VOLTA_HOME", "bin") ||
		strings.Contains(slash, "/.volta/bin/") ||
		strings.Contains(slash, "/volta/bin/") ||
		strings.Contains(text, "volta-shim") ||
		strings.Contains(text, "VOLTA_HOME") ||
		strings.Contains(text, "volta run") {
		return "volta"
	}
	if isUnderEnvSubdir(resolved, "MISE_DATA_DIR", "shims") ||
		strings.Contains(slash, "/mise/shims/") ||
		strings.Contains(text, "mise exec") ||
		strings.Contains(text, "mise x ") ||
		strings.Contains(text, "MISE_DATA_DIR") ||
		strings.Contains(text, "# mise shim") {
		return "mise"
	}
	if isUnderEnvSubdir(resolved, "ASDF_DATA_DIR", "shims") ||
		strings.Contains(slash, "/.asdf/shims/") ||
		strings.Contains(slash, "/asdf/shims/") ||
		strings.Contains(text, "asdf exec") ||
		strings.Contains(text, "ASDF_DATA_DIR") ||
		strings.Contains(text, "# asdf-plugin:") {
		return "asdf"
	}
	if isUnderEnvSubdir(resolved, "NVM_DIR", "") ||
		strings.Contains(slash, "/.nvm/") ||
		strings.Contains(slash, "/nvm/shims/") ||
		strings.Contains(slash, "/nvm/bin/") ||
		strings.Contains(text, "NVM_DIR") ||
		strings.Contains(text, "nvm.sh") ||
		strings.Contains(text, "nvm exec") {
		return "nvm"
	}
	return ""
}

func isUnderEnvSubdir(resolved, envKey, subdir string) bool {
	base := strings.TrimSpace(os.Getenv(envKey))
	if base == "" || !filepath.IsAbs(base) {
		return false
	}
	if realBase, err := filepath.EvalSymlinks(base); err == nil {
		base = realBase
	}
	wantDir := base
	if subdir != "" {
		wantDir = filepath.Join(base, subdir)
	}
	rel, err := filepath.Rel(wantDir, resolved)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func versionManagerShimCandidates(manager, shimPath string, script []byte) []string {
	var cands []string
	seen := make(map[string]bool)
	add := func(p string) {
		if p == "" || !filepath.IsAbs(p) {
			return
		}
		clean := filepath.Clean(p)
		if clean == shimPath || seen[clean] {
			return
		}
		seen[clean] = true
		cands = append(cands, clean)
	}

	// First honor any explicit absolute exec target inside the recognized shim.
	for _, target := range parseShimExecTargets(script) {
		add(target)
	}

	binName := filepath.Base(shimPath)
	home, _ := os.UserHomeDir()

	switch manager {
	case "volta":
		roots := versionManagerRoots("VOLTA_HOME", shimPath, "bin", filepath.Join(home, ".volta"))
		for _, root := range roots {
			// Check Volta's user bin metadata JSON if present.
			if raw, err := readSmallRegularFile(filepath.Join(root, "tools", "user", "bins", binName+".json"), 65536); err == nil {
				var meta struct {
					Package string `json:"package"`
				}
				if json.Unmarshal(raw, &meta) == nil && meta.Package != "" && !strings.Contains(meta.Package, "..") {
					add(filepath.Join(root, "tools", "image", "packages", meta.Package, "bin", binName))
					add(filepath.Join(root, "tools", "image", "packages", meta.Package, "node_modules", ".bin", binName))
				}
			}
			for _, pkg := range sortedDirNamesDesc(filepath.Join(root, "tools", "image", "packages")) {
				add(filepath.Join(root, "tools", "image", "packages", pkg, "bin", binName))
				add(filepath.Join(root, "tools", "image", "packages", pkg, "node_modules", ".bin", binName))
			}
			for _, ver := range sortedDirNamesDesc(filepath.Join(root, "tools", "image", "node")) {
				add(filepath.Join(root, "tools", "image", "node", ver, "bin", binName))
			}
		}

	case "asdf":
		roots := versionManagerRoots("ASDF_DATA_DIR", shimPath, "shims", filepath.Join(home, ".asdf"))
		for _, root := range roots {
			installsDir := filepath.Join(root, "installs")
			plugins := prioritizedPlugins(installsDir, binName, "nodejs")
			for _, plugin := range plugins {
				pluginDir := filepath.Join(installsDir, plugin)
				for _, ver := range sortedDirNamesDesc(pluginDir) {
					add(filepath.Join(pluginDir, ver, "bin", binName))
				}
			}
		}

	case "mise":
		defaultRoot := filepath.Join(home, ".local", "share", "mise")
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" && filepath.IsAbs(xdg) {
			defaultRoot = filepath.Join(xdg, "mise")
		}
		roots := versionManagerRoots("MISE_DATA_DIR", shimPath, "shims", defaultRoot)
		for _, root := range roots {
			installsDir := filepath.Join(root, "installs")
			plugins := prioritizedPlugins(installsDir, binName, "node")
			for _, plugin := range plugins {
				pluginDir := filepath.Join(installsDir, plugin)
				add(filepath.Join(pluginDir, "current", "bin", binName))
				for _, ver := range sortedDirNamesDesc(pluginDir) {
					add(filepath.Join(pluginDir, ver, "bin", binName))
				}
			}
		}

	case "nvm":
		roots := nvmRoots(shimPath, home)
		for _, root := range roots {
			add(filepath.Join(root, "current", "bin", binName))
			if raw, err := readSmallRegularFile(filepath.Join(root, "alias", "default"), 256); err == nil {
				ver := strings.TrimSpace(string(raw))
				if ver != "" && !strings.ContainsAny(ver, "/\\") && !strings.Contains(ver, "..") {
					add(filepath.Join(root, "versions", "node", ver, "bin", binName))
					if !strings.HasPrefix(ver, "v") {
						add(filepath.Join(root, "versions", "node", "v"+ver, "bin", binName))
					}
				}
			}
			for _, ver := range sortedDirNamesDesc(filepath.Join(root, "versions", "node")) {
				add(filepath.Join(root, "versions", "node", ver, "bin", binName))
			}
		}
	}

	return cands
}

func versionManagerRoots(envKey, shimPath, parentLeaf, fallback string) []string {
	var roots []string
	seen := make(map[string]bool)
	add := func(dir string) {
		if dir == "" || !filepath.IsAbs(dir) {
			return
		}
		clean := filepath.Clean(dir)
		if seen[clean] {
			return
		}
		seen[clean] = true
		roots = append(roots, clean)
	}
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" && filepath.IsAbs(v) {
		add(v)
	}
	shimDir := filepath.Dir(shimPath)
	if filepath.Base(shimDir) == parentLeaf {
		add(filepath.Dir(shimDir))
	}
	if fallback != "" && filepath.IsAbs(fallback) {
		add(fallback)
	}
	return roots
}

func nvmRoots(shimPath, home string) []string {
	var roots []string
	seen := make(map[string]bool)
	add := func(dir string) {
		if dir == "" || !filepath.IsAbs(dir) {
			return
		}
		clean := filepath.Clean(dir)
		if seen[clean] {
			return
		}
		seen[clean] = true
		roots = append(roots, clean)
	}
	if v := strings.TrimSpace(os.Getenv("NVM_DIR")); v != "" && filepath.IsAbs(v) {
		add(v)
	}
	for d := filepath.Dir(shimPath); ; {
		base := filepath.Base(d)
		if base == ".nvm" || base == "nvm" {
			add(d)
			break
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	if home != "" && filepath.IsAbs(home) {
		add(filepath.Join(home, ".nvm"))
	}
	return roots
}

func prioritizedPlugins(installsDir string, preferred ...string) []string {
	entries, err := os.ReadDir(installsDir)
	if err != nil {
		return nil
	}
	present := make(map[string]bool, len(entries))
	var others []string
	for _, e := range entries {
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			present[e.Name()] = true
		}
	}
	var ordered []string
	used := make(map[string]bool)
	for _, p := range preferred {
		if present[p] && !used[p] {
			ordered = append(ordered, p)
			used[p] = true
		}
	}
	for name := range present {
		if !used[name] {
			others = append(others, name)
		}
	}
	sort.Strings(others)
	return append(ordered, others...)
}

func sortedDirNamesDesc(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			names = append(names, e.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool { return names[i] > names[j] })
	return names
}

func parseShimExecTargets(script []byte) []string {
	var targets []string
	for _, line := range strings.Split(string(script), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		rest, ok := strings.CutPrefix(trimmed, "exec ")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		var token string
		if len(rest) > 0 && (rest[0] == '"' || rest[0] == '\'') {
			quote := rest[0]
			if end := strings.IndexByte(rest[1:], quote); end > 0 {
				token = rest[1 : 1+end]
			}
		} else {
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				token = fields[0]
			}
		}
		if token != "" && filepath.IsAbs(token) && !strings.ContainsAny(token, "$`\"'") {
			targets = append(targets, token)
		}
	}
	return targets
}

// shebangInterpreter names the program a `#!` line runs: the basename of the
// interpreter path, or for `env` the command it is asked to run, past its
// options (`-S`, `-i`, `-u NAME`) and NAME=value assignments. The line has to
// end inside the bytes read; a longer one is not parsed.
func shebangInterpreter(head []byte) (string, bool) {
	line, _, found := bytes.Cut(head[2:], []byte("\n"))
	if !found {
		return "", false
	}
	fields := strings.Fields(strings.TrimSuffix(string(line), "\r"))
	if len(fields) == 0 {
		return "", false
	}
	name := filepath.Base(fields[0])
	if name != "env" {
		return name, true
	}
	for i := 1; i < len(fields); i++ {
		f := fields[i]
		switch {
		case f == "-u" || f == "--unset" || f == "-C" || f == "--chdir":
			i++
		case strings.HasPrefix(f, "-") || strings.Contains(f, "="):
		default:
			return filepath.Base(f), true
		}
	}
	return "", false
}

// nativeImage recognises the headers of the executable formats the supported
// platforms load: ELF, PE ("MZ"), thin Mach-O in either byte order and either
// width, and a universal Mach-O.
func nativeImage(head []byte) bool {
	if len(head) >= 4 {
		switch binary.BigEndian.Uint32(head) {
		case 0x7f454c46, // ELF
			0xfeedface, 0xfeedfacf, 0xcefaedfe, 0xcffaedfe: // Mach-O
			return true
		case 0xcafebabe, 0xcafebabf:
			// A universal Mach-O shares its magic with a Java class file. The
			// next word is the architecture count there and the class-file
			// version (45 and up) in a class, so a small count is the tell.
			if len(head) >= 8 {
				count := binary.BigEndian.Uint32(head[4:8])
				return count >= 1 && count < 45
			}
			return false
		}
	}
	return len(head) >= 2 && head[0] == 'M' && head[1] == 'Z'
}
