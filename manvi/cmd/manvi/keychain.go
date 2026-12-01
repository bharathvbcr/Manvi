package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/anthropicaccount"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
)

// keychainReadTimeout bounds one Keychain read. The launcher waits two minutes,
// because a person is at a password prompt; doctor and serve cannot sit that
// long, so a locked Keychain fails the lookup instead.
const keychainReadTimeout = 10 * time.Second

// anthropicBaseURLEnv is where an Anthropic key is sent when it is set.
const anthropicBaseURLEnv = "ANTHROPIC_BASE_URL"

// keychainOffEnv set to "off" keeps this process out of the Keychain: an
// Anthropic key then comes from the environment or nowhere, as it did before
// the fallback existed. The test suite sets it for every binary it starts.
const keychainOffEnv = "MANVI_KEYCHAIN"

// keychainFallback is credentials.Fallback for the Anthropic keys
// anthropic-account keeps: when this process's environment has no Anthropic
// key, the account a launch through 'anthropic-account exec' would choose from
// this directory, and its Keychain item.
//
// The choice is anthropicaccount.Choose, the launcher's own, so the two cannot
// bill different organisations for the same directory: ANTHROPIC_ACCOUNT, then
// a .anthropic-account marker, then the first line of ~/.anthropic-accounts.
// An unknown name is refused, not skipped. No registry means no fallback.
type keychainFallback struct {
	home, cwd string
	getenv    func(string) string
	// read returns a Keychain item's secret; has says whether it exists
	// without reading it. Tests substitute both.
	read func(service string) (string, error)
	has  func(service string) (bool, error)

	once     sync.Once
	sel      anthropicaccount.Selection
	registry bool
	selErr   error

	mu   sync.Mutex
	keys map[string]credentials.Secret
}

// activeKeychain is the fallback main installed, or nil; buildProvider asks it
// which workspace a Keychain key acts in.
var activeKeychain *keychainFallback

// newKeychainFallback is the fallback for this process, or nil where there is
// no Keychain to read.
func newKeychainFallback() *keychainFallback {
	if runtime.GOOS != "darwin" || os.Getenv(keychainOffEnv) == "off" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil
	}
	name := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	cli := anthropicaccount.SecurityCLI{User: name, Timeout: keychainReadTimeout}
	return &keychainFallback{home: home, cwd: cwd, getenv: os.Getenv, read: cli.Read, has: cli.Has}
}

// installKeychainFallback makes every resolver this process builds consult the
// Keychain when the environment has no Anthropic key. Only main calls it.
func installKeychainFallback() {
	if fb := newKeychainFallback(); fb != nil {
		activeKeychain = fb
		credentials.SetFallback(fb)
	}
}

func (k *keychainFallback) selection() {
	k.once.Do(func() {
		accounts, _, err := anthropicaccount.LoadRegistry(k.home)
		var none *anthropicaccount.ErrNoRegistry
		if errors.As(err, &none) {
			return
		}
		k.registry = true
		if err != nil {
			k.selErr = err
			return
		}
		k.sel, k.selErr = anthropicaccount.Choose(accounts, "", k.getenv("ANTHROPIC_ACCOUNT"), k.cwd, k.home, true)
	})
}

// account is the account whose key would answer provider, with handled false
// when this source has nothing for it.
func (k *keychainFallback) account(provider string) (*anthropicaccount.Account, bool, error) {
	if provider != anthropic.Name && provider != credentials.AnthropicFallback {
		return nil, false, nil
	}
	k.selection()
	if !k.registry {
		return nil, false, nil
	}
	if k.selErr != nil {
		return nil, true, fmt.Errorf("the Anthropic key in the Keychain was not used: %w", k.selErr)
	}
	if provider == credentials.AnthropicFallback {
		if k.sel.Fallback == nil {
			return nil, false, nil
		}
		return k.sel.Fallback, true, nil
	}
	return &k.sel.Account, true, nil
}

func (k *keychainFallback) source(a *anthropicaccount.Account) string {
	return fmt.Sprintf("Keychain %s%s (account %s, %s)", anthropicaccount.KeychainPrefix, a.Name, a.Name, k.sel.Source)
}

// refuseInheritedBaseURL is the launcher's rule kept here: ANTHROPIC_BASE_URL
// decides where the key is sent, and the launcher clears an inherited one. A
// key read from the Keychain is not sent to an endpoint this environment
// named.
func (k *keychainFallback) refuseInheritedBaseURL() error {
	if base := strings.TrimSpace(k.getenv(anthropicBaseURLEnv)); base != "" {
		return fmt.Errorf("the Anthropic key in the Keychain is not sent to %s=%s, which this environment set; unset it, or launch through 'anthropic-account exec --keep-base-url -- manvi …'", anthropicBaseURLEnv, base)
	}
	return nil
}

// Resolve reads the chosen account's key, once per process.
func (k *keychainFallback) Resolve(provider string) (credentials.Secret, bool, error) {
	a, handled, err := k.account(provider)
	if !handled || err != nil || a == nil {
		return credentials.Secret{}, false, err
	}
	if err := k.refuseInheritedBaseURL(); err != nil {
		return credentials.Secret{}, false, err
	}
	service := anthropicaccount.KeychainPrefix + a.Name
	k.mu.Lock()
	defer k.mu.Unlock()
	if s, ok := k.keys[service]; ok {
		return s, true, nil
	}
	key, err := anthropicaccount.ReadKey(k.read, *a)
	if err != nil {
		return credentials.Secret{}, false, err
	}
	s := credentials.NewSecret(key, k.source(a))
	if k.keys == nil {
		k.keys = map[string]credentials.Secret{}
	}
	k.keys[service] = s
	return s, true, nil
}

// Status reports the chosen account's item from its presence alone.
func (k *keychainFallback) Status(provider string) (string, bool, bool, error) {
	a, handled, err := k.account(provider)
	if !handled || err != nil {
		return "", false, handled, err
	}
	if a == nil {
		return "", false, false, nil
	}
	if err := k.refuseInheritedBaseURL(); err != nil {
		return "", false, true, err
	}
	present, err := k.has(anthropicaccount.KeychainPrefix + a.Name)
	if err != nil {
		return "", false, true, fmt.Errorf("checking the Keychain for account %s: %w", a.Name, err)
	}
	return k.source(a), present, true, nil
}

// anthropicWorkspace is the workspace a provider's key acts in: the
// environment's, unless the key itself comes from the Keychain, in which case
// it is the chosen account's own line in the registry. A workspace id from the
// environment is never paired with a Keychain key; it may name another
// organisation's workspace, which is a 404 under this key.
func anthropicWorkspace(provider string) string {
	key, workspace := os.Getenv("ANTHROPIC_API_KEY"), os.Getenv(credentials.AnthropicWorkspaceEnv)
	if provider == credentials.AnthropicFallback {
		key, workspace = os.Getenv(credentials.AnthropicFallbackKeyEnv), os.Getenv(credentials.AnthropicFallbackWorkspaceEnv)
	}
	if strings.TrimSpace(key) == "" && !credentials.FDHolds(provider) && activeKeychain != nil {
		if a, handled, err := activeKeychain.account(provider); handled && err == nil && a != nil {
			return a.Workspace
		}
	}
	return workspace
}
