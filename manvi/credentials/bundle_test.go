package credentials

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestProviderEnvIncludesBedrockCompanionAndRoutingVars(t *testing.T) {
	withheld := "," + strings.Join(ProviderEnv(), ",") + ","
	want := []string{
		"AWS_ACCESS_KEY_ID",
		"AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN",
		"AWS_BEARER_TOKEN_BEDROCK",
		"AWS_PROFILE",
		AnthropicWorkspaceEnv,
		AnthropicFallbackWorkspaceEnv,
		"ANTHROPIC_AUTH_TOKEN",
	}
	for _, name := range want {
		if !strings.Contains(withheld, ","+name+",") {
			t.Errorf("%s is missing from ProviderEnv(); child processes would inherit it", name)
		}
	}
}

func TestBundleNeverRendersItself(t *testing.T) {
	const (
		ak = "AKIA-DO-NOT-LOG-ACCESS-KEY"
		sk = "secret-do-not-log-aws-secret-key"
		st = "session-do-not-log-aws-token-value"
	)
	r := resolverWith(map[string]string{
		"AWS_ACCESS_KEY_ID":     ak,
		"AWS_SECRET_ACCESS_KEY": sk,
		"AWS_SESSION_TOKEN":     st,
	})
	b, err := r.ResolveBundle("bedrock")
	if err != nil {
		t.Fatalf("ResolveBundle: %v", err)
	}
	type holder struct {
		B Bundle
	}
	h := holder{B: b}
	encoded, err := json.Marshal(h)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	renderings := map[string]string{
		"String":       b.String(),
		"%s":           fmt.Sprintf("%s", b),
		"%v":           fmt.Sprintf("%v", b),
		"%+v":          fmt.Sprintf("%+v", b),
		"%#v":          fmt.Sprintf("%#v", b),
		"%q":           fmt.Sprintf("%q", b),
		"struct %+v":   fmt.Sprintf("%+v", h),
		"struct %#v":   fmt.Sprintf("%#v", h),
		"json.Marshal": string(encoded),
	}
	for label, text := range renderings {
		for _, secret := range []string{ak, sk, st} {
			if strings.Contains(text, secret) {
				t.Errorf("%s leaked %q: %s", label, secret, text)
			}
		}
	}
}

