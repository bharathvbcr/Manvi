package anthropicaccount

import (
	"errors"
	"strconv"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// baseURLEnv is where the Anthropic SDK sends requests when it is set. It is
// not a credential, but it decides who receives the one this launcher injects,
// so an inherited value is cleared unless the operator asks to keep it.
const baseURLEnv = "ANTHROPIC_BASE_URL"

// EnvNames are the variables the account launcher owns, read from the
// credential catalogue rather than listed here, so a name Manvi adds to the
// Anthropic requirements is cleared from what the child inherits without an
// edit here.
type EnvNames struct {
	Key   string
	Strip map[string]bool
}

// NonAnthropicProviderEnvAllowlist names the non-Anthropic provider credential
// environment variables that `manvi account exec` / `anthropic-account exec`
// preserves for CMD. childenv.Inherit() strips every provider credential so
// /usr/bin/security never sees them; ExecBaseEnv restores only these
// non-Anthropic keys so `manvi providers` and multi-provider sessions launched
// through the `manvi()` shell wrapper keep working while Anthropic credentials
// remain exclusively controlled by this launcher.
var NonAnthropicProviderEnvAllowlist = []string{
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
	"XAI_API_KEY",
	"GROK_API_KEY",
	"LOCAL_API_KEY",
	"OPENAI_API_KEY",
	"MANVI_LABS_SESSION_TOKEN",
	"AWS_BEARER_TOKEN_BEDROCK",
	"AWS_ACCESS_KEY_ID",
	"AWS_SECRET_ACCESS_KEY",
	"AWS_SESSION_TOKEN",
	"AWS_PROFILE",
}

// AnthropicEnvNames returns the primary Anthropic key variable and the full set
// of Anthropic variables (including ANTHROPIC_BASE_URL) to strip from the
// child's inherited environment.
func AnthropicEnvNames() (EnvNames, error) {
	names := EnvNames{Strip: map[string]bool{}}
	for _, req := range credentials.DefaultRequirements() {
		if req.Provider != "anthropic" && req.Provider != credentials.AnthropicFallback {
			continue
		}
		for _, list := range [][]string{req.EnvVars, req.Related} {
			for _, name := range list {
				names.Strip[name] = true
			}
		}
		if req.Provider == "anthropic" && len(req.EnvVars) > 0 {
			names.Key = req.EnvVars[0]
		}
	}
	if names.Key == "" {
		return EnvNames{}, errors.New("the credential catalogue has no anthropic key variable")
	}
	names.Strip[baseURLEnv] = true
	return names, nil
}

// ExecBaseEnv returns base with any set non-Anthropic provider credentials from
// lookup appended (deduplicating against names already in base).
func ExecBaseEnv(base []string, lookup func(string) (string, bool)) []string {
	env := make([]string, 0, len(base)+len(NonAnthropicProviderEnvAllowlist))
	seen := make(map[string]bool, len(base))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		seen[childenv.Key(name)] = true
		env = append(env, kv)
	}
	for _, k := range NonAnthropicProviderEnvAllowlist {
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

// StrippedEnv returns base without any inherited Anthropic credential
// (names.Strip) and without MANVI_CREDENTIAL_FD: that variable is this
// launcher's to set, and an inherited one would point Manvi at a descriptor
// nobody here prepared.
func StrippedEnv(base []string, names EnvNames, extra int) []string {
	env := make([]string, 0, len(base)+extra)
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if !names.Strip[name] && name != credentials.CredentialFDEnv {
			env = append(env, kv)
		}
	}
	return env
}

// ChildEnvViaFD is ChildEnv for credential fd v1: the key is not in the result
// at all. The child is told only the descriptor number, which is not secret;
// the key travels on that descriptor. A fallback key has no place in the
// protocol, so RunCLI refuses the combination.
func ChildEnvViaFD(base []string, names EnvNames, primary Account, fd int) []string {
	env := StrippedEnv(base, names, 2)
	if primary.Workspace != "" {
		env = append(env, credentials.AnthropicWorkspaceEnv+"="+primary.Workspace)
	}
	return append(env, credentials.CredentialFDEnv+"="+strconv.Itoa(fd))
}

// ChildEnv is base with every inherited Anthropic credential, and the inherited
// ANTHROPIC_BASE_URL unless the caller removed it from names.Strip, removed and
// the chosen ones set. Nothing from the parent survives under these names: an
// inherited key would otherwise pair with the chosen workspace, or outlive a
// --no-fallback, and bill an organisation nobody picked.
func ChildEnv(base []string, names EnvNames, primary Account, key string, fallback *Account, fallbackKey string) []string {
	env := StrippedEnv(base, names, 4)
	env = append(env, names.Key+"="+key)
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
