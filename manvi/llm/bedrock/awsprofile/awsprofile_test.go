package awsprofile

import (
	"context"
	"crypto/sha1" // #nosec G505 -- mirrors the AWS SSO cache's file naming in tests.
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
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
	sum := sha1.Sum([]byte(cacheKey)) // #nosec G401
	body := fmt.Sprintf(`{"startUrl":"https://example.awsapps.com/start","region":"us-east-2","accessToken":%q,"expiresAt":%q}`, token, expires.UTC().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(f.cache, hex.EncodeToString(sum[:])+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) source(profile string, portal *httptest.Server, now func() time.Time) *Source {
	opts := Options{ConfigFile: f.config, KeysFile: f.keys, SSOCacheDir: f.cache, Now: now}
	if portal != nil {
		opts.PortalURL = func(string) string { return portal.URL }
		opts.HTTPClient = portal.Client()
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

// portal answers GetRoleCredentials as the IAM Identity Center portal does,
// checking the bearer header and the query, and counts its calls.
func portal(t *testing.T, wantToken string, expires func() time.Time, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/federation/credentials" {
			http.Error(w, "wrong route", http.StatusNotFound)
			return
		}
		if r.Header.Get("x-amz-sso_bearer_token") != wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("account_id") != "111122223333" || r.URL.Query().Get("role_name") != "Admin" {
			http.Error(w, "wrong account or role", http.StatusBadRequest)
			return
		}
		n := calls.Load()
		fmt.Fprintf(w, `{"roleCredentials":{"accessKeyId":"ASIAROLE%04d","secretAccessKey":"role-secret-%d","sessionToken":"role-session-%d","expiration":%d}}`,
			n, n, n, expires().UnixMilli())
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSSOProfileExchangesCachedTokenForRoleKeys(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	f.writeToken(t, "corp", "cached-access-token", t0.Add(8*time.Hour))
	var calls atomic.Int32
	srv := portal(t, "cached-access-token", func() time.Time { return t0.Add(time.Hour) }, &calls)

	k, err := f.source("work", srv, func() time.Time { return t0 }).Keys(context.Background())
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	if k.AccessKeyID != "ASIAROLE0001" || k.SecretAccessKey != "role-secret-1" || k.SessionToken != "role-session-1" {
		t.Fatalf("keys = %+v", k)
	}
	if !k.Expires.Equal(t0.Add(time.Hour)) {
		t.Fatalf("expires = %v, want %v", k.Expires, t0.Add(time.Hour))
	}
}

// Cached keys are reused until five minutes before they expire, then fetched
// again, so a session that outlives one key set keeps signing.
func TestSSOKeysAreReusedThenRefreshedBeforeExpiry(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	f.writeToken(t, "corp", "tok", t0.Add(24*time.Hour))
	var calls atomic.Int32
	var mu sync.Mutex
	now := t0
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	srv := portal(t, "tok", func() time.Time { return clock().Add(time.Hour) }, &calls)
	src := f.source("work", srv, clock)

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
	if again != first || calls.Load() != 1 {
		t.Fatalf("keys re-fetched with ten minutes left (calls=%d)", calls.Load())
	}
	mu.Lock()
	now = t0.Add(56 * time.Minute) // four minutes left: refreshed
	mu.Unlock()
	fresh, err := src.Keys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fresh.AccessKeyID == first.AccessKeyID || calls.Load() != 2 {
		t.Fatalf("keys not refreshed inside the margin (calls=%d, key=%s)", calls.Load(), fresh.AccessKeyID)
	}
}

// Concurrent first requests share one portal call.
func TestConcurrentKeysShareOneFetch(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	f.writeToken(t, "corp", "tok", t0.Add(8*time.Hour))
	var calls atomic.Int32
	srv := portal(t, "tok", func() time.Time { return t0.Add(time.Hour) }, &calls)
	src := f.source("work", srv, func() time.Time { return t0 })
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if _, err := src.Keys(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("%d portal calls for 16 concurrent first requests, want 1", calls.Load())
	}
}

// Every key set handed out stays in the history the scrubber is armed from,
// so a set replaced while a request is in flight is still redacted; the
// history is bounded.
func TestIssuedKeepsEveryKeySetBounded(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	f.writeToken(t, "corp", "tok", t0.Add(1000*time.Hour))
	var calls atomic.Int32
	now := t0
	srv := portal(t, "tok", func() time.Time { return now.Add(time.Hour) }, &calls)
	src := f.source("work", srv, func() time.Time { return now })
	for i := range maxIssued + 5 {
		now = t0.Add(time.Duration(i) * 2 * time.Hour)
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

func TestSSOFailuresNameTheFix(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f fixture)
		token string
		want  string
	}{
		{"no cached token", func(fixture) {}, "tok", "no cached SSO token; run `aws sso login --profile work`"},
		{"expired token", func(f fixture) { f.writeToken(t, "corp", "tok", t0.Add(-time.Minute)) }, "tok", "SSO session expired"},
		{"portal refuses token", func(f fixture) { f.writeToken(t, "corp", "stale", t0.Add(time.Hour)) }, "tok", "refused the cached token (401)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, ssoConfig, "")
			c.setup(f)
			var calls atomic.Int32
			srv := portal(t, c.token, func() time.Time { return t0.Add(time.Hour) }, &calls)
			_, err := f.source("work", srv, func() time.Time { return t0 }).Keys(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), `"work"`) {
				t.Fatalf("err = %v, want it to name the profile and contain %q", err, c.want)
			}
		})
	}
}

// The legacy SSO form keeps its settings on the profile and caches the token
// under the start URL rather than a session name.
func TestLegacySSOProfileUsesStartURLCacheKey(t *testing.T) {
	f := newFixture(t, `[profile old]
sso_start_url = https://legacy.awsapps.com/start
sso_region = us-west-2
sso_account_id = 111122223333
sso_role_name = Admin
`, "")
	f.writeToken(t, "https://legacy.awsapps.com/start", "legacy-tok", t0.Add(time.Hour))
	var calls atomic.Int32
	srv := portal(t, "legacy-tok", func() time.Time { return t0.Add(time.Hour) }, &calls)
	if _, err := f.source("old", srv, func() time.Time { return t0 }).Keys(context.Background()); err != nil {
		t.Fatalf("Keys: %v", err)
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
		{"[profile evil]\nsso_session = s\nsso_account_id = 1\nsso_role_name = r\n[sso-session s]\nsso_region = attacker.example/x\n", "", "evil", "is not an AWS region"},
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

func TestCheckIsOfflineAndReportsTheSession(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	f.writeToken(t, "corp", "secret-bearer-zq7", t0.Add(3*time.Hour))
	// No portal: Check must not need one.
	got, err := f.source("work", nil, func() time.Time { return t0 }).Check()
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !strings.Contains(got, "SSO session corp") || !strings.Contains(got, "2026-12-20T15:00:00Z") {
		t.Fatalf("Check = %q", got)
	}
	if strings.Contains(got, "secret-bearer-zq7") {
		t.Fatalf("Check leaked the token: %q", got)
	}
}

func TestPortalResponseIsBounded(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	f.writeToken(t, "corp", "tok", t0.Add(time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"roleCredentials":{"accessKeyId":"` + strings.Repeat("A", maxPortalBytes) + `"}}`))
	}))
	t.Cleanup(srv.Close)
	_, err := f.source("work", srv, func() time.Time { return t0 }).Keys(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v, want an oversized-response refusal", err)
	}
}

func TestIncompleteRoleKeysAreRefused(t *testing.T) {
	f := newFixture(t, ssoConfig, "")
	f.writeToken(t, "corp", "tok", t0.Add(time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"roleCredentials":{"accessKeyId":"ASIA","secretAccessKey":"s"}}`))
	}))
	t.Cleanup(srv.Close)
	_, err := f.source("work", srv, func() time.Time { return t0 }).Keys(context.Background())
	if err == nil || !strings.Contains(err.Error(), "incomplete role keys") {
		t.Fatalf("err = %v", err)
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
