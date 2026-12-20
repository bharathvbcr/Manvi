package serve

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func TestParseManagedIsolation(t *testing.T) {
	// Absent or null is allowed (backward-compatible Native mode).
	if pol, err := parseManagedIsolation(nil); err != nil || pol != nil {
		t.Fatalf("parseManagedIsolation(nil) = (%+v, %v), want (nil, nil)", pol, err)
	}
	if pol, err := parseManagedIsolation(json.RawMessage("null")); err != nil || pol != nil {
		t.Fatalf("parseManagedIsolation(null) = (%+v, %v), want (nil, nil)", pol, err)
	}

	// Valid Contained policy parses cleanly.
	raw := json.RawMessage(`{"posture":"contained","runtime":"auto","egress":{"mode":"allowlist","allowed_domains":["api.anthropic.com"],"deny_raw_ips":true}}`)
	pol, err := parseManagedIsolation(raw)
	if err != nil {
		t.Fatalf("parseManagedIsolation(valid) error: %v", err)
	}
	if pol == nil || pol.Posture != sandbox.PostureContained || pol.Egress.Mode != sandbox.EgressAllowlist {
		t.Fatalf("unexpected parsed policy: %+v", pol)
	}

	// Invalid posture fails closed.
	if _, err := parseManagedIsolation(json.RawMessage(`{"posture":"bogus"}`)); err == nil {
		t.Fatal("expected error for invalid isolation posture")
	}
	// Invalid egress mode fails closed.
	if _, err := parseManagedIsolation(json.RawMessage(`{"posture":"contained","egress":{"mode":"bogus"}}`)); err == nil {
		t.Fatal("expected error for invalid isolation egress mode")
	}
}

func TestResolveManagedIsolationPostures(t *testing.T) {
	// Ensure outer container env vars are cleared for deterministic testing.
	t.Setenv("WAYLODE_ISOLATION_POSTURE", "")
	t.Setenv("WAYLODE_SANDBOX_OWNER", "")
	t.Setenv("WAYLODE_CONTAINER_RUNTIME", "")

	// 1. Native / omitted policy returns OwnerNone + PostureNative.
	eff, env, err := resolveManagedIsolation(t.Context(), "claude", "build", nil)
	if err != nil {
		t.Fatalf("resolveManagedIsolation(nil) error: %v", err)
	}
	if eff.Posture != sandbox.PostureNative || eff.Owner != sandbox.OwnerNone || len(env) != 0 {
		t.Fatalf("native receipt = %+v, env = %v", eff, env)
	}

	// 2. Contained for provider-owned sandboxes (claude, codex, agy) uses provider-first owner.
	for _, tc := range []struct {
		provider string
		want     sandbox.SandboxOwner
	}{
		{"claude", sandbox.OwnerProviderClaude},
		{"codex", sandbox.OwnerProviderCodex},
		{"agy", sandbox.OwnerProviderAgy},
	} {
		pol := &sandbox.IsolationPolicy{
			Posture: sandbox.PostureContained,
			Egress: sandbox.EgressPolicy{
				Mode:           sandbox.EgressAllowlist,
				AllowedDomains: []string{"api.anthropic.com"},
			},
		}
		eff, env, err := resolveManagedIsolation(t.Context(), tc.provider, "build", pol)
		if err != nil {
			t.Fatalf("resolveManagedIsolation(%s, contained) error: %v", tc.provider, err)
		}
		if eff.Owner != tc.want || eff.Posture != sandbox.PostureContained || eff.EgressMode != sandbox.EgressAllowlist {
			t.Fatalf("resolveManagedIsolation(%s) = %+v, want owner=%s posture=contained egress=allowlist", tc.provider, eff, tc.want)
		}
		joined := strings.Join(env, "\n")
		if !strings.Contains(joined, "WAYLODE_ISOLATION_POSTURE=contained") || !strings.Contains(joined, "WAYLODE_SANDBOX_OWNER="+string(tc.want)) {
			t.Fatalf("resolveManagedIsolation(%s) env = %v, missing isolation vars", tc.provider, env)
		}
	}

	// 3. Claude in bypass mode cannot enforce Contained without an outer container.
	if _, _, err := resolveManagedIsolation(t.Context(), "claude", "bypass", &sandbox.IsolationPolicy{Posture: sandbox.PostureContained}); err == nil {
		t.Fatal("expected fail-closed error for claude bypass mode under Contained posture")
	}

	// 4. Container posture fails closed outside a container boundary.
	if _, _, err := resolveManagedIsolation(t.Context(), "claude", "build", &sandbox.IsolationPolicy{Posture: sandbox.PostureContainer}); err == nil {
		t.Fatal("expected fail-closed error for Container posture outside container boundary")
	}

	// 5. Container posture succeeds when running inside a verified container boundary.
	t.Setenv("WAYLODE_SANDBOX_OWNER", string(sandbox.OwnerOCIContainer))
	eff, env, err = resolveManagedIsolation(t.Context(), "claude", "build", &sandbox.IsolationPolicy{
		Posture: sandbox.PostureContainer,
		Runtime: sandbox.RuntimeDocker,
		Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressDenyAll},
	})
	if err != nil {
		t.Fatalf("resolveManagedIsolation(container) error: %v", err)
	}
	if eff.Posture != sandbox.PostureContainer || eff.Owner != sandbox.OwnerOCIContainer || eff.EgressMode != sandbox.EgressDenyAll {
		t.Fatalf("container receipt = %+v", eff)
	}
	if !strings.Contains(strings.Join(env, "\n"), "WAYLODE_ISOLATION_POSTURE=container") {
		t.Fatalf("container env missing WAYLODE_ISOLATION_POSTURE=container: %v", env)
	}
}

func TestManagedIsolationContractFieldsMatchSchema(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}
	for name, typ := range map[string]reflect.Type{
		"ManagedPrepareParams": reflect.TypeFor[ManagedPrepareParams](),
		"ManagedPrepared":      reflect.TypeFor[ManagedPrepared](),
	} {
		desc := describeType(typ)
		if name == "ManagedPrepareParams" {
			f := desc.Fields["isolation"]
			if f == nil || f.Required {
				t.Fatalf("ManagedPrepareParams.isolation must be optional, got %+v", f)
			}
		}
		if name == "ManagedPrepared" {
			f := desc.Fields["effective_isolation"]
			if f == nil || f.Required {
				t.Fatalf("ManagedPrepared.effective_isolation must be optional, got %+v", f)
			}
		}
		want, _ := json.Marshal(desc)
		got, _ := json.Marshal(committed.Types[name])
		if !bytes.Equal(want, got) {
			t.Fatalf("%s in %s differs from Go type:\n got  %s\n want %s", name, contractPath, got, want)
		}
	}
}
