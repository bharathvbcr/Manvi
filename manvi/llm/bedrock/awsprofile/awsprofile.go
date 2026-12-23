// Package awsprofile turns a named AWS shared-config profile (AWS_PROFILE)
// into SigV4 signing keys for the Bedrock adapters, without the AWS SDK.
//
// It covers the two profile kinds an operator signs in with on a workstation:
//
//   - static keys, from the shared keys file (AWS_SHARED_CREDENTIALS_FILE,
//     default ~/.aws/credentials) or from the profile in the config file;
//   - IAM Identity Center (SSO), through the AWS CLI:
//     `aws configure export-credentials --profile NAME --format process`.
//
// SSO keys come from the CLI because only the CLI renews the sign-in. The
// access token `aws sso login` caches lasts about an hour; the CLI replaces it
// from the session's refresh token for as long as the Identity Center session
// lasts (8 hours by default, up to 90 days), and rotates that refresh token as
// it goes. Reading the cached token directly stopped working an hour after the
// last CLI command, however long the session was.
//
// Every other kind (role_arn assume-role chains, credential_process, web
// identity) is refused by name instead of being silently skipped, so a profile
// this package cannot use is reported as unusable rather than as ready.
//
// Keys are cached per profile for the whole process and fetched again five
// minutes before they expire, so a long session keeps signing after the first
// set lapses. When the session itself has ended the error says to run
// `aws sso login`.
package awsprofile

import (
	"bufio"
	"context"
	"crypto/sha1" // #nosec G505 -- the AWS SSO token cache names files by SHA-1 of the session name; not a security use.
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// EnvProfile is the variable that names the profile to use.
const EnvProfile = "AWS_PROFILE"

// refreshMargin is how long before expiry cached keys are fetched again: a
// request signed with keys about to lapse can be refused mid-flight.
const refreshMargin = 5 * time.Minute

// maxFileBytes bounds every file this package reads; a shared config is a few
// kilobytes, so anything larger is not one.
const maxFileBytes = 1 << 20

// maxCLIOutput bounds what is kept of the CLI's standard output; the
// credential JSON is well under a kilobyte. maxCLIStderr bounds the error text
// quoted back.
const (
	maxCLIOutput = 64 << 10
	maxCLIStderr = 4 << 10
)

// cliTimeout bounds one CLI run. Renewing the token and fetching role keys is
// two HTTPS calls; a run that takes longer is stuck.
const cliTimeout = 60 * time.Second

// Keys is one set of SigV4 signing keys. Expires is zero for static keys.
type Keys struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expires         time.Time
}

// Options locates the files and endpoints a Source reads. The zero value
// reads the standard locations, as the AWS CLI does.
type Options struct {
	// ConfigFile defaults to AWS_CONFIG_FILE, then ~/.aws/config.
	ConfigFile string
	// KeysFile defaults to AWS_SHARED_CREDENTIALS_FILE, then ~/.aws/credentials.
	KeysFile string
	// SSOCacheDir defaults to ~/.aws/sso/cache. Only Check reads it.
	SSOCacheDir string
	// CLI is the AWS CLI executable SSO keys are fetched with. Defaults to
	// `aws` found on PATH.
	CLI string
	// Now defaults to time.Now.
	Now func() time.Time
}

// Source resolves one profile's keys and caches them until they near expiry.
// It is safe for concurrent use.
type Source struct {
	profile string
	opts    Options

	mu     sync.Mutex
	cached Keys
	have   bool
	// issued is every key set handed out, newest last, capped at maxIssued:
	// a key set can outlive its replacement in a request already in flight,
	// so the scrubber keeps watching the earlier ones too.
	issued []Keys
}

// maxIssued bounds the key history a Source keeps for the scrubber. SSO role
// keys last an hour or more, so 64 sets cover days of a long-lived serve.
const maxIssued = 64

var (
	sharedMu sync.Mutex
	shared   = map[string]*Source{}
)

