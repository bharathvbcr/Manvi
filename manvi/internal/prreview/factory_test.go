package prreview

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func writeSigningKeyFile(t *testing.T, dir, keyID string, priv ed25519.PrivateKey) string {
	t.Helper()
	raw, err := json.Marshal(dc.SigningKey{
		KeyID:      keyID,
		PrivateKey: base64.StdEncoding.EncodeToString(priv),
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "signing-key.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProviderChoiceAndRedactionConfig(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", bedrock.Name},
		{"  ", bedrock.Name},
		{"bedrock", bedrock.Name},
		{"BEDROCK", bedrock.Name},
		{"anthropic", anthropic.Name},
		{"local", local.Name},
	} {
		got, err := ProviderChoice(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("ProviderChoice(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}

	if _, err := ProviderChoice("openai"); !errors.Is(err, serve.ErrPRReviewProviderNotAllowed) {
		t.Fatalf("ProviderChoice(openai) = %v, want ErrPRReviewProviderNotAllowed", err)
	}

	if req, allow := RedactionConfig("anthropic", "", ""); !req || allow {
		t.Fatalf("RedactionConfig(anthropic, '', '') = (%v, %v), want (true, false)", req, allow)
	}
	if req, allow := RedactionConfig("local", "", ""); req || allow {
		t.Fatalf("RedactionConfig(local, '', '') = (%v, %v), want (false, false)", req, allow)
	}
	// Fallback to MANVI_LLM_PROVIDER_DEFAULT=local when MANVI_PR_REVIEW_PROVIDER is blank.
	if req, allow := RedactionConfig("", "local", ""); req || allow {
		t.Fatalf("RedactionConfig('', local, '') = (%v, %v), want (false, false)", req, allow)
	}
	if req, allow := RedactionConfig("  ", "local", ""); req || allow {
		t.Fatalf("RedactionConfig('  ', local, '') = (%v, %v), want (false, false)", req, allow)
	}
	// Explicit MANVI_PR_REVIEW_PROVIDER takes precedence over MANVI_LLM_PROVIDER_DEFAULT.
	if req, allow := RedactionConfig("bedrock", "local", ""); !req || allow {
		t.Fatalf("RedactionConfig(bedrock, local, '') = (%v, %v), want (true, false)", req, allow)
	}
	if req, allow := RedactionConfig("anthropic", "local", ""); !req || allow {
		t.Fatalf("RedactionConfig(anthropic, local, '') = (%v, %v), want (true, false)", req, allow)
	}
	// Disallowed fallback fails closed (requires dcredact).
	if req, allow := RedactionConfig("", "openai", ""); !req || allow {
		t.Fatalf("RedactionConfig('', openai, '') = (%v, %v), want (true, false)", req, allow)
	}
	// Both blank defaults to bedrock (requires dcredact).
	if req, allow := RedactionConfig("", "", ""); !req || allow {
		t.Fatalf("RedactionConfig('', '', '') = (%v, %v), want (true, false)", req, allow)
	}
}

func TestLoadSigningKeyFailClosed(t *testing.T) {
	if _, _, err := LoadSigningKey("", true); err == nil {
		t.Fatalf("expected error when signing key is required and empty")
	}
	if keyID, priv, err := LoadSigningKey("", false); err != nil || keyID != "" || priv != nil {
		t.Fatalf("optional empty signing key = (%q, %v, %v), want empty nil nil", keyID, priv, err)
	}

	tmp := t.TempDir()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	// Reserved ephemeral key ID must be rejected.
	ephemeralPath := writeSigningKeyFile(t, tmp, serve.PRReviewEphemeralKeyID, priv)
	if _, _, err := LoadSigningKey(ephemeralPath, true); err == nil {
		t.Fatalf("expected reserved ephemeral key_id to be rejected")
	}

	// Valid key loads cleanly.
	validPath := writeSigningKeyFile(t, tmp, "manvi-worker-prod-1", priv)
	gotID, gotPriv, err := LoadSigningKey(validPath, true)
	if err != nil {
		t.Fatalf("LoadSigningKey valid: %v", err)
	}
	if gotID != "manvi-worker-prod-1" || !gotPriv.Equal(priv) {
		t.Fatalf("unexpected key loaded: id=%q", gotID)
	}
}

func TestNewProviderFactoryRoutesAnthropicWithoutBedrockFallback(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-key-0123456789")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:18080")

	factory := NewProviderFactory(ProviderFactoryConfig{
		Getenv: func(k string) string {
			if k == ProviderEnv {
				return anthropic.Name
			}
			return ""
		},
	})
	provider, model, err := factory(context.Background())
	if err != nil {
		t.Fatalf("NewProviderFactory(anthropic): %v", err)
	}
	if provider == nil || provider.Name() != anthropic.Name {
		t.Fatalf("expected anthropic provider, got %v", provider)
	}
	if model != DefaultAnthropicModel {
		t.Fatalf("expected default anthropic model %q, got %q", DefaultAnthropicModel, model)
	}
}

func TestNewProviderFactoryFallbackAndPrecedence(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-key-0123456789")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:18080")
	t.Setenv("MANVI_LLM_LOCAL_BASE_URL", "http://127.0.0.1:11434/v1")

	envFrom := func(vals map[string]string) func(string) string {
		return func(k string) string { return vals[k] }
	}

	t.Run("falls back to MANVI_LLM_PROVIDER_DEFAULT=anthropic when MANVI_PR_REVIEW_PROVIDER is blank", func(t *testing.T) {
		for _, prEnv := range []string{"", "   "} {
			factory := NewProviderFactory(ProviderFactoryConfig{
				Getenv: envFrom(map[string]string{
					ProviderEnv:                  prEnv,
					"MANVI_LLM_PROVIDER_DEFAULT": anthropic.Name,
				}),
			})
			provider, model, err := factory(context.Background())
			if err != nil {
				t.Fatalf("prEnv=%q: unexpected err: %v", prEnv, err)
			}
			if provider == nil || provider.Name() != anthropic.Name {
				t.Fatalf("prEnv=%q: got provider %v, want %q", prEnv, provider, anthropic.Name)
			}
			if model != DefaultAnthropicModel {
				t.Fatalf("prEnv=%q: got model %q, want %q", prEnv, model, DefaultAnthropicModel)
			}
		}
	})

	t.Run("falls back to MANVI_LLM_PROVIDER_DEFAULT=local when MANVI_PR_REVIEW_PROVIDER is blank", func(t *testing.T) {
		reg := flags.New()
		if err := flags.DefineHarnessFlags(reg); err != nil {
			t.Fatal(err)
		}
		factory := NewProviderFactory(ProviderFactoryConfig{
			Registry: reg,
			Getenv: envFrom(map[string]string{
				ProviderEnv:                  "",
				"MANVI_LLM_PROVIDER_DEFAULT": local.Name,
				"MANVI_MODEL":                "qwen3.8:27b-mlx",
			}),
		})
		provider, model, err := factory(context.Background())
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if provider == nil || provider.Name() != local.Name {
			t.Fatalf("got provider %v, want %q", provider, local.Name)
		}
		if model != "qwen3.8:27b-mlx" {
			t.Fatalf("got model %q, want qwen3.8:27b-mlx", model)
		}
	})

	t.Run("explicit MANVI_PR_REVIEW_PROVIDER=bedrock overrides MANVI_LLM_PROVIDER_DEFAULT=anthropic", func(t *testing.T) {
		factory := NewProviderFactory(ProviderFactoryConfig{
			Getenv: envFrom(map[string]string{
				ProviderEnv:                  bedrock.Name,
				"MANVI_LLM_PROVIDER_DEFAULT": anthropic.Name,
			}),
		})
		provider, model, err := factory(context.Background())
		if err != nil || provider != nil || model != "" {
			t.Fatalf("got (%v, %q, %v), want (nil, \"\", nil)", provider, model, err)
		}
	})

	t.Run("explicit MANVI_PR_REVIEW_PROVIDER=anthropic overrides MANVI_LLM_PROVIDER_DEFAULT=local", func(t *testing.T) {
		factory := NewProviderFactory(ProviderFactoryConfig{
			Getenv: envFrom(map[string]string{
				ProviderEnv:                  anthropic.Name,
				"MANVI_LLM_PROVIDER_DEFAULT": local.Name,
			}),
		})
		provider, _, err := factory(context.Background())
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if provider == nil || provider.Name() != anthropic.Name {
			t.Fatalf("got provider %v, want %q", provider, anthropic.Name)
		}
	})

	t.Run("defaults to bedrock when both env vars are blank", func(t *testing.T) {
		factory := NewProviderFactory(ProviderFactoryConfig{
			Getenv: envFrom(map[string]string{
				ProviderEnv:                  " ",
				"MANVI_LLM_PROVIDER_DEFAULT": "",
			}),
		})
		provider, model, err := factory(context.Background())
		if err != nil || provider != nil || model != "" {
			t.Fatalf("got (%v, %q, %v), want (nil, \"\", nil)", provider, model, err)
		}
	})

	t.Run("fails closed on disallowed MANVI_LLM_PROVIDER_DEFAULT fallback", func(t *testing.T) {
		factory := NewProviderFactory(ProviderFactoryConfig{
			Getenv: envFrom(map[string]string{
				ProviderEnv:                  "",
				"MANVI_LLM_PROVIDER_DEFAULT": "openai",
			}),
		})
		_, _, err := factory(context.Background())
		if !errors.Is(err, serve.ErrPRReviewProviderNotAllowed) {
			t.Fatalf("got err=%v, want serve.ErrPRReviewProviderNotAllowed", err)
		}
	})
}

func TestNewModuleWiresDepsAndRunsCleanup(t *testing.T) {
	sockPath := shortLappiSocketPath(t)
	cleaned := false

	mod, cleanup, err := NewModule(ModuleConfig{
		Getenv: func(k string) string {
			if k == "LAPPI_SOCKET" {
				return sockPath
			}
			return ""
		},
		MapBinary:     "/usr/local/bin/devmap",
		GrepBinary:    "/usr/local/bin/dcgrep",
		RedactBinary:  "/usr/local/bin/dcredact",
		ExtraCleanups: []func(){func() { cleaned = true }},
	})
	if err != nil {
		t.Fatalf("NewModule: %v", err)
	}
	if mod.Deps.NewProvider == nil {
		t.Fatalf("expected non-nil NewProvider")
	}
	if mod.Deps.Devmap == nil {
		t.Fatalf("expected non-nil Devmap")
	}
	if mod.Deps.LappiTriage == nil {
		t.Fatalf("expected non-nil LappiTriage when LAPPI_SOCKET is configured")
	}
	if mod.Deps.CredentialsScrubber == nil || mod.Deps.RearmCredentials == nil {
		t.Fatalf("expected non-nil CredentialsScrubber and RearmCredentials")
	}
	if mod.Deps.GrepBinary != "/usr/local/bin/dcgrep" {
		t.Fatalf("expected GrepBinary to be wired, got %q", mod.Deps.GrepBinary)
	}

	cleanup()
	cleanup() // idempotent
	if !cleaned {
		t.Fatalf("expected cleanup callback to run")
	}
}

func TestNewModulePropagatesHostprogramRefused(t *testing.T) {
	mapComp := hostprogram.Setting("MANVI_MAP_BINARY", "devmap", "off")
	verifyComp := hostprogram.Setting("MANVI_VERIFY_BINARY", "dcverify", "dcverify")
	grepComp := hostprogram.Setting("MANVI_GREP_BINARY", "dcgrep", "none")

	mod, cleanup, err := NewModule(ModuleConfig{
		Getenv:          func(string) string { return "" },
		MapBinary:       mapComp.Path,
		MapChosen:       mapComp.Chosen,
		MapRefused:      mapComp.Refused,
		VerifierBinary:  verifyComp.Path,
		VerifierChosen:  verifyComp.Chosen,
		VerifierRefused: verifyComp.Refused,
		GrepBinary:      grepComp.Path,
		GrepChosen:      grepComp.Chosen,
		GrepRefused:     grepComp.Refused,
	})
	if err != nil {
		t.Fatalf("NewModule: %v", err)
	}
	defer cleanup()

	if mod.Deps.VerifierRefused != verifyComp.Refused {
		t.Errorf("VerifierRefused = %q, want %q", mod.Deps.VerifierRefused, verifyComp.Refused)
	}
	if mod.Deps.GrepRefused != grepComp.Refused {
		t.Errorf("GrepRefused = %q, want %q", mod.Deps.GrepRefused, grepComp.Refused)
	}

	// Devmap pool created by NewModule must return the refusal error instead of
	// an exec error on the synthetic /manvi-... path.
	dm := mod.Deps.Devmap(context.Background(), t.TempDir())
	_, statusErr := dm.Status(context.Background())
	if statusErr == nil {
		t.Fatal("expected Devmap.Status refusal error, got nil")
	}
	if statusErr.Error() != mapComp.Refused {
		t.Errorf("Devmap.Status err = %q, want %q", statusErr.Error(), mapComp.Refused)
	}
}

// shortLappiSocketPath returns a socket path under a short directory. A
// t.TempDir() path can exceed macOS's 104-byte Unix socket limit, which
// lappi.NewClient refuses, so POSIX hosts use /tmp; Windows has no /tmp and
// its own temp directory is short enough.
func shortLappiSocketPath(t *testing.T) string {
	t.Helper()
	parent := "/tmp"
	if runtime.GOOS == "windows" {
		parent = ""
	}
	dir, err := os.MkdirTemp(parent, "manvi-lappi-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "lappi.sock")
}
