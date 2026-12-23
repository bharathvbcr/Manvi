package awsprofile

import (
	"context"
	"crypto/sha1" // #nosec G505 -- mirrors the AWS SSO cache's file naming in tests.
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

var t0 = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

type fixture struct {
	dir, config, keys, cache string
}

func newFixture(t *testing.T, config, keys string) fixture {
	t.Helper()
	dir := t.TempDir()
	f := fixture{dir: dir, config: filepath.Join(dir, "config"), keys: filepath.Join(dir, "keys"), cache: filepath.Join(dir, "sso-cache")}
	if err := os.MkdirAll(f.cache, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.keys, []byte(keys), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f fixture) writeToken(t *testing.T, cacheKey, token string, expires time.Time) {
	t.Helper()
	f.writeTokenWith(t, cacheKey, token, expires, true)
}

// writeTokenWith writes the cache file `aws sso login` leaves, with or without
// the refresh token the CLI renews the access token from.
func (f fixture) writeTokenWith(t *testing.T, cacheKey, token string, expires time.Time, refresh bool) {
	t.Helper()
	sum := sha1.Sum([]byte(cacheKey)) // #nosec G401
	extra := ""
	if refresh {
		extra = `,"refreshToken":"cached-refresh-token-zq8"`
	}
	body := fmt.Sprintf(`{"startUrl":"https://example.awsapps.com/start","region":"us-east-2","accessToken":%q,"expiresAt":%q%s}`, token, expires.UTC().Format(time.RFC3339), extra)
	if err := os.WriteFile(filepath.Join(f.cache, hex.EncodeToString(sum[:])+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) source(profile string, cli *fakeCLI, now func() time.Time) *Source {
	opts := Options{ConfigFile: f.config, KeysFile: f.keys, SSOCacheDir: f.cache, Now: now}
	if cli != nil {
		opts.CLI = cli.path
	} else {
		opts.CLI = filepath.Join(f.dir, "no-aws-cli-here")
	}
	return New(profile, opts)
}

const ssoConfig = `[profile work]
sso_session = corp
sso_account_id = 111122223333
sso_role_name = Admin
region = us-east-2

[sso-session corp]
sso_start_url = https://example.awsapps.com/start
sso_region = us-east-2
sso_registration_scopes = sso:account:access
`

// fakeCLI stands in for `aws configure export-credentials`: it records its
// arguments and environment, counts its calls, and prints the next role key
// set with the expiry the test last set, or fails as the test asks.
type fakeCLI struct {
	dir, path string
}

func newFakeCLI(t *testing.T) *fakeCLI {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake AWS CLI is a POSIX shell script")
	}
	dir := t.TempDir()
	c := &fakeCLI{dir: dir, path: filepath.Join(dir, "aws")}
	script := `#!/bin/sh
d='` + dir + `'
printf '%s\n' "$*" >> "$d/args"
printf '%s|%s|%s\n' "$AWS_CONFIG_FILE" "$AWS_SHARED_CREDENTIALS_FILE" "${AWS_SECRET_ACCESS_KEY:-unset}" >> "$d/env"
n=$(( $(cat "$d/count" 2>/dev/null || echo 0) + 1 ))
echo "$n" > "$d/count"
if [ -f "$d/fail" ]; then cat "$d/fail" >&2; exit 255; fi
if [ -f "$d/stdout" ]; then cat "$d/stdout"; exit 0; fi
printf '{"Version": 1, "AccessKeyId": "ASIAROLE%04d", "SecretAccessKey": "role-secret-%d", "SessionToken": "role-session-%d", "Expiration": "%s"}\n' "$n" "$n" "$n" "$(cat "$d/expires")"
`
	if err := execfiletest.WriteFile(c.path, []byte(script)); err != nil {
		t.Fatal(err)
	}
	c.expires(t, t0.Add(time.Hour))
	return c
}

func (c *fakeCLI) write(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (c *fakeCLI) expires(t *testing.T, at time.Time) {
	c.write(t, "expires", at.UTC().Format(time.RFC3339))
}

func (c *fakeCLI) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(c.dir, name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func (c *fakeCLI) calls(t *testing.T) int {
	n := 0
	_, _ = fmt.Sscan(c.read(t, "count"), &n)
	return n
}

func TestSSOProfileGetsRoleKeysFromTheAWSCLI(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	cli := newFakeCLI(t)
	t.Setenv("AWS_SECRET_ACCESS_KEY", "parent-env-secret")

	k, err := f.source("work", cli, func() time.Time { return t0 }).Keys(context.Background())
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	if k.AccessKeyID != "ASIAROLE0001" || k.SecretAccessKey != "role-secret-1" || k.SessionToken != "role-session-1" {
		t.Fatalf("keys = %+v", k)
	}
	if !k.Expires.Equal(t0.Add(time.Hour)) {
		t.Fatalf("expires = %v, want %v", k.Expires, t0.Add(time.Hour))
	}
	if got := strings.TrimSpace(cli.read(t, "args")); got != "configure export-credentials --profile work --format process" {
		t.Fatalf("CLI args = %q", got)
	}
	// The CLI reads the same files this Source did, and gets no provider key
	// from this process's environment.
	if got := strings.TrimSpace(cli.read(t, "env")); got != f.config+"|"+f.keys+"|unset" {
		t.Fatalf("CLI env = %q", got)
	}
}

// The bug this replaces: the cached SSO access token lasts an hour, and only
// the AWS CLI renews it from the sign-in session's refresh token. With the
// access token expired but the session alive, keys must still come back.
func TestSSOKeysOutliveTheHourlyAccessToken(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	f.writeToken(t, "corp", "expired-access-token", t0.Add(-2*time.Hour))
	cli := newFakeCLI(t)
	if _, err := f.source("work", cli, func() time.Time { return t0 }).Keys(context.Background()); err != nil {
		t.Fatalf("Keys with the access token expired and the CLI able to renew it: %v", err)
	}
}

// Cached keys are reused until five minutes before they expire, then fetched
// again, so a session that outlives one key set keeps signing.
func TestSSOKeysAreReusedThenRefreshedBeforeExpiry(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	cli := newFakeCLI(t)
	var mu sync.Mutex
	now := t0
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	src := f.source("work", cli, clock)

	first, err := src.Keys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = t0.Add(50 * time.Minute) // ten minutes left: still reused
	mu.Unlock()
	again, err := src.Keys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again != first || cli.calls(t) != 1 {
		t.Fatalf("keys re-fetched with ten minutes left (calls=%d)", cli.calls(t))
	}
	mu.Lock()
	now = t0.Add(56 * time.Minute) // four minutes left: refreshed
	mu.Unlock()
	cli.expires(t, t0.Add(2*time.Hour))
	fresh, err := src.Keys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fresh.AccessKeyID == first.AccessKeyID || cli.calls(t) != 2 {
		t.Fatalf("keys not refreshed inside the margin (calls=%d, key=%s)", cli.calls(t), fresh.AccessKeyID)
	}
}

// Concurrent first requests share one CLI run.
func TestConcurrentKeysShareOneFetch(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	cli := newFakeCLI(t)
	src := f.source("work", cli, func() time.Time { return t0 })
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if _, err := src.Keys(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if cli.calls(t) != 1 {
		t.Fatalf("%d CLI runs for 16 concurrent first requests, want 1", cli.calls(t))
	}
}

// Every key set handed out stays in the history the scrubber is armed from,
// so a set replaced while a request is in flight is still redacted; the
// history is bounded.
func TestIssuedKeepsEveryKeySetBounded(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	cli := newFakeCLI(t)
	now := t0
	src := f.source("work", cli, func() time.Time { return now })
	for i := range maxIssued + 5 {
		now = t0.Add(time.Duration(i) * 2 * time.Hour)
		cli.expires(t, now.Add(time.Hour))
		if _, err := src.Keys(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	issued := src.Issued()
	if len(issued) != maxIssued {
		t.Fatalf("history holds %d sets, want the cap %d", len(issued), maxIssued)
	}
	if issued[len(issued)-1].AccessKeyID != fmt.Sprintf("ASIAROLE%04d", maxIssued+5) || issued[0].AccessKeyID != "ASIAROLE0006" {
		t.Fatalf("history = %s .. %s, want the newest %d", issued[0].AccessKeyID, issued[len(issued)-1].AccessKeyID, maxIssued)
	}
}

// A real scrubber registered before any key exists redacts the keys issued
// afterwards, with no re-arming in between: the keys first exist when the
// first request is signed, after the run's scrubbers were built.
func TestRedactCoversKeysIssuedAfterRegistration(t *testing.T) {
	f := newFixture(t, "", "[later]\naws_access_key_id = AKIALATERISSUE1\naws_secret_access_key = later-issued-secret-value\naws_session_token = later-issued-session-token\n")
	t.Setenv("AWS_CONFIG_FILE", f.config)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", f.keys)
	t.Setenv(EnvProfile, "later")

	s := credentials.NewScrubber()
	Redact(s)
	Redact(s) // idempotent
	if _, err := FromEnv().Keys(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := s.Clean("echoed: AKIALATERISSUE1 later-issued-secret-value later-issued-session-token")
	for _, v := range []string{"AKIALATERISSUE1", "later-issued-secret-value", "later-issued-session-token"} {
		if strings.Contains(out, v) {
			t.Errorf("%s survived the scrubber: %q", v, out)
		}
	}
}

// A scrubber registered after keys were issued is back-filled with them.
func TestRedactBackfillsKeysIssuedBefore(t *testing.T) {
	f := newFixture(t, "", "[earlier]\naws_access_key_id = AKIAEARLYISSUE1\naws_secret_access_key = early-issued-secret-value\n")
	t.Setenv("AWS_CONFIG_FILE", f.config)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", f.keys)
	t.Setenv(EnvProfile, "earlier")
	if _, err := FromEnv().Keys(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := credentials.NewScrubber()
	Redact(s)
	if out := s.Clean("AKIAEARLYISSUE1 early-issued-secret-value"); strings.Contains(out, "early-issued-secret-value") || strings.Contains(out, "AKIAEARLYISSUE1") {
		t.Fatalf("back-fill missed: %q", out)
	}
}

// A collected scrubber is dropped from the registry at the next issue, so a
// process that builds a scrubber per session does not accumulate them.
func TestRedactDropsCollectedScrubbers(t *testing.T) {
	f := newFixture(t, "", "[gc]\naws_access_key_id = AKIAGCPROFILE01\naws_secret_access_key = gc-profile-secret\n")
	redactMu.Lock()
	before := len(redactors)
	redactMu.Unlock()
	func() {
		Redact(credentials.NewScrubber())
	}()
	runtime.GC()
	runtime.GC()
	if _, err := f.source("gc", nil, nil).Keys(context.Background()); err != nil {
		t.Fatal(err)
	}
	redactMu.Lock()
	after := len(redactors)
	redactMu.Unlock()
	if after > before {
		t.Fatalf("registry grew from %d to %d after its scrubber was collected", before, after)
	}
}

// When the CLI cannot renew (the sign-in session itself has ended), the error
// names the fix and carries the CLI's own reason, never its standard output.
func TestSSOFailuresNameTheFix(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, c *fakeCLI)
		want  []string
	}{
		{"session ended", func(t *testing.T, c *fakeCLI) {
			c.write(t, "fail", "\nError when retrieving token from sso: Token has expired and refresh failed\n")
		}, []string{"run `aws sso login --profile work`", "Token has expired and refresh failed"}},
		{"CLI without export-credentials", func(t *testing.T, c *fakeCLI) {
			c.write(t, "fail", "usage: aws [options] <command> <subcommand> [parameters]\naws: error: argument operation: Invalid choice, valid choices are:\n\nadd-model | get\nlist | set\n")
		}, []string{"has no `configure export-credentials`", "install AWS CLI v2"}},
		{"output is not JSON", func(t *testing.T, c *fakeCLI) {
			c.write(t, "stdout", "AccessKeyId=ASIALEAKED SecretAccessKey=leaked-secret-zq9\n")
		}, []string{"not the credential JSON"}},
		{"incomplete keys", func(t *testing.T, c *fakeCLI) {
			c.write(t, "stdout", `{"Version":1,"AccessKeyId":"ASIA","SecretAccessKey":"incomplete-secret-zq9"}`)
		}, []string{"incomplete role keys"}},
		{"output too large", func(t *testing.T, c *fakeCLI) {
			c.write(t, "stdout", `{"AccessKeyId":"`+strings.Repeat("A", maxCLIOutput)+`"}`)
		}, []string{"exceeds"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, ssoConfig, "")
			cli := newFakeCLI(t)
			c.setup(t, cli)
			_, err := f.source("work", cli, func() time.Time { return t0 }).Keys(context.Background())
			if err == nil || !strings.Contains(err.Error(), `"work"`) {
				t.Fatalf("err = %v, want it to name the profile", err)
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("err = %v, want it to contain %q", err, w)
				}
			}
			for _, leak := range []string{"leaked-secret-zq9", "incomplete-secret-zq9"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("error leaked the CLI's output: %v", err)
				}
			}
		})
	}
}

// Without the AWS CLI an SSO profile cannot be renewed, and both Keys and the
// readiness check say so rather than reporting it usable.
func TestSSOProfileWithoutTheCLIIsUnusable(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	f.writeToken(t, "corp", "tok", t0.Add(time.Hour))
	src := f.source("work", nil, func() time.Time { return t0 })
	if _, err := src.Keys(context.Background()); err == nil || !strings.Contains(err.Error(), "AWS CLI") {
		t.Fatalf("Keys err = %v, want it to name the missing AWS CLI", err)
	}
	if _, err := src.Check(); err == nil || !strings.Contains(err.Error(), "AWS CLI") {
		t.Fatalf("Check err = %v, want it to name the missing AWS CLI", err)
	}
}

// A run that outlives its deadline is stopped, not waited on.
func TestCLIRunIsBoundedByTheContext(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	cli := newFakeCLI(t)
	if err := execfiletest.WriteFile(cli.path, []byte("#!/bin/sh\nexec sleep 30\n")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := f.source("work", cli, func() time.Time { return t0 }).Keys(ctx)
	if err == nil {
		t.Fatal("Keys succeeded from a CLI that never answered")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("Keys took %v after its context ended", took)
	}
}

// The legacy SSO form keeps its settings on the profile; the CLI resolves it.
func TestLegacySSOProfileIsResolved(t *testing.T) {
	f := newFixture(t, `[profile old]
sso_start_url = https://legacy.awsapps.com/start
sso_region = us-west-2
sso_account_id = 111122223333
sso_role_name = Admin
`, "")
	f.writeToken(t, "https://legacy.awsapps.com/start", "legacy-tok", t0.Add(time.Hour))
	cli := newFakeCLI(t)
	src := f.source("old", cli, func() time.Time { return t0 })
	if _, err := src.Keys(context.Background()); err != nil {
		t.Fatalf("Keys: %v", err)
	}
	if got, err := src.Check(); err != nil || !strings.Contains(got, "https://legacy.awsapps.com/start") {
		t.Fatalf("Check = %q, %v; want the start URL's cached token", got, err)
	}
}

func TestStaticKeysAndPrecedence(t *testing.T) {
	f := newFixture(t,
		"[profile both]\naws_access_key_id = AKIACONFIG\naws_secret_access_key = config-secret\n[default]\naws_access_key_id = AKIADEFAULT\naws_secret_access_key = default-secret\n",
		"[both]\naws_access_key_id = AKIAKEYSFILE\naws_secret_access_key = keys-secret\naws_session_token = keys-session\n")
	k, err := f.source("both", nil, nil).Keys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if k.AccessKeyID != "AKIAKEYSFILE" || k.SessionToken != "keys-session" || !k.Expires.IsZero() {
		t.Fatalf("keys file should win over config: %+v", k)
	}
	d, err := f.source("default", nil, nil).Keys(context.Background())
	if err != nil || d.AccessKeyID != "AKIADEFAULT" {
		t.Fatalf("default profile: %+v, %v", d, err)
	}
}

// Profile kinds this package does not resolve are refused by name, never
// reported as usable.
func TestUnsupportedAndBrokenProfilesAreRefused(t *testing.T) {
	cases := []struct{ config, keys, profile, want string }{
		{"[profile chain]\nrole_arn = arn:aws:iam::1:role/x\nsource_profile = base\n", "", "chain", "uses role_arn"},
		{"[profile proc]\ncredential_process = /bin/echo\n", "", "proc", "uses credential_process"},
		{"[profile web]\nweb_identity_token_file = /tmp/t\nrole_arn = arn:aws:iam::1:role/x\n", "", "web", "uses role_arn"},
		{"", "", "missing", "not found"},
		{"[profile bare]\nregion = us-east-1\n", "", "bare", "no keys and no SSO settings"},
		{"", "[half]\naws_access_key_id = AKIA\n", "half", "must be set together"},
		{"[profile nosess]\nsso_session = gone\nsso_account_id = 1\nsso_role_name = r\n", "", "nosess", `sso_session "gone"`},
		{"[profile partial]\nsso_session = s\n[sso-session s]\nsso_region = us-east-1\n", "", "partial", "incomplete"},
	}
	for _, c := range cases {
		t.Run(c.profile, func(t *testing.T) {
			f := newFixture(t, c.config, c.keys)
			src := f.source(c.profile, nil, func() time.Time { return t0 })
			if _, err := src.Keys(context.Background()); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Keys err = %v, want %q", err, c.want)
			}
			if _, err := src.Check(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Check err = %v, want %q", err, c.want)
			}
		})
	}
}

// Check never runs the CLI. A live access token, or an expired one the CLI can
// renew from the session's refresh token, is usable; an expired token with no
// refresh token, or no token at all, needs `aws sso login`.
func TestCheckIsOfflineAndReportsTheSession(t *testing.T) {
	cases := []struct {
		name    string
		token   string // "" writes no cache file
		expires time.Time
		refresh bool
		want    string
		wantErr string
	}{
		{"live token", "secret-bearer-zq7", t0.Add(3 * time.Hour), true, "token valid until 2026-12-20T15:00:00Z", ""},
		{"expired, renewable", "secret-bearer-zq7", t0.Add(-time.Hour), true, "the AWS CLI renews it", ""},
		{"expired, not renewable", "secret-bearer-zq7", t0.Add(-time.Minute), false, "", "SSO session expired"},
		{"no token", "", time.Time{}, false, "", "no cached SSO token; run `aws sso login --profile work`"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, ssoConfig, "")
			if c.token != "" {
				f.writeTokenWith(t, "corp", c.token, c.expires, c.refresh)
			}
			cli := newFakeCLI(t)
			got, err := f.source("work", cli, func() time.Time { return t0 }).Check()
			if cli.calls(t) != 0 {
				t.Fatal("Check ran the AWS CLI")
			}
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("Check err = %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil || !strings.Contains(got, "SSO session corp") || !strings.Contains(got, c.want) {
				t.Fatalf("Check = %q, %v; want %q", got, err, c.want)
			}
			if strings.Contains(got, "secret-bearer-zq7") {
				t.Fatalf("Check leaked the token: %q", got)
			}
		})
	}
}

func TestFromEnvSharesOneSourcePerProfileAndFiles(t *testing.T) {
	t.Setenv(EnvProfile, "")
	if FromEnv() != nil {
		t.Fatal("FromEnv with AWS_PROFILE unset should be nil")
	}
	t.Setenv(EnvProfile, "shared-a")
	t.Setenv("AWS_CONFIG_FILE", "/tmp/one")
	a1, a2 := FromEnv(), FromEnv()
	if a1 == nil || a1 != a2 {
		t.Fatal("same profile and files should share one Source")
	}
	t.Setenv("AWS_CONFIG_FILE", "/tmp/two")
	if FromEnv() == a1 {
		t.Fatal("a different config file must not share the Source")
	}
}

func TestLegacyExpiryFormatParses(t *testing.T) {
	got, err := parseExpiry("2020-06-17T10:02:08UTC")
	if err != nil || !got.Equal(time.Date(2020, 6, 17, 10, 2, 8, 0, time.UTC)) {
		t.Fatalf("parseExpiry = %v, %v", got, err)
	}
}

// The CLI runs in the root folder, never where Manvi is working: a tool that
// reads its settings from the current folder would read the project's. A
// relative config path still means what it meant to Manvi.
func TestTheCLIRunsAwayFromTheWorkingFolder(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	cli := newFakeCLI(t)
	if err := execfiletest.WriteFile(cli.path, []byte("#!/bin/sh\npwd -P > '"+cli.dir+"/pwd'\nprintf '%s' \"$PWD\" > '"+cli.dir+"/pwdvar'\ncat \"$AWS_CONFIG_FILE\" > '"+cli.dir+"/config'\nexit 1\n")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(f.config))
	src := New("work", Options{ConfigFile: filepath.Base(f.config), KeysFile: f.keys, SSOCacheDir: f.cache, CLI: cli.path, Now: func() time.Time { return t0 }})
	if _, err := src.Keys(t.Context()); err == nil {
		t.Fatal("Keys succeeded from a CLI that failed")
	}
	if got := strings.TrimSpace(cli.read(t, "pwd")); got != "/" {
		t.Errorf("the CLI ran in %q, want /", got)
	}
	if got := cli.read(t, "pwdvar"); got != "/" {
		t.Errorf("the CLI was told PWD=%q, want /", got)
	}
	if got := cli.read(t, "config"); got != ssoConfig {
		t.Errorf("the CLI read %q through AWS_CONFIG_FILE, want the profile's config", got)
	}
}

// The CLI is run in another folder, so the paths it is handed must still mean
// what the operator wrote: ~ is their home, as the AWS CLI reads it, and a
// relative CA bundle is beside where they started Manvi.
func TestPathsHandedToTheCLIKeepTheirMeaning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, "aws.conf"), []byte(ssoConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	t.Chdir(work)
	work, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cli := newFakeCLI(t)
	if err := execfiletest.WriteFile(cli.path, []byte("#!/bin/sh\nprintf '%s|%s|%s' \"$AWS_CONFIG_FILE\" \"$AWS_SHARED_CREDENTIALS_FILE\" \"$AWS_CA_BUNDLE\" > '"+cli.dir+"/paths'\nexit 1\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", "~/aws.conf")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "~/keys")
	t.Setenv("AWS_CA_BUNDLE", "ca.pem")
	if _, err := New("work", Options{CLI: cli.path}).Keys(t.Context()); err == nil {
		t.Fatal("Keys succeeded from a CLI that failed")
	}
	want := strings.Join([]string{filepath.Join(home, "aws.conf"), filepath.Join(home, "keys"), filepath.Join(work, "ca.pem")}, "|")
	if got := cli.read(t, "paths"); got != want {
		t.Errorf("the CLI was handed %q, want %q", got, want)
	}
}

// Signing in again does not help when a version manager's shim has no version
// to run, so only a failure about the sign-in suggests it.
func TestOnlyASignInFailureSuggestsSigningIn(t *testing.T) {
	for _, tt := range []struct {
		stderr string
		login  bool
	}{
		{"Error when retrieving token from sso: Token has expired and refresh failed", true},
		{"The SSO session associated with this profile has expired or is otherwise invalid.", true},
		{"mise ERROR No version is set for shim: aws", false},
		{"No version is set for command aws. Consider adding one of the following versions in your config file", false},
		{"pyenv: aws: command not found", false},
	} {
		f := newFixture(t, ssoConfig, "")
		cli := newFakeCLI(t)
		cli.write(t, "fail", tt.stderr)
		_, err := f.source("work", cli, func() time.Time { return t0 }).Keys(t.Context())
		if err == nil || !strings.Contains(err.Error(), tt.stderr) || strings.Contains(err.Error(), "aws sso login") != tt.login {
			t.Errorf("%q: err = %v; want it quoted, and `aws sso login` suggested = %v", tt.stderr, err, tt.login)
		}
	}
}