// FromEnv returns the process-wide Source for AWS_PROFILE, or nil when it is
// unset. Every adapter in the process shares it, so one SSO fetch serves all
// of them and Redact back-fills every key set that was signed with.
func FromEnv() *Source {
	profile := strings.TrimSpace(os.Getenv(EnvProfile))
	if profile == "" {
		return nil
	}
	// Keyed by where the files are as well as by name, so two configurations
	// that reuse a profile name never share keys.
	key := strings.Join([]string{profile, os.Getenv("AWS_CONFIG_FILE"), os.Getenv("AWS_SHARED_CREDENTIALS_FILE")}, "\x00")
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if s, ok := shared[key]; ok {
		return s
	}
	s := New(profile, Options{})
	shared[key] = s
	return s
}

// New returns a Source for profile that is not shared with the rest of the
// process. Tests and callers with their own file locations use it.
func New(profile string, opts Options) *Source {
	return &Source{profile: strings.TrimSpace(profile), opts: opts}
}

// Profile is the profile name this Source resolves.
func (s *Source) Profile() string { return s.profile }

// Issued returns every key set this Source has handed out, oldest first.
func (s *Source) Issued() []Keys {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Keys(nil), s.issued...)
}

// watcher is what Redact hands keys to: a credential scrubber's WatchValue.
type watcher interface {
	WatchValue(value, source string)
}

var (
	redactMu sync.Mutex
	// redactors maps each registered scrubber's weak pointer to the function
	// that hands it a key set; the function reports false once the scrubber
	// has been collected, and is then dropped.
	redactors = map[any]func(Keys) bool{}
)

// Redact makes w watch every key set any Source has issued in this process,
// and every one issued later, for as long as w is reachable.
//
// These keys never pass through the environment, so a scrubber cannot learn
// them from the credential resolver, and they first exist when the first
// request is signed: usually after the scrubber was built. So they are pushed
// to it at issue time, before Keys returns them to be signed with, rather
// than pulled when it is next armed. w is held weakly; calling Redact again
// for the same w does nothing.
func Redact[T any, P interface {
	*T
	watcher
}](w P) {
	if w == nil {
		return
	}
	wp := weak.Make((*T)(w))
	deliver := func(k Keys) bool {
		p := wp.Value()
		if p == nil {
			return false
		}
		watchKeys(P(p), k)
		return true
	}
	redactMu.Lock()
	_, dup := redactors[wp]
	if !dup {
		redactors[wp] = deliver
	}
	redactMu.Unlock()
	if dup {
		return
	}
	// Registered first, then back-filled: a set issued in between is handed
	// over twice, never missed.
	sharedMu.Lock()
	sources := make([]*Source, 0, len(shared))
	for _, s := range shared {
		sources = append(sources, s)
	}
	sharedMu.Unlock()
	for _, s := range sources {
		for _, k := range s.Issued() {
			deliver(k)
		}
	}
}

func watchKeys(w watcher, k Keys) {
	for _, v := range []string{k.AccessKeyID, k.SecretAccessKey, k.SessionToken} {
		if v != "" {
			w.WatchValue(v, EnvProfile)
		}
	}
}

// announce hands k to every registered scrubber and drops the collected ones.
func announce(k Keys) {
	redactMu.Lock()
	keys := make([]any, 0, len(redactors))
	fns := make([]func(Keys) bool, 0, len(redactors))
	for key, fn := range redactors {
		keys = append(keys, key)
		fns = append(fns, fn)
	}
	redactMu.Unlock()
	var gone []any
	for i, fn := range fns {
		if !fn(k) {
			gone = append(gone, keys[i])
		}
	}
	if len(gone) > 0 {
		redactMu.Lock()
		for _, key := range gone {
			delete(redactors, key)
		}
		redactMu.Unlock()
	}
}

