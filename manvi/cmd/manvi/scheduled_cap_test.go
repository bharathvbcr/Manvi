package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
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
