package anthropicaccount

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
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// Keychain reads or checks an account's key. The real implementation is
// SecurityCLI (/usr/bin/security); tests substitute a map.
type Keychain interface {
	// Read returns the key, or ErrItemMissing.
	Read(service string) (string, error)
	// Has reports whether the item exists without reading the secret.
	Has(service string) (bool, error)
}

// CLIDeps is everything RunCLI touches outside its arguments, so tests can
// drive a launch without a Keychain or replacing the test binary.
type CLIDeps struct {
	// Program is the display prefix for usage and diagnostics (for example
	// "manvi account" or "anthropic-account").
	Program string
	// Version is what the version subcommand prints after Program.
	Version  string
	Home     string
	Cwd      string
	Getenv   func(string) string
	Environ  []string
	Keychain Keychain
	LookPath func(string) (string, error)
	Execve   func(path string, argv, env []string) error
	// CredentialFD hands payload to the exec'd program on a new inherited
	// descriptor and returns its number (credential fd v1).
	CredentialFD func(payload []byte) (int, error)
	// ReleaseCredentialFD closes a descriptor CredentialFD returned when the
	// exec it was made for fails, so the key does not stay readable in this
	// process. Nil when CredentialFD made nothing that needs closing.
	ReleaseCredentialFD func(fd int)
	Stdout              io.Writer
	Stderr              io.Writer
}

// WhichReport is the JSON payload emitted by `which --json`.
type WhichReport struct {
	Account  string   `json:"account"`
	Source   string   `json:"source"`
	Registry string   `json:"registry"`
	Fallback *Account `json:"fallback"`
	// Workspace is reported for the chosen account only; it is not a secret.
	Workspace string `json:"workspace,omitempty"`
}

type printer struct {
	w   io.Writer
	err error
}

type usageError struct{ msg string }

type selector struct {
	account string
	repo    string
}

func (p *printer) printf(format string, a ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, a...)
	}
}

func (e *usageError) Error() string { return e.msg }

func (s *selector) bind(fs *flag.FlagSet) {
	fs.StringVar(&s.account, "account", "", "account name from ~/.anthropic-accounts")
	fs.StringVar(&s.repo, "repo", "", "directory to look for a .anthropic-account marker from (default: the working directory)")
}

func (s *selector) choose(d CLIDeps, withFallback bool) (Selection, string, error) {
	accounts, path, err := LoadRegistry(d.Home)
	if err != nil {
		return Selection{}, path, err
	}
	dir := s.repo
	if dir == "" {
		dir = d.Cwd
	}
	sel, err := Choose(accounts, s.account, d.Getenv("ANTHROPIC_ACCOUNT"), dir, d.Home, withFallback)
	return sel, path, err
}

// RunMain executes the account CLI with real OS dependencies and returns the
// process exit status (0 ok, 1 error, 2 usage error). It is the one
// implementation behind both `manvi account` and the standalone
// anthropic-account binary; version is what `version` prints.
func RunMain(program, version string, args []string, stdout, stderr io.Writer) int {
	if program == "" {
		program = "manvi account"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		diag(stderr, "%s: %v\n", program, err)
		return 1
	}
	cwd, err := os.Getwd()
	if err != nil {
		diag(stderr, "%s: %v\n", program, err)
		return 1
	}
	name := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	// A descriptor a host handed this process under MANVI_CREDENTIAL_FD is not
	// this launcher's to pass on: StrippedEnv drops the variable, and this
	// keeps the descriptor itself (and the key on it) from crossing exec into
	// CMD, which would otherwise inherit it unnamed.
	SealInheritedCredentialFD(os.Getenv(credentials.CredentialFDEnv))
	return RunCLI(args, CLIDeps{
		Program: program,
		Version: version,
		Home:    home,
		Cwd:     cwd,
		Getenv:  os.Getenv,
		// CMD's environment starts from childenv.Inherit() (keeping /usr/bin/security
		// free of provider credentials), restores non-Anthropic provider keys so
		// multi-provider runs and `manvi providers` launched through the `manvi()`
		// shell wrapper still see Gemini/xAI/local keys, and lets ChildEnv replace
		// only the Anthropic variables with the chosen account's.
		Environ:             ExecBaseEnv(childenv.Inherit(), os.LookupEnv),
		Keychain:            SecurityCLI{User: name, Timeout: 2 * time.Minute},
		LookPath:            exec.LookPath,
		Execve:              execProcess,
		CredentialFD:        InheritablePipe,
		ReleaseCredentialFD: ReleaseInheritablePipe,
		Stdout:              stdout,
		Stderr:              stderr,
	})
}