// Keys returns signing keys for the profile, fetching them when none are
// cached or the cached set expires within five minutes.
func (s *Source) Keys(ctx context.Context) (Keys, error) {
	now := s.now()
	s.mu.Lock()
	if s.have && (s.cached.Expires.IsZero() || now.Add(refreshMargin).Before(s.cached.Expires)) {
		k := s.cached
		s.mu.Unlock()
		return k, nil
	}
	// The lock is held across the fetch so concurrent requests share one CLI
	// run rather than each starting their own.
	defer s.mu.Unlock()
	p, err := s.load()
	if err != nil {
		return Keys{}, err
	}
	var k Keys
	switch {
	case p.static.AccessKeyID != "":
		k = p.static
	case p.sso != nil:
		k, err = s.fetchSSO(ctx)
		if err != nil {
			return Keys{}, err
		}
	}
	// Announced before the keys are cached or returned, so no request is
	// signed with a key set a scrubber has not been handed. Safe under s.mu:
	// a scrubber never calls back into this package.
	announce(k)
	s.cached, s.have = k, true
	s.issued = append(s.issued, k)
	if len(s.issued) > maxIssued {
		s.issued = append([]Keys(nil), s.issued[len(s.issued)-maxIssued:]...)
	}
	return k, nil
}

// Check reports, without running anything or any network call, whether the
// profile can yield keys: static keys are present, or the AWS CLI is installed
// and the token `aws sso login` cached is either live or renewable from its
// refresh token. `manvi providers` calls it so "ready" is a claim about the
// profile and not only about the variable being set. Whether the Identity
// Center session behind a refresh token is still open cannot be told offline;
// the first request finds out.
func (s *Source) Check() (string, error) {
	p, err := s.load()
	if err != nil {
		return "", err
	}
	if p.static.AccessKeyID != "" {
		return "static keys", nil
	}
	if _, err := s.cli(); err != nil {
		return "", err
	}
	tok, err := s.readToken(*p.sso)
	if err != nil {
		return "", err
	}
	exp := tok.expires.UTC().Format(time.RFC3339)
	switch {
	case s.now().Before(tok.expires):
		return fmt.Sprintf("SSO session %s, token valid until %s", p.sso.cacheKey, exp), nil
	case tok.refreshable:
		return fmt.Sprintf("SSO session %s, access token expired at %s; the AWS CLI renews it while the sign-in session lasts", p.sso.cacheKey, exp), nil
	}
	return "", s.errorf("SSO session expired at %s; run `aws sso login --profile %s`", exp, s.profile)
}

func (s *Source) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

func (s *Source) errorf(format string, args ...any) error {
	return fmt.Errorf("AWS profile %q: "+format, append([]any{s.profile}, args...)...)
}

// ssoProfile is what an SSO profile names: the cache key its token is stored
// under. The region, account and role are checked present, so an incomplete
// profile is reported by name, and are otherwise the CLI's to use.
type ssoProfile struct {
	cacheKey string
}

type resolved struct {
	static Keys
	sso    *ssoProfile
}