func TestResolveBundleBedrockEnvOverridesAndStatuses(t *testing.T) {
	const (
		envAK     = "AKIA-ENV-ACCESS-KEY-01"
		envSK     = "env-secret-access-key-012345"
		envST     = "env-session-token-0123456789"
		ovAK      = "AKIA-OVERRIDE-ACCESS-KEY-99"
		ovSK      = "override-secret-access-key-99"
		ovST      = "override-session-token-99999"
		ovBearer  = "bedrock-bearer-token-override-123"
	)

	// 1. Environment resolution of STS/SSO temporary credentials.
	r := resolverWith(map[string]string{
		"AWS_ACCESS_KEY_ID":     envAK,
		"AWS_SECRET_ACCESS_KEY": envSK,
		"AWS_SESSION_TOKEN":     envST,
		"AWS_PROFILE":           "production-profile",
	})
	b, err := r.ResolveBundle("bedrock")
	if err != nil {
		t.Fatalf("ResolveBundle(bedrock): %v", err)
	}
	if !b.Present() || b.Provider() != "bedrock" {
		t.Fatalf("unexpected bundle metadata: present=%v provider=%q", b.Present(), b.Provider())
	}
	if _, ok := b.Get("AWS_PROFILE"); ok {
		t.Fatal("non-secret routing field AWS_PROFILE must not be included in ResolveBundle")
	}
	for name, want := range map[string]string{
		"AWS_ACCESS_KEY_ID":     envAK,
		"AWS_SECRET_ACCESS_KEY": envSK,
		"AWS_SESSION_TOKEN":     envST,
	} {
		sec, ok := b.Get(name)
		if !ok {
			t.Fatalf("bundle missing %s", name)
		}
		if got := mustReveal(t, sec); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	// Statuses must not disclose any newly sealed Bedrock secret value.
	statusJSON, err := json.Marshal(r.Statuses())
	if err != nil {
		t.Fatalf("json.Marshal(Statuses): %v", err)
	}
	for _, secret := range []string{envAK, envSK, envST} {
		if strings.Contains(string(statusJSON), secret) {
			t.Fatalf("Statuses() leaked %q: %s", secret, statusJSON)
		}
	}

	// 2. SetBundle overrides env without mutating process env.
	r.SetBundle("bedrock", map[string]Secret{
		"AWS_ACCESS_KEY_ID":     NewSecret(ovAK, "in-process"),
		"AWS_SECRET_ACCESS_KEY": NewSecret(ovSK, "in-process"),
		"AWS_SESSION_TOKEN":     NewSecret(ovST, "in-process"),
	})
	b, err = r.ResolveBundle("bedrock")
	if err != nil {
		t.Fatalf("ResolveBundle after SetBundle: %v", err)
	}
	for name, want := range map[string]string{
		"AWS_ACCESS_KEY_ID":     ovAK,
		"AWS_SECRET_ACCESS_KEY": ovSK,
		"AWS_SESSION_TOKEN":     ovST,
	} {
		sec, ok := b.Get(name)
		if !ok || mustReveal(t, sec) != want {
			t.Errorf("override %s = %q (ok=%v), want %q", name, mustReveal(t, sec), ok, want)
		}
	}

	// Clearing one SetVar override falls back to env for that field only.
	r.SetVar("bedrock", "AWS_SESSION_TOKEN", Secret{})
	b, err = r.ResolveBundle("bedrock")
	if err != nil {
		t.Fatalf("ResolveBundle after clearing AWS_SESSION_TOKEN: %v", err)
	}
	if sec, ok := b.Get("AWS_SESSION_TOKEN"); !ok || mustReveal(t, sec) != envST {
		t.Errorf("AWS_SESSION_TOKEN after clear = %q (ok=%v), want env %q", mustReveal(t, sec), ok, envST)
	}

	// 3. Provider-level Set override with bearer source is visible in ResolveBundle.
	r2 := resolverWith(nil)
	r2.Set("bedrock", NewSecret(ovBearer, "AWS_BEARER_TOKEN_BEDROCK"))
	b2, err := r2.ResolveBundle("bedrock")
	if err != nil {
		t.Fatalf("ResolveBundle with provider-level Set: %v", err)
	}
	if sec, ok := b2.Get("AWS_BEARER_TOKEN_BEDROCK"); !ok || mustReveal(t, sec) != ovBearer {
		t.Fatalf("bearer = %q (ok=%v), want %q", mustReveal(t, sec), ok, ovBearer)
	}

	// 4. Empty optional provider returns empty bundle, no error; non-optional returns *ErrMissing.
	empty := resolverWith(nil)
	eb, err := empty.ResolveBundle("bedrock")
	if err != nil || eb.Present() {
		t.Fatalf("empty bedrock ResolveBundle = (%v, %v), want absent bundle and nil error", eb.Present(), err)
	}
	if _, err := empty.ResolveBundle("anthropic"); !errors.As(err, new(*ErrMissing)) {
		t.Fatalf("empty anthropic ResolveBundle err = %v, want *ErrMissing", err)
	}

	// 5. Failed seal in SetVar fails closed in ResolveBundle.
	rFail := resolverWith(nil)
	rFail.SetVar("bedrock", "AWS_SESSION_TOKEN", Secret{source: "in-process", length: 20, err: ErrLockedMemory})
	if _, err := rFail.ResolveBundle("bedrock"); !errors.Is(err, ErrLockedMemory) {
		t.Fatalf("ResolveBundle with failed seal = %v, want ErrLockedMemory", err)
	}
}

func TestWatchAllScrubsAllSecretRolesAndExcludesRoutingFields(t *testing.T) {
	secrets := map[string]string{
		"ANTHROPIC_API_KEY":          "sk-ant-primary-secret-0123456789",
		"ANTHROPIC_AUTH_TOKEN":       "ant-auth-related-bearer-01234567",
		AnthropicFallbackKeyEnv:      "sk-ant-fallback-secret-987654321",
		"XAI_API_KEY":                "xai-primary-secret-value-1111111",
		"GROK_API_KEY":               "grok-secondary-secret-val-222222",
		"AWS_BEARER_TOKEN_BEDROCK":   "bedrock-bearer-secret-3333333333",
		"AWS_ACCESS_KEY_ID":          "AKIAWATCHALLCOMPANION01",
		"AWS_SECRET_ACCESS_KEY":      "aws-secret-access-key-4444444444",
		"AWS_SESSION_TOKEN":          "aws-session-token-55555555555555",
	}
	routing := map[string]string{
		AnthropicWorkspaceEnv:         "wrkspc_primary_routing_value",
		AnthropicFallbackWorkspaceEnv: "wrkspc_fallback_routing_value",
		"AWS_PROFILE":                 "bedrock-dev-profile-name",
	}
	env := map[string]string{}
	for k, v := range secrets {
		env[k] = v
	}
	for k, v := range routing {
		env[k] = v
	}

	r := resolverWith(env)
	const overrideVal = "in-process-override-secret-666666"
	r.SetVar("gemini", "GEMINI_API_KEY", NewSecret(overrideVal, "in-process"))

	s := NewScrubber()
	s.WatchAll(r)

	for name, val := range secrets {
		out := s.Clean("leaked " + val + " end")
		if strings.Contains(out, val) {
			t.Errorf("WatchAll failed to scrub %s (%q): %s", name, val, out)
		}
		if strings.HasPrefix(out, Withheld) {
			t.Fatalf("scrubber unexpectedly unarmed: %s", out)
		}
	}
	if out := s.Clean("override " + overrideVal); strings.Contains(out, overrideVal) {
		t.Errorf("WatchAll failed to scrub SetVar override: %s", out)
	}

	for name, val := range routing {
		input := "diagnostic " + name + "=" + val
		if out := s.Clean(input); out != input {
			t.Errorf("routing field %s (%q) was unexpectedly scrubbed: got %q, want %q", name, val, out, input)
		}
	}
}

func TestWatchAllUnarmsOnCompanionAndRelatedSealFailure(t *testing.T) {
	t.Run("companion SetVar seal error", func(t *testing.T) {
		r := resolverWith(nil)
		r.SetVar("bedrock", "AWS_SESSION_TOKEN", Secret{source: "in-process", length: 24, err: ErrLockedMemory})
		s := NewScrubber()
		s.WatchAll(r)
		assertWithheld(t, s.Clean("ordinary text"))
	})

	t.Run("related env seal error", func(t *testing.T) {
		r := resolverWith(map[string]string{
			"ANTHROPIC_AUTH_TOKEN": "ant-related-seal-fail-0123456789",
		})
		failProbeOnCall(t, 1)
		s := NewScrubber()
		s.WatchAll(r)
		assertWithheld(t, s.Clean("ordinary text"))
	})
}

func TestResolveBundleAndWatchAllZeroProbesSteadyState(t *testing.T) {
	r := resolverWith(map[string]string{
		"AWS_ACCESS_KEY_ID":     "AKIASTEADYSTATE01234",
		"AWS_SECRET_ACCESS_KEY": "steady-state-aws-secret-key-012345",
		"AWS_SESSION_TOKEN":     "steady-state-aws-session-token-012",
		"ANTHROPIC_AUTH_TOKEN":  "steady-state-anthropic-auth-token1",
	})
	// Warm Resolver cache and Scrubber once.
	if _, err := r.ResolveBundle("bedrock"); err != nil {
		t.Fatalf("warm ResolveBundle: %v", err)
	}
	s := NewScrubber()
	s.WatchAll(r)

	var probes atomic.Int64
	saved := lockedMemoryProbe
	lockedMemoryProbe = func(pages int) error {
		probes.Add(1)
		return saved(pages)
	}
	t.Cleanup(func() { lockedMemoryProbe = saved })

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				b, err := r.ResolveBundle("bedrock")
				if err != nil {
					t.Errorf("ResolveBundle: %v", err)
					return
				}
				if _, ok := b.Get("AWS_SESSION_TOKEN"); !ok {
					t.Errorf("missing AWS_SESSION_TOKEN")
					return
				}
				s.WatchAll(r)
				_ = s.Clean("hello world")
			}
		}()
	}
	wg.Wait()

	if got := probes.Load(); got != 0 {
		t.Fatalf("steady-state ResolveBundle+WatchAll triggered %d lockedMemoryProbe call(s), want 0", got)
	}
}
