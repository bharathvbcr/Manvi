// Package shell runs real, offline manvi subcommands in a throwaway workspace
// and draws what they print, so a demo of the CLI shows true output.
//
// Nothing here is scripted: a segment is an argument list, and what appears on
// screen is what the binary answered. The workspace is a small fictional
// repository, and the child's environment is built from nothing, so no
// credential, account or real path of the person recording reaches the frame.
package shell

import "slices"

// Command is one CLI segment.
type Command struct {
	ID      string // "cli:check"
	Title   string
	Summary string
	Argv    []string
	// WantExit lists the exit statuses that mean the command did what the
	// segment says it does.
	WantExit []int
	// Covers is the clidocs command name the segment shows.
	Covers string

	// setup is run first, in the same workspace, and its output is not shown.
	// It is what lets a segment be opened on its own.
	setup [][]string
	// companion is a program beside manvi that the command cannot answer
	// without.
	companion string
}

// The companion programs a workspace looks for.
const (
	companionStore  = "dcstore"
	companionMap    = "devmap"
	companionSearch = "dcgrep"
	companionVerify = "dcverify"
)

// manvi's exit statuses for a refusal by policy: one a human may override, and
// one nobody may.
const (
	exitBlocked     = 6
	exitHardBlocked = 7
)

func ok(id, title, summary, covers string, argv ...string) Command {
	return Command{ID: "cli:" + id, Title: title, Summary: summary, Covers: covers, Argv: argv, WantExit: []int{0}}
}

func help(name, summary string) Command {
	return ok(name+"-help", "manvi "+name+" (help)", summary, name, name, "--help")
}

func exiting(c Command, codes ...int) Command {
	c.WantExit = codes
	return c
}

func needing(c Command, companion string, setup ...[]string) Command {
	c.companion = companion
	c.setup = setup
	return c
}

var grantGoMod = []string{"allow", "go.mod", "--reason", "dependency bump, reviewed by hand"}

// Commands returns every CLI segment, in the order a tour would show them. The
// caller owns the result.
func Commands() []Command {
	granted := ok("check-granted", "A granted write", "The same write after a human grant: allowed, and never reported as a clean pass.", "check", "check", "go.mod")
	granted.setup = [][]string{grantGoMod}

	return []Command{
		ok("help", "Every command", "The command list manvi prints.", "help", "help"),
		ok("version", "Which build", "Version, revision and toolchain of this binary.", "version", "version"),
		ok("version-json", "Which build, for hosts", "The same as JSON, with the credential variables no child process inherits.", "version", "version", "--json"),
		exiting(ok("doctor", "Doctor", "Configuration, companion programs and weakened gates. Gates are enforcing in this workspace.", "doctor", "doctor"), 0, 1),
		exiting(ok("gusset-check", "Glob engine check", "Whether the Rust policy engine is linked into this build.", "gusset-check", "gusset-check"), 0, 1),
		ok("flags", "Safety settings", "Each safety setting, its value and where it came from.", "flags", "flags"),
		ok("flags-set", "Moving a setting", "A human moves a safety setting for one process.", "flags", "flags", "set", "harness.posture", "strict"),

		ok("check", "Check: allowed", "Ask policy about a command before running it.", "check", "check", "--cmd", "git status"),
		exiting(ok("check-blocked", "Check: blocked", "A refusal a human may override, with the command that would do it. Exit status 6.", "check", "check", "--cmd", "git reset --hard"), exitBlocked),
		exiting(ok("check-hard", "Check: hard-blocked", "A rule no grant clears. Exit status 7.", "check", "check", "--cmd", "git push --force"), exitHardBlocked),
		exiting(ok("check-secret", "Check: secret file", "Secret paths are never writable. Exit status 7.", "check", "check", ".env"), exitHardBlocked),
		ok("allow", "Allow, with a reason", "A human override, recorded in the grant ledger with its reason and expiry.", "allow", grantGoMod...),
		granted,
		exiting(ok("allow-hard", "Allow cannot clear a hard rule", "The same override is refused for a secret file.", "allow", "allow", ".env", "--reason", "just this once"), 1),

		ok("tools", "Native tools", "The tools an agent can call, and whether each reads or writes.", "tools", "tools"),
		ok("tool", "Call a tool", "The same dispatch path an agent takes: ask whether a write would be allowed.", "tool", "tool", "devcouncil_policy_check_write", "--json", `{"path":".env"}`),
		ok("tool-git", "Call a tool: git status", "A read-only tool over the workspace repository.", "tool", "tool", "devcouncil_git_status", "--json", "{}"),
		needing(ok("lease", "Task leases", "Who holds which task.", "lease", "lease", "list"), companionStore),
		needing(ok("map-build", "Build the map", "Index the repository for navigation.", "map", "map", "build"), companionMap),
		needing(ok("map", "Map status", "How fresh the index is, and how permissive the scope rule is.", "map", "map", "status"), companionMap, []string{"map", "build"}),

		ok("agents", "Sub-agent roles", "Role, tier and model.", "agents", "agents"),
		ok("tiers", "Tier profile", "The model and effort each tier runs at, and where each came from.", "tiers", "tiers"),
		ok("providers", "Model providers", "Which providers have a credential. This workspace has none.", "providers", "providers"),
		ok("budget", "Hosted spend", "Spend against the configured caps.", "budget", "budget"),
		ok("use", "Cloud or local", "The one switch every app that runs manvi reads.", "use", "use"),
		ok("logs", "Durable log", "Where the serve log is kept.", "logs", "logs"),
		ok("demo", "Demo tours", "The recorded tours this build can play.", "demo", "demo", "tours"),
		ok("logo", "The mark", "The wordmark as a pipe receives it.", "logo", "logo"),

		help("sandbox", "Run a command or MCP server inside the sandbox."),
		help("run", "Drive one turn with no terminal. Running it needs a model."),
		help("review", "Review a commit range. Running it needs a model."),
		help("reflect", "Turn a finished session into a lesson. Running it needs a model."),
		help("probe", "Check a live wire contract. Running it makes a real request."),
		help("watch", "Render the event stream."),
		help("serve", "The long-running host protocol."),
		help("acp", "The long-running Agent Client Protocol server."),
		help("local", "Find local model servers. Running it scans this machine's ports."),
		help("account", "Choose an Anthropic account. Running it reads the Keychain."),
		help("issues", "Report open GitHub issues. Running it needs a signed-in gh."),
		help("pull", "Fast-forward the current branch. Running it contacts a remote."),
		help("push", "Push the current branch. Running it writes to a remote."),
	}
}

// Uncovered says, for each clidocs command no segment shows, why.
func Uncovered() map[string]string {
	return map[string]string{
		"tui": "full-screen and interactive; the view and overlay segments show it",
	}
}

// Lookup returns the segment with this id.
func Lookup(id string) (Command, bool) {
	all := Commands()
	i := slices.IndexFunc(all, func(c Command) bool { return c.ID == id })
	if i < 0 {
		return Command{}, false
	}
	return all[i], true
}