// load reads the profile from the shared keys file and the config file, in
// the order the AWS CLI uses: static keys in the keys file win, then what the
// config file's profile names.
func (s *Source) load() (resolved, error) {
	if s.profile == "" {
		return resolved{}, errors.New("AWS profile: no profile named")
	}
	keysPath, err := s.path(s.opts.KeysFile, "AWS_SHARED_CREDENTIALS_FILE", "credentials")
	if err != nil {
		return resolved{}, err
	}
	keysFile, err := readINI(keysPath)
	if err != nil {
		return resolved{}, s.errorf("%w", err)
	}
	if sec, ok := keysFile[s.profile]; ok {
		if k, ok, err := staticKeys(sec); err != nil {
			return resolved{}, s.errorf("%s: %w", keysPath, err)
		} else if ok {
			return resolved{static: k}, nil
		}
	}

	configPath, err := s.path(s.opts.ConfigFile, "AWS_CONFIG_FILE", "config")
	if err != nil {
		return resolved{}, err
	}
	config, err := readINI(configPath)
	if err != nil {
		return resolved{}, s.errorf("%w", err)
	}
	section := "profile " + s.profile
	if s.profile == "default" {
		if _, ok := config[section]; !ok {
			section = "default"
		}
	}
	sec, ok := config[section]
	if !ok {
		return resolved{}, s.errorf("not found in %s or %s", keysPath, configPath)
	}
	for _, unsupported := range []string{"role_arn", "credential_process", "web_identity_token_file", "credential_source"} {
		if sec[unsupported] != "" {
			return resolved{}, s.errorf("uses %s, which Manvi does not resolve; export keys with `aws configure export-credentials --profile %s --format env` instead", unsupported, s.profile)
		}
	}
	if k, ok, err := staticKeys(sec); err != nil {
		return resolved{}, s.errorf("%s: %w", configPath, err)
	} else if ok {
		return resolved{static: k}, nil
	}

	accountID, roleName := sec["sso_account_id"], sec["sso_role_name"]
	var (
		sso    ssoProfile
		region string
	)
	switch name := sec["sso_session"]; {
	case name != "":
		sess, ok := config["sso-session "+name]
		if !ok {
			return resolved{}, s.errorf("names sso_session %q, which %s does not define", name, configPath)
		}
		sso, region = ssoProfile{cacheKey: name}, sess["sso_region"]
	case sec["sso_start_url"] != "":
		// The legacy form: the token is cached under the start URL.
		sso, region = ssoProfile{cacheKey: sec["sso_start_url"]}, sec["sso_region"]
	default:
		return resolved{}, s.errorf("has no keys and no SSO settings in %s or %s", keysPath, configPath)
	}
	if region == "" || accountID == "" || roleName == "" {
		return resolved{}, s.errorf("SSO settings are incomplete: sso_region, sso_account_id and sso_role_name are all required")
	}
	return resolved{sso: &sso}, nil
}

func staticKeys(sec map[string]string) (Keys, bool, error) {
	ak, sk := sec["aws_access_key_id"], sec["aws_secret_access_key"]
	switch {
	case ak == "" && sk == "":
		return Keys{}, false, nil
	case ak == "" || sk == "":
		return Keys{}, false, errors.New("aws_access_key_id and aws_secret_access_key must be set together")
	}
	return Keys{AccessKeyID: ak, SecretAccessKey: sk, SessionToken: sec["aws_session_token"]}, true, nil
}

// path resolves an explicit option, then the environment override, then the
// default under ~/.aws. It is absolute, because the CLI that is handed it runs in
// another folder. A leading ~ is the home directory, as the AWS CLI reads it.
func (s *Source) path(explicit, env, base string) (string, error) {
	for _, v := range []string{explicit, strings.TrimSpace(os.Getenv(env))} {
		if v == "" {
			continue
		}
		if v == "~" || strings.HasPrefix(v, "~/") || strings.HasPrefix(v, "~"+string(filepath.Separator)) {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", s.errorf("locate %s: %w", v, err)
			}
			v = filepath.Join(home, v[1:])
		}
		abs, err := filepath.Abs(v)
		if err != nil {
			return "", s.errorf("locate %s: %w", v, err)
		}
		return abs, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", s.errorf("locate ~/.aws: %w", err)
	}
	return filepath.Join(home, ".aws", base), nil
}

type ssoToken struct {
	expires     time.Time
	refreshable bool
}

// readToken reads the token `aws sso login` cached for the profile's session:
// when the access token expires, and whether a refresh token is there for the
// CLI to renew it from. Neither token's value is kept.
func (s *Source) readToken(p ssoProfile) (ssoToken, error) {
	dir := s.opts.SSOCacheDir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ssoToken{}, s.errorf("locate ~/.aws/sso/cache: %w", err)
		}
		dir = filepath.Join(home, ".aws", "sso", "cache")
	}
	sum := sha1.Sum([]byte(p.cacheKey)) // #nosec G401 -- cache file naming, matching the AWS CLI and SDKs.
	file := filepath.Join(dir, hex.EncodeToString(sum[:])+".json")
	raw, err := readBounded(file)
	if errors.Is(err, os.ErrNotExist) {
		return ssoToken{}, s.errorf("no cached SSO token; run `aws sso login --profile %s`", s.profile)
	}
	if err != nil {
		return ssoToken{}, s.errorf("read cached SSO token: %w", err)
	}
	var cached struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresAt    string `json:"expiresAt"`
	}
	if err := json.Unmarshal(raw, &cached); err != nil {
		return ssoToken{}, s.errorf("cached SSO token is not JSON")
	}
	expires, err := parseExpiry(cached.ExpiresAt)
	if err != nil || cached.AccessToken == "" {
		return ssoToken{}, s.errorf("cached SSO token is malformed; run `aws sso login --profile %s`", s.profile)
	}
	return ssoToken{expires: expires, refreshable: cached.RefreshToken != ""}, nil
}

