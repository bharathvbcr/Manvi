// anthropic-account launches a command with one Anthropic organisation's API
// key in its environment.
//
// Prepaid credit lives in a Console organisation and cannot be pooled, so a
// machine with two funded organisations has two keys and must pick one per
// run. Every host that starts Manvi used to make that pick itself — a shell
// function, Blitztree, Vani — each reading one unnamed Keychain item and, in
// two of them, a workspace id that belonged to the other organisation. This is
// the one place the pick is made:
//
//	anthropic-account exec [--account NAME] [--repo DIR] [--no-fallback] [--credential-fd] [--keep-base-url] -- CMD [ARG...]
//	anthropic-account which [--account NAME] [--repo DIR] [--json]
//	anthropic-account list [--json]
//	anthropic-account doctor
//	anthropic-account version
//
// It puts the key into a child's environment. Manvi reads the same Keychain
// item itself when its environment has no Anthropic key, choosing the account
// by the same rules (package anthropicaccount holds them for both), so a
// launch through exec and a bare manvi bill the same organisation from the
// same directory. Keys stay in the login Keychain as
// anthropic-api-key-<name>; ~/.anthropic-accounts lists the names, the first
// being the default. exec replaces itself with CMD, so the key exists only in
// CMD's environment and is never printed. With --credential-fd (and
// --no-fallback) the key is not in CMD's environment at all: it is written to
// a pipe whose read end CMD inherits, named by MANVI_CREDENTIAL_FD, which a
// Manvi that reports accepts_credential_fd reads once at start.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// stampedVersion is the release stamp, set at link time:
//
//	go build -ldflags "-X main.stampedVersion=v1.2.3" ./cmd/anthropic-account
var stampedVersion string

// deps is everything run touches outside its arguments, so a test can drive
// a launch without a Keychain or replacing the test binary.
type deps struct {
	home     string
	cwd      string
	getenv   func(string) string
	environ  []string
	keychain keychain
	lookPath func(string) (string, error)
	execve   func(path string, argv, env []string) error
	// credentialFD hands payload to the exec'd program on a new inherited
	// descriptor and returns its number (credential fd v1); see fdpipe_unix.go.
	credentialFD func(payload []byte) (int, error)
	stdout       io.Writer
	stderr       io.Writer
}

func main() {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "anthropic-account:", err)
		os.Exit(1)
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "anthropic-account:", err)
		os.Exit(1)
	}
	name := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	os.Exit(run(os.Args[1:], deps{
		home:   home,
		cwd:    cwd,
		getenv: os.Getenv,
		// CMD's environment starts from childenv.Inherit() (keeping /usr/bin/security
		// free of provider credentials), restores non-Anthropic provider keys so
		// multi-provider runs and `manvi providers` launched through the `manvi()`
		// shell wrapper still see Gemini/xAI/local keys, and lets childEnv replace
		// only the Anthropic variables with the chosen account's.
		environ:      execBaseEnv(childenv.Inherit(), os.LookupEnv),
		keychain:     securityCLI{user: name, timeout: 2 * time.Minute},
		lookPath:     exec.LookPath,
		execve:       syscall.Exec,
		credentialFD: inheritablePipe,
		stdout:       os.Stdout,
		stderr:       os.Stderr,
	}))
}

const usage = `usage:
  anthropic-account exec [--account NAME] [--repo DIR] [--no-fallback] [--credential-fd] [--keep-base-url] -- CMD [ARG...]
  anthropic-account which [--account NAME] [--repo DIR] [--json]
  anthropic-account list [--json]
  anthropic-account doctor
  anthropic-account version`

// diag writes a diagnostic to a stream the launcher has no better place to
// report a failure on: the write that fails here is the one that would carry
// the failure, so the error is dropped by design.
func diag(w io.Writer, format string, a ...any) {
	_, _ = fmt.Fprintf(w, format, a...)
}

// printer writes a command's results and keeps the first write error, so a
// closed pipe or full disk turns the command's exit status non-zero instead of
// reading as a clean run with truncated output.
type printer struct {
	w   io.Writer
	err error
}

