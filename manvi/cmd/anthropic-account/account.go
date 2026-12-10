package main

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/anthropicaccount"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// Account selection and the Keychain read live in package anthropicaccount,
// which manvi also uses; these names keep the launcher's own spelling of them.
const (
	registryName   = anthropicaccount.RegistryName
	markerName     = anthropicaccount.MarkerName
	keychainPrefix = anthropicaccount.KeychainPrefix
	maxAccounts    = anthropicaccount.MaxAccounts
)

type (
	account   = anthropicaccount.Account
	selection = anthropicaccount.Selection
)

var errItemMissing = anthropicaccount.ErrItemMissing

func loadRegistry(home string) ([]account, string, error) { return anthropicaccount.LoadRegistry(home) }

func parseRegistry(data []byte) ([]account, error) { return anthropicaccount.ParseRegistry(data) }

func choose(accounts []account, flagName, envName, dir, home string, withFallback bool) (selection, error) {
	return anthropicaccount.Choose(accounts, flagName, envName, dir, home, withFallback)
}

func findMarker(dir, home string) (path, name string, err error) {
	return anthropicaccount.FindMarker(dir, home)
}

// keychain reads an account's key. The real one is /usr/bin/security; tests
// substitute a map.
type keychain interface {
	// read returns the key, or errItemMissing.
	read(service string) (string, error)
	// has reports whether the item exists without reading the secret.
	has(service string) (bool, error)
}

// securityCLI is anthropicaccount.SecurityCLI behind the launcher's keychain.
type securityCLI struct {
	user    string
	timeout time.Duration
}

func (s securityCLI) cli() anthropicaccount.SecurityCLI {
	return anthropicaccount.SecurityCLI{User: s.user, Timeout: s.timeout}
}

func (s securityCLI) read(service string) (string, error) { return s.cli().Read(service) }

func (s securityCLI) has(service string) (bool, error) { return s.cli().Has(service) }

func readKey(kc keychain, a account) (string, error) { return anthropicaccount.ReadKey(kc.read, a) }

// envNames are the variables this launcher owns, read from the credential
// catalogue rather than listed here, so a name Manvi adds to the Anthropic
// requirements is cleared from what the child inherits without an edit here.
type envNames struct {
	key   string
	strip map[string]bool
}

// baseURLEnv is where the Anthropic SDK sends requests when it is set. It is
// not a credential, but it decides who receives the one this launcher injects,
// so an inherited value is cleared unless the operator asks to keep it.
const baseURLEnv = "ANTHROPIC_BASE_URL"

func anthropicEnvNames() (envNames, error) {
	names := envNames{strip: map[string]bool{}}
	for _, req := range credentials.DefaultRequirements() {
		if req.Provider != "anthropic" && req.Provider != credentials.AnthropicFallback {
			continue
		}
		for _, list := range [][]string{req.EnvVars, req.Related} {
			for _, name := range list {
				names.strip[name] = true
			}
		}
		if req.Provider == "anthropic" && len(req.EnvVars) > 0 {
			names.key = req.EnvVars[0]
		}
	}
	if names.key == "" {
		return envNames{}, errors.New("the credential catalogue has no anthropic key variable")
	}
	names.strip[baseURLEnv] = true
	return names, nil
}

// nonAnthropicProviderEnvAllowlist names the non-Anthropic provider credential
// environment variables that `anthropic-account exec` preserves for CMD.
// childenv.Inherit() strips every provider credential so /usr/bin/security
// never sees them; execBaseEnv restores only these non-Anthropic keys so
// `manvi providers` and multi-provider sessions launched through the `manvi()`
// shell wrapper keep working while Anthropic credentials remain exclusively
// controlled by this launcher.
var nonAnthropicProviderEnvAllowlist = []string{
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
	"XAI_API_KEY",
	"GROK_API_KEY",
	"LOCAL_API_KEY",
	"OPENAI_API_KEY",
	credentials.BedrockSTSBundleEnv,
	"AWS_ACCESS_KEY_ID",
	"AWS_PROFILE",
	"AWS_DEFAULT_PROFILE",
	"AWS_SECRET_ACCESS_KEY",
	"AWS_SESSION_TOKEN",
	"AWS_REGION",
	"AWS_DEFAULT_REGION",
	"AWS_SHARED_CREDENTIALS_FILE",
	"AWS_CONFIG_FILE",
	"AWS_WEB_IDENTITY_TOKEN_FILE",
	"AWS_ROLE_ARN",
	"AWS_CONTAINER_CREDENTIALS_FULL_URI",
	"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
}

// execBaseEnv returns base with any set non-Anthropic provider credentials from
// lookup appended (deduplicating against names already in base).
func execBaseEnv(base []string, lookup func(string) (string, bool)) []string {
	env := make([]string, 0, len(base)+len(nonAnthropicProviderEnvAllowlist))
	seen := make(map[string]bool, len(base))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		seen[childenv.Key(name)] = true
		env = append(env, kv)
	}
	for _, k := range nonAnthropicProviderEnvAllowlist {
		if seen[childenv.Key(k)] {
			continue
		}
		if val, ok := lookup(k); ok {
			seen[childenv.Key(k)] = true
			env = append(env, k+"="+val)
		}
	}
	return env
}

// strippedEnv is base without any inherited Anthropic credential (names.strip)
// and without MANVI_CREDENTIAL_FD: that variable is this launcher's to set, and
// an inherited one would point Manvi at a descriptor nobody here prepared.
func strippedEnv(base []string, names envNames, extra int) []string {
	env := make([]string, 0, len(base)+extra)
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if !names.strip[name] && name != credentials.CredentialFDEnv {
			env = append(env, kv)
		}
	}
	return env
}

// childEnvViaFD is childEnv for credential fd v1: the key is not in the result
// at all. The child is told only the descriptor number, which is not secret;
// the key travels on that descriptor (see runExec). A fallback key has no place
// in the protocol, so runExec refuses the combination.
func childEnvViaFD(base []string, names envNames, primary account, fd int) []string {
	env := strippedEnv(base, names, 2)
	if primary.Workspace != "" {
		env = append(env, credentials.AnthropicWorkspaceEnv+"="+primary.Workspace)
	}
	return append(env, credentials.CredentialFDEnv+"="+strconv.Itoa(fd))
}

// childEnv is base with every inherited Anthropic credential, and the inherited
// ANTHROPIC_BASE_URL unless the caller removed it from names.strip, removed and
// the chosen ones set. Nothing from the parent survives under these names: an
// inherited key would otherwise pair with the chosen workspace, or outlive a
// --no-fallback, and bill an organisation nobody picked.
func childEnv(base []string, names envNames, primary account, key string, fallback *account, fallbackKey string) []string {
	env := strippedEnv(base, names, 4)
	env = append(env, names.key+"="+key)
	if primary.Workspace != "" {
		env = append(env, credentials.AnthropicWorkspaceEnv+"="+primary.Workspace)
	}
	if fallback != nil && fallbackKey != "" {
		env = append(env, credentials.AnthropicFallbackKeyEnv+"="+fallbackKey)
		if fallback.Workspace != "" {
			env = append(env, credentials.AnthropicFallbackWorkspaceEnv+"="+fallback.Workspace)
		}
	}
	return env
}