// RunCLI runs one account subcommand (exec, which, list, doctor, version, help) and
// returns its exit status.
func RunCLI(args []string, d CLIDeps) int {
	prog := d.Program
	if prog == "" {
		prog = "manvi account"
	}
	usageText := cliUsage(prog)
	if len(args) == 0 {
		diag(d.Stderr, "%s\n", usageText)
		return 2
	}
	var err error
	switch args[0] {
	case "exec":
		err = runExec(prog, args[1:], d)
	case "which":
		err = runWhich(args[1:], d)
	case "list":
		err = runList(args[1:], d)
	case "doctor":
		err = runDoctor(args[1:], d)
	case "version", "--version":
		err = printVersion(args[1:], d)
	case "-h", "--help", "help":
		out := printer{w: d.Stdout}
		out.printf("%s\n", usageText)
		if out.err == nil {
			return 0
		}
		err = out.err
	default:
		diag(d.Stderr, "%s: unknown command %q\n%s\n", prog, args[0], usageText)
		return 2
	}
	var usageErr *usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &usageErr):
		diag(d.Stderr, "%s: %v\n%s\n", prog, err, usageText)
		return 2
	default:
		diag(d.Stderr, "%s: %v\n", prog, err)
		return 1
	}
}

func cliUsage(prog string) string {
	return fmt.Sprintf(`usage:
  %s exec [--account NAME] [--repo DIR] [--no-fallback] [--credential-fd] [--keep-base-url] -- CMD [ARG...]
  %s which [--account NAME] [--repo DIR] [--json]
  %s list [--json]
  %s doctor
  %s version`, prog, prog, prog, prog, prog)
}

func diag(w io.Writer, format string, a ...any) {
	_, _ = fmt.Fprintf(w, format, a...)
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func parseFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return &usageError{msg: fmt.Sprintf("%s: %v", fs.Name(), err)}
	}
	return nil
}

