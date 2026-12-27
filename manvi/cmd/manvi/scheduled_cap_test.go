package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// scheduledOnAModel records a wake-up from a local session, then makes the
// daemon's default provider the named one, served by its own mock.
func scheduledOnAModel(t *testing.T, provider string) (*scheduledRig, *e2eModel, func() error) {
	t.Helper()
	// An explicit Waylode home, so the test neither reads the developer's spend
	// caps nor counts as running without any.
	t.Setenv("WAYLODE_HOME", t.TempDir())
	for _, k := range []string{envBudgetDaily, envBudgetRun, envAnthropicBudget, envBudgetLedger, "WAYLODE_TOOL_CONFIG", "GITPULSE_TOOL_CONFIG", "WAYLODE_CONFIG_DIR", "WAYLODE_STATE_DIR"} {
		t.Setenv(k, "")
	}
	r := newScheduledRig(t, permissionModePlan, sayDone)
	sc := r.schedule(t, "continue")
	model := r.model
	if provider != "local" {
		model = &e2eModel{reply: sayDone, usage: map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12}}
		t.Setenv(flags.EnvKey(flags.LLMXAIBaseURL), model.start(t))
		t.Setenv("XAI_API_KEY", "fixture-xai-key")
		t.Setenv("MANVI_LLM_PROVIDER_DEFAULT", provider)
		t.Setenv("MANVI_MODEL", "grok-4.3")
	}
	return r, model, func() error { return r.wake(t, sc) }
}

func TestScheduledWakeUpOnAHostedModelNeedsADollarLimit(t *testing.T) {
	_, model, wake := scheduledOnAModel(t, "xai")
	err := wake()
	if err == nil || !strings.Contains(err.Error(), envBudgetDaily) {
		t.Fatalf("wake-up = %v, want a refusal naming %s", err, envBudgetDaily)
	}
	if n := len(model.seen()); n != 0 {
		t.Fatalf("a refused wake-up made %d model request(s)", n)
	}
}

func TestScheduledWakeUpOnAHostedModelRunsUnderALedgerCap(t *testing.T) {
	_, model, wake := scheduledOnAModel(t, "xai")
	t.Setenv(envBudgetDaily, "25")
	t.Setenv(envBudgetLedger, filepath.Join(t.TempDir(), "ledger.json"))
	if err := wake(); err != nil {
		t.Fatalf("wake-up under a cap: %v", err)
	}
	if len(model.seen()) == 0 {
		t.Fatal("the model was never asked")
	}
}

func TestScheduledWakeUpOnAHostedModelRunsUnderAWaylodeCap(t *testing.T) {
	_, model, wake := scheduledOnAModel(t, "xai")
	writeBreakers(t, `{"enabled":true,"daily_cap_usd":10}`)
	if err := wake(); err != nil {
		t.Fatalf("wake-up under a Waylode cap: %v", err)
	}
	if len(model.seen()) == 0 {
		t.Fatal("the model was never asked")
	}
}

func TestScheduledWakeUpOnALocalModelNeedsNoLimit(t *testing.T) {
	_, model, wake := scheduledOnAModel(t, "local")
	before := len(model.seen())
	if err := wake(); err != nil {
		t.Fatalf("local wake-up: %v", err)
	}
	if len(model.seen()) == before {
		t.Fatal("the model was never asked")
	}
}