func (p *printer) printf(format string, a ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, a...)
	}
}

func run(args []string, d deps) int {
	if len(args) == 0 {
		diag(d.stderr, "%s\n", usage)
		return 2
	}
	var err error
	switch args[0] {
	case "exec":
		err = runExec(args[1:], d)
	case "which":
		err = runWhich(args[1:], d)
	case "list":
		err = runList(args[1:], d)
	case "doctor":
		err = runDoctor(args[1:], d)
	case "version", "--version":
		err = runVersion(args[1:], d)
	case "-h", "--help", "help":
		out := printer{w: d.stdout}
		out.printf("%s\n", usage)
		if out.err == nil {
			return 0
		}
		err = out.err
	default:
		diag(d.stderr, "anthropic-account: unknown command %q\n%s\n", args[0], usage)
		return 2
	}
	var usageErr *usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &usageErr):
		diag(d.stderr, "anthropic-account: %v\n%s\n", err, usage)
		return 2
	default:
		diag(d.stderr, "anthropic-account: %v\n", err)
		return 1
	}
}

type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

// selector holds the flags exec and which share.
type selector struct {
	account string
	repo    string
}

func (s *selector) bind(fs *flag.FlagSet) {
	fs.StringVar(&s.account, "account", "", "account name from ~/.anthropic-accounts")
	fs.StringVar(&s.repo, "repo", "", "directory to look for a .anthropic-account marker from (default: the working directory)")
}

func (s *selector) choose(d deps, withFallback bool) (selection, string, error) {
	accounts, path, err := loadRegistry(d.home)
	if err != nil {
		return selection{}, path, err
	}
	dir := s.repo
	if dir == "" {
		dir = d.cwd
	}
	sel, err := choose(accounts, s.account, d.getenv("ANTHROPIC_ACCOUNT"), dir, d.home, withFallback)
	return sel, path, err
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return &usageError{msg: fmt.Sprintf("%s: %v", fs.Name(), err)}
	}
	return nil
}

func runExec(args []string, d deps) error {
	fs := newFlagSet("exec")
	var sel selector
	sel.bind(fs)
	noFallback := fs.Bool("no-fallback", false, "do not hand the child a second organisation's key")
	credentialFD := fs.Bool("credential-fd", false, "hand the key to CMD (a Manvi that reports accepts_credential_fd) on an inherited descriptor named by MANVI_CREDENTIAL_FD instead of in its environment; needs --no-fallback")
	keepBaseURL := fs.Bool("keep-base-url", false, "pass an inherited ANTHROPIC_BASE_URL to the child (cleared by default, since it decides where the key is sent)")
	if err := parse(fs, args); err != nil {
		return err
	}
	argv := fs.Args()
	if len(argv) == 0 {
		return &usageError{msg: "exec: no command after --"}
	}
	if *credentialFD && !*noFallback {
		return &usageError{msg: "exec: --credential-fd carries one key, so it needs --no-fallback"}
	}
	names, err := anthropicEnvNames()
	if err != nil {
		return err
	}
	if *keepBaseURL {
		delete(names.strip, baseURLEnv)
	}
	chosen, _, err := sel.choose(d, !*noFallback)
	if err != nil {
		return err
	}
	key, err := readKey(d.keychain, chosen.Account)
	if err != nil {
		return err
	}
	var fallbackKey string
	if chosen.Fallback != nil {
		// A missing second key costs the failover, not the run: the chosen
		// account is fully usable, so this warns loudly and carries on.
		// `anthropic-account doctor` is where it fails.
		fallbackKey, err = readKey(d.keychain, *chosen.Fallback)
		if err != nil {
			diag(d.stderr, "anthropic-account: warning: no fallback key, continuing on %s alone: %v\n", chosen.Account.Name, err)
			fallbackKey = ""
		}
	}
	path, err := d.lookPath(argv[0])
	if err != nil {
		return fmt.Errorf("exec %s: %w", argv[0], err)
	}
	var env []string
	if *credentialFD {
		payload, err := json.Marshal(map[string]string{names.key: key})
		if err != nil {
			return errors.New("exec: cannot encode the credential")
		}
		fd, err := d.credentialFD(payload)
		if err != nil {
			return fmt.Errorf("exec: credential fd: %w", err)
		}
		env = childEnvViaFD(d.environ, names, chosen.Account, fd)
	} else {
		env = childEnv(d.environ, names, chosen.Account, key, chosen.Fallback, fallbackKey)
	}
	if err := d.execve(path, argv, env); err != nil {
		return fmt.Errorf("exec %s: %w", path, err)
	}
	return nil
}