// parseExpiry accepts the RFC 3339 form current CLIs write and the
// "2006-01-02T15:04:05UTC" form older ones did.
func parseExpiry(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02T15:04:05UTC", v)
}

// LookCLI finds the AWS CLI when Options.CLI names none. The default refuses a
// match in the current directory. A host that runs an agent replaces it with its
// own rule for which PATH entries the agent cannot write, because the program
// found here is handed the operator's AWS files. The error wraps exec.ErrNotFound
// only when there is no AWS CLI, so one that is refused is not reported missing.
var LookCLI = exec.LookPath

// KeepPath reports whether the AWS CLI may be handed this absolute path to find
// programs through: a PATH entry, or a version manager's folder or settings file. A
// host that runs an agent replaces it along with LookCLI.
var KeepPath = func(string) bool { return true }

// keepFolder is KeepPath with a relative or empty path always left out, since the
// CLI runs in another folder.
func keepFolder(dir string) bool { return filepath.IsAbs(dir) && KeepPath(dir) }

// childPATH is PATH for the AWS CLI: the entries keepFolder keeps.
func childPATH() string {
	var kept []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if keepFolder(dir) {
			kept = append(kept, dir)
		}
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

// aboutSignIn reports whether the CLI's own reason is about the SSO sign-in, the
// one failure signing in again can fix.
func aboutSignIn(reason string) bool {
	reason = strings.ToLower(reason)
	for _, word := range []string{"sso", "token", "expired"} {
		if strings.Contains(reason, word) {
			return true
		}
	}
	return false
}

// cli resolves the AWS CLI executable.
func (s *Source) cli() (string, error) {
	look, name := exec.LookPath, s.opts.CLI
	if name == "" {
		look, name = LookCLI, "aws"
	}
	path, err := look(name)
	switch {
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return "", s.errorf("is an SSO profile, and SSO keys are fetched with the AWS CLI, which was not found (%w); install AWS CLI v2", err)
	case err != nil:
		return "", s.errorf("is an SSO profile, and SSO keys are fetched with the AWS CLI: %w", err)
	}
	// Absolute, because it is run in another folder.
	if path, err = filepath.Abs(path); err != nil {
		return "", s.errorf("locate the AWS CLI: %w", err)
	}
	return path, nil
}

// fetchSSO runs `aws configure export-credentials` for the profile. The CLI
// renews an expired access token from the cached refresh token before it
// fetches role keys, which is what lets keys keep coming for the whole
// Identity Center session rather than for an hour.
func (s *Source) fetchSSO(ctx context.Context) (Keys, error) {
	bin, err := s.cli()
	if err != nil {
		return Keys{}, err
	}
	configPath, err := s.path(s.opts.ConfigFile, "AWS_CONFIG_FILE", "config")
	if err != nil {
		return Keys{}, err
	}
	keysPath, err := s.path(s.opts.KeysFile, "AWS_SHARED_CREDENTIALS_FILE", "credentials")
	if err != nil {
		return Keys{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, cliTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "configure", "export-credentials", "--profile", s.profile, "--format", "process")
	// It runs in the root folder, with a short list of variables. A version manager
	// standing in for aws reads settings from the current folder and those above
	// it, and Manvi's current folder is a repository's.
	cmd.Dir = filepath.VolumeName(bin) + string(filepath.Separator)
	env := []string{"AWS_CONFIG_FILE=" + configPath, "AWS_SHARED_CREDENTIALS_FILE=" + keysPath, "AWS_PAGER=", "PWD=" + cmd.Dir, "PATH=" + childPATH()}
	for _, name := range []string{"AWS_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if os.Getenv(name) == "" {
			continue
		}
		ca, err := s.path("", name, "")
		if err != nil {
			return Keys{}, err
		}
		env = append(env, name+"="+ca)
	}
	cmd.Env = childenv.AWSCLI(keepFolder, env...)
	stdout := &cappedBuffer{limit: maxCLIOutput}
	stderr := &cappedBuffer{limit: maxCLIStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return Keys{}, s.errorf("the AWS CLI did not return keys within %s: %w", cliTimeout, ctx.Err())
		}
		// AWS CLI v1, and a v2 old enough to predate the subcommand, answer
		// with argparse's usage and a list of every valid choice: name the
		// cause instead of quoting that.
		if strings.Contains(stderr.String(), "Invalid choice") {
			return Keys{}, s.errorf("the AWS CLI at %s has no `configure export-credentials`, which SSO keys are fetched with; install AWS CLI v2", bin)
		}
		reason := strings.Join(strings.Fields(stderr.String()), " ")
		if reason == "" {
			reason = err.Error()
		}
		if !aboutSignIn(reason) {
			return Keys{}, s.errorf("the AWS CLI at %s could not export keys (%s); it was run in %s, where no project's settings or tool versions apply", bin, reason, cmd.Dir)
		}
		return Keys{}, s.errorf("the AWS CLI could not export keys (%s); if the sign-in session has ended, run `aws sso login --profile %s`", reason, s.profile)
	}
	if stdout.over {
		return Keys{}, s.errorf("the AWS CLI's output exceeds %d bytes", maxCLIOutput)
	}
	// The output is never quoted back: it is the keys.
	var out struct {
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string `json:"SecretAccessKey"`
		SessionToken    string `json:"SessionToken"`
		Expiration      string `json:"Expiration"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return Keys{}, s.errorf("the AWS CLI's output is not the credential JSON export-credentials writes")
	}
	expires, err := parseExpiry(out.Expiration)
	if out.AccessKeyID == "" || out.SecretAccessKey == "" || out.SessionToken == "" || err != nil {
		return Keys{}, s.errorf("the AWS CLI returned incomplete role keys")
	}
	return Keys{
		AccessKeyID:     out.AccessKeyID,
		SecretAccessKey: out.SecretAccessKey,
		SessionToken:    out.SessionToken,
		Expires:         expires,
	}, nil
}

// cappedBuffer keeps the first limit bytes written to it and records that more
// came. It accepts every write, so a child is never blocked on a full pipe.
type cappedBuffer struct {
	limit int
	buf   []byte
	over  bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := b.limit - len(b.buf); n > room {
		b.over = true
		p = p[:max(room, 0)]
	}
	b.buf = append(b.buf, p...)
	// The whole write is reported taken, or os/exec fails the run on a short
	// write instead of letting the caller see the overflow.
	return n, nil
}

func (b *cappedBuffer) Bytes() []byte  { return b.buf }
func (b *cappedBuffer) String() string { return string(b.buf) }

// readINI parses an AWS shared config or keys file into sections of keys. A
// missing file is an empty one, as it is for the AWS CLI.
func readINI(path string) (map[string]map[string]string, error) {
	raw, err := readBounded(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]string{}
	var cur map[string]string
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	sc.Buffer(make([]byte, 0, 64<<10), maxFileBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			end := strings.IndexByte(line, ']')
			if end < 0 {
				cur = nil
				continue
			}
			name := strings.Join(strings.Fields(line[1:end]), " ")
			if out[name] == nil {
				out[name] = map[string]string{}
			}
			cur = out[name]
			continue
		}
		if cur == nil {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			// A nested sub-property line (e.g. under s3 =) carries nothing
			// this package reads.
			continue
		}
		cur[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return out, nil
}

func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxFileBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, maxFileBytes)
	}
	return raw, nil
}