func TestScheduledWakeUpRefusesAnUnusableCap(t *testing.T) {
	for name, set := range map[string]func(t *testing.T){
		"unreadable amount": func(t *testing.T) { t.Setenv(envBudgetDaily, "lots") },
		"relative ledger": func(t *testing.T) {
			t.Setenv(envBudgetDaily, "25")
			t.Setenv(envBudgetLedger, "ledger.json")
		},
		"corrupt breaker file": func(t *testing.T) { writeBreakers(t, "{") },
		"disabled breaker":     func(t *testing.T) { writeBreakers(t, `{"enabled":false,"daily_cap_usd":10}`) },
		"no caps in breaker": func(t *testing.T) {
			writeBreakers(t, `{"enabled":true,"daily_cap_usd":null,"session_cap_usd":null}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, model, wake := scheduledOnAModel(t, "xai")
			set(t)
			if err := wake(); err == nil {
				t.Fatal("wake-up ran with no usable cap")
			}
			if n := len(model.seen()); n != 0 {
				t.Fatalf("a refused wake-up made %d model request(s)", n)
			}
		})
	}
}

// /schedule keeps the schedule and says it would be refused.
func TestScheduleWarnsWhenTheWakeUpWouldBeRefused(t *testing.T) {
	r, _, _ := scheduledOnAModel(t, "local")
	t.Setenv("MANVI_LLM_PROVIDER_DEFAULT", "xai")
	t.Setenv("XAI_API_KEY", "fixture-xai-key")
	t.Setenv("MANVI_MODEL", "grok-4.3")
	s, err := r.host.session("S1")
	if err != nil {
		t.Fatal(err)
	}
	s.detach()
	r.host.reg = scheduledTestRegistry(t)
	var out bytes.Buffer
	if _, err := handleScheduleSlashCommand(t.Context(), commandEnv{host: r.host, sessionID: "S1", out: &out}, []string{"10m", "later"}); err != nil {
		t.Fatalf("/schedule: %v", err)
	}
	for _, want := range []string{"scheduled ", "would be refused", envBudgetDaily} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("/schedule output lacks %q:\n%s", want, out.String())
		}
	}
}

// The daemon /schedule starts never gets a provider key from the environment, so
// a wake-up that needs one is warned about, by the variable's name only.
func TestScheduleWarnsAboutAKeyTheDaemonWillNotHave(t *testing.T) {
	const key = "fixture-xai-key"
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string // the variable named, "" for no warning
	}{
		{name: "hosted key in the environment", env: map[string]string{
			"MANVI_LLM_PROVIDER_DEFAULT": "xai", "MANVI_MODEL": "grok-4.3", "XAI_API_KEY": "", "GROK_API_KEY": key}, want: "GROK_API_KEY"},
		{name: "local server with no key"},
		{name: "local server with a key", env: map[string]string{"LOCAL_API_KEY": key}, want: "LOCAL_API_KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _ := scheduledOnAModel(t, "local")
			for _, k := range []string{"LOCAL_API_KEY", "OPENAI_API_KEY"} {
				t.Setenv(k, "")
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			s, err := r.host.session("S1")
			if err != nil {
				t.Fatal(err)
			}
			s.detach()
			r.host.reg = scheduledTestRegistry(t)
			var out bytes.Buffer
			if _, err := handleScheduleSlashCommand(t.Context(), commandEnv{host: r.host, sessionID: "S1", out: &out}, []string{"10m", "later"}); err != nil {
				t.Fatalf("/schedule: %v", err)
			}
			got := out.String()
			if !strings.Contains(got, "scheduled ") {
				t.Errorf("nothing was scheduled:\n%s", got)
			}
			if tc.want == "" {
				if strings.Contains(got, "API_KEY") {
					t.Errorf("a keyless wake-up is warned about:\n%s", got)
				}
				return
			}
			for _, want := range []string{tc.want, "manvi serve --listen", "unless"} {
				if !strings.Contains(got, want) {
					t.Errorf("/schedule output lacks %q:\n%s", want, got)
				}
			}
			if strings.Contains(got, key) {
				t.Errorf("/schedule printed the key:\n%s", got)
			}
		})
	}
}

// What is said depends on what can be known: a store the daemon reads needs no
// warning, a daemon this terminal started surely lacks the key, and one that was
// already running may have been given it.
func TestWakeUpKeyWarningClaimsOnlyWhatIsKnown(t *testing.T) {
	const socket = "/run/my dir/serve.sock"
	inEnv := credentials.NewSecret("fixture-xai-key", "XAI_API_KEY")
	onFD := credentials.NewSecret("fixture-xai-key", "credential fd")
	for _, tc := range []struct {
		name            string
		provider        string
		secret          credentials.Secret
		daemonHas, ours bool
		want, not       []string
	}{
		{"none held", "local", credentials.Secret{}, false, true, nil, nil},
		{"in a store the daemon reads", "anthropic", inEnv, true, true, nil, nil},
		{"daemon started here", "xai", inEnv, false, true,
			[]string{"this wake-up will fail:", "XAI_API_KEY", "manvi serve --listen '" + socket + "' --schedules"}, []string{"unless"}},
		{"daemon already running", "xai", inEnv, false, false,
			[]string{"will fail unless", "XAI_API_KEY", "manvi serve --listen '" + socket + "' --schedules"}, []string{"will fail:"}},
		{"local servers may not check", "local", credentials.NewSecret("fixture-xai-key", "LOCAL_API_KEY"), false, true,
			[]string{"may fail", "LOCAL_API_KEY"}, []string{"will fail"}},
		{"handed over by a host", "xai", onFD, false, false,
			[]string{"will fail unless", "XAI_API_KEY"}, []string{"credential fd in its environment"}},
	} {
		got := wakeUpKeyWarning(tc.provider, tc.secret, tc.daemonHas, tc.ours, socket)
		if len(tc.want) == 0 && got != "" {
			t.Errorf("%s: %q", tc.name, got)
		}
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q lacks %q", tc.name, got, w)
			}
		}
		for _, w := range append(tc.not, "fixture-xai-key") {
			if strings.Contains(got, w) {
				t.Errorf("%s: %q says %q", tc.name, got, w)
			}
		}
	}
}

func writeBreakers(t *testing.T, body string) {
	t.Helper()
	dir := filepath.Join(os.Getenv("WAYLODE_HOME"), "config")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "spend-breakers.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