type whichReport struct {
	Account  string   `json:"account"`
	Source   string   `json:"source"`
	Registry string   `json:"registry"`
	Fallback *account `json:"fallback"`
	// Workspace is reported for the chosen account only; it is not a secret.
	Workspace string `json:"workspace,omitempty"`
}

// runWhich answers "which organisation would this launch bill" without
// touching the Keychain, so a host can show it in its UI.
func runWhich(args []string, d deps) error {
	fs := newFlagSet("which")
	var sel selector
	sel.bind(fs)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return &usageError{msg: "which: unexpected arguments"}
	}
	chosen, path, err := sel.choose(d, true)
	if err != nil {
		return err
	}
	report := whichReport{
		Account:   chosen.Account.Name,
		Source:    chosen.Source,
		Registry:  path,
		Fallback:  chosen.Fallback,
		Workspace: chosen.Account.Workspace,
	}
	if *asJSON {
		return json.NewEncoder(d.stdout).Encode(report)
	}
	out := printer{w: d.stdout}
	out.printf("account    %s\nsource     %s\n", report.Account, report.Source)
	out.printf("workspace  %s\n", orNone(report.Workspace))
	if report.Fallback != nil {
		out.printf("fallback   %s\n", report.Fallback.Name)
	} else {
		out.printf("fallback   none\n")
	}
	return out.err
}

func runList(args []string, d deps) error {
	fs := newFlagSet("list")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return &usageError{msg: "list: unexpected arguments"}
	}
	accounts, _, err := loadRegistry(d.home)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(d.stdout).Encode(accounts)
	}
	out := printer{w: d.stdout}
	for i, a := range accounts {
		mark := ""
		if i == 0 {
			mark = "  (default)"
		}
		out.printf("%s  %s%s\n", a.Name, orNone(a.Workspace), mark)
	}
	return out.err
}

// runDoctor checks every listed account has its Keychain item, without
// reading any secret. Unlike exec it fails on a missing second key, because
// this is where a half-configured failover should surface.
func runDoctor(args []string, d deps) error {
	if len(args) > 0 {
		return &usageError{msg: "doctor: unexpected arguments"}
	}
	accounts, path, err := loadRegistry(d.home)
	if err != nil {
		return err
	}
	out := printer{w: d.stdout}
	out.printf("registry  %s (%d accounts)\n", path, len(accounts))
	missing := 0
	for _, a := range accounts {
		service := keychainPrefix + a.Name
		ok, err := d.keychain.has(service)
		switch {
		case err != nil:
			missing++
			out.printf("FAIL  %s  could not check %s: %v\n", a.Name, service, err)
		case !ok:
			missing++
			out.printf("FAIL  %s  no Keychain item %s\n", a.Name, service)
		default:
			out.printf("ok    %s  %s\n", a.Name, service)
		}
	}
	if missing > 0 {
		return fmt.Errorf("%d of %d accounts have no usable Keychain item", missing, len(accounts))
	}
	return out.err
}

func versionString() string {
	if v := strings.TrimSpace(stampedVersion); v != "" {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok && info != nil {
		if v := strings.TrimSpace(info.Main.Version); v != "" && v != "(devel)" {
			return v
		}
	}
	return "dev"
}

func runVersion(args []string, d deps) error {
	if len(args) > 0 {
		return &usageError{msg: "version: unexpected arguments"}
	}
	out := printer{w: d.stdout}
	out.printf("anthropic-account %s\n", versionString())
	return out.err
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