func runExec(prog string, args []string, d CLIDeps) error {
	fs := newFlagSet("exec")
	var sel selector
	sel.bind(fs)
	noFallback := fs.Bool("no-fallback", false, "do not hand the child a second organisation's key")
	credentialFD := fs.Bool("credential-fd", false, "hand the key to CMD (a Manvi that reports accepts_credential_fd) on an inherited descriptor named by MANVI_CREDENTIAL_FD instead of in its environment; needs --no-fallback")
	keepBaseURL := fs.Bool("keep-base-url", false, "pass an inherited ANTHROPIC_BASE_URL to the child (cleared by default, since it decides where the key is sent)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	argv := fs.Args()
	if len(argv) == 0 {
		return &usageError{msg: "exec: no command after --"}
	}
	if *credentialFD && !*noFallback {
		return &usageError{msg: "exec: --credential-fd carries one key, so it needs --no-fallback"}
	}
	names, err := AnthropicEnvNames()
	if err != nil {
		return err
	}
	if *keepBaseURL {
		delete(names.Strip, baseURLEnv)
	}
	chosen, _, err := sel.choose(d, !*noFallback)
	if err != nil {
		return err
	}
	key, err := ReadKey(d.Keychain.Read, chosen.Account)
	if err != nil {
		return err
	}
	var fallbackKey string
	if chosen.Fallback != nil {
		fallbackKey, err = ReadKey(d.Keychain.Read, *chosen.Fallback)
		if err != nil {
			diag(d.Stderr, "%s: warning: no fallback key, continuing on %s alone: %v\n", prog, chosen.Account.Name, err)
			fallbackKey = ""
		}
	}
	path, err := d.LookPath(argv[0])
	if err != nil {
		return fmt.Errorf("exec %s: %w", argv[0], err)
	}
	var env []string
	credFD := -1
	if *credentialFD {
		payload, err := json.Marshal(map[string]string{names.Key: key})
		if err != nil {
			return errors.New("exec: cannot encode the credential")
		}
		fd, err := d.CredentialFD(payload)
		if err != nil {
			return fmt.Errorf("exec: credential fd: %w", err)
		}
		credFD = fd
		env = ChildEnvViaFD(d.Environ, names, chosen.Account, fd)
	} else {
		env = ChildEnv(d.Environ, names, chosen.Account, key, chosen.Fallback, fallbackKey)
	}
	if err := d.Execve(path, argv, env); err != nil {
		if credFD >= 0 && d.ReleaseCredentialFD != nil {
			d.ReleaseCredentialFD(credFD)
		}
		return fmt.Errorf("exec %s: %w", path, err)
	}
	return nil
}

func runWhich(args []string, d CLIDeps) error {
	fs := newFlagSet("which")
	var sel selector
	sel.bind(fs)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return &usageError{msg: "which: unexpected arguments"}
	}
	chosen, path, err := sel.choose(d, true)
	if err != nil {
		return err
	}
	report := WhichReport{
		Account:   chosen.Account.Name,
		Source:    chosen.Source,
		Registry:  path,
		Fallback:  chosen.Fallback,
		Workspace: chosen.Account.Workspace,
	}
	if *asJSON {
		return json.NewEncoder(d.Stdout).Encode(report)
	}
	out := printer{w: d.Stdout}
	out.printf("account    %s\nsource     %s\n", report.Account, report.Source)
	out.printf("workspace  %s\n", orNone(report.Workspace))
	if report.Fallback != nil {
		out.printf("fallback   %s\n", report.Fallback.Name)
	} else {
		out.printf("fallback   none\n")
	}
	return out.err
}

func runList(args []string, d CLIDeps) error {
	fs := newFlagSet("list")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return &usageError{msg: "list: unexpected arguments"}
	}
	accounts, _, err := LoadRegistry(d.Home)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(d.Stdout).Encode(accounts)
	}
	out := printer{w: d.Stdout}
	for i, a := range accounts {
		mark := ""
		if i == 0 {
			mark = "  (default)"
		}
		out.printf("%s  %s%s\n", a.Name, orNone(a.Workspace), mark)
	}
	return out.err
}

func runDoctor(args []string, d CLIDeps) error {
	if len(args) > 0 {
		return &usageError{msg: "doctor: unexpected arguments"}
	}
	accounts, path, err := LoadRegistry(d.Home)
	if err != nil {
		return err
	}
	out := printer{w: d.Stdout}
	out.printf("registry  %s (%d accounts)\n", path, len(accounts))
	missing := 0
	for _, a := range accounts {
		service := KeychainPrefix + a.Name
		ok, err := d.Keychain.Has(service)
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

// VersionString is the version a launcher binary reports: the link-time stamp
// when there is one, else the module version, else "dev".
func VersionString(stamped string) string {
	if v := strings.TrimSpace(stamped); v != "" {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok && info != nil {
		if v := strings.TrimSpace(info.Main.Version); v != "" && v != "(devel)" {
			return v
		}
	}
	return "dev"
}

func printVersion(args []string, d CLIDeps) error {
	if len(args) > 0 {
		return &usageError{msg: "version: unexpected arguments"}
	}
	v := strings.TrimSpace(d.Version)
	if v == "" {
		v = VersionString("")
	}
	out := printer{w: d.Stdout}
	out.printf("%s %s\n", d.Program, v)
	return out.err
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
