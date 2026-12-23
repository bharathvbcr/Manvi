// Package credentials resolves provider API keys and keeps them out of
// everything that records or displays text.
//
// The harness writes an append-only session log, prints run reports, and
// renders errors into a terminal. Every one of those is a place a bearer token
// can escape to, and a token that reaches a log file is compromised whether or
// not anyone reads it. So the secret is not a string here. It is a type whose
// only way out is Reveal, which exists at exactly one call site — the moment an
// Authorization header is built — and which is never handed a value that has
// been through fmt.
//
// Two rules the rest of the harness depends on:
//
//   - Secret implements Stringer, Formatter, and both marshalers, and all of
//     them redact. A struct containing one can be logged with %+v, marshalled
//     into the session log, or printed in a panic, and the value does not
//     appear. Types that redact only under %s are the ones that leak.
//
//   - Keys come from the environment — or, for a host that will not put one
//     there, from the credential fd (fdsource.go) — and from nowhere else. Not from a config
//     file the gate would then have to protect, and explicitly not from .env —
//     the policy layer refuses to write those paths, and a resolver that read
//     them would be the one component reintroducing the risk the gate removes.
package credentials

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/awnumar/memguard"
)

// memguard.CatchInterrupt and memguard.Purge are deliberately not called here.
//
// CatchInterrupt installs memguard's own signal handler, and this harness
// already owns signals: the TUI catches SIGWINCH to re-measure the terminal and
// SIGTSTP/SIGCONT to hand the terminal back and take it again, and a second
// handler that exits the process on a signal would break the suspend path
// outright. Purge would be correct at a clean exit, and buys little: the pages
// are mlocked, so the kernel reclaims and zeroes them at process death whether
// or not they were wiped first, and a harness that dies on a panic never
// reaches a deferred Purge anyway.
//
// The protection this package claims is therefore about the *running* process —
// no plaintext on the Go heap, nothing pageable to swap, nothing in a core dump
// taken while the harness is alive — and not about exit.

// Redacted is what a secret renders as everywhere.
const Redacted = "[redacted]"

// Secret holds a credential. The zero value is "not present".
//
// The value is held in a frozen, read-only memguard LockedBuffer rather than as
// a Go string: it lives in mlocked, guard-paged memory outside the Go heap and
// is read directly on Reveal and RevealBytes without entering guarded or
// acquiring memguardSlot. What that buys is narrow and worth stating exactly,
// because a protection nobody can describe is a protection nobody can rely on:
//
//   - A Go string cannot be wiped. It lives on the heap until the collector
//     takes it, it can be paged to swap, and it appears in a core dump. That
//     was the shape a credential had here for its whole lifetime, and it is
//     the shape it no longer has.
//
//   - What this does NOT fix: keys arrive from os.LookupEnv, so the plaintext
//     is already in this process's environment block before Secret exists —
//     readable from /proc/<pid>/environ, from `ps e`, and in the same core
//     dump. Locking the harness's copy does not reach the origin, and nothing
//     inside this package can. An operator who needs that closed has to stop
//     passing keys through the environment, which is a deployment decision
//     rather than a code one.
//
// LockedBuffer is a pointer, so a Secret stays copyable and its zero value
// stays "absent".
// lockedHandle owns a frozen LockedBuffer so value copies of a Secret share one
// lifetime. When the last Secret referencing a handle becomes unreachable,
// runtime.AddCleanup destroys the buffer and returns its mlocked pages to the
// OS, without ever destroying a buffer while a concurrent Reveal or RevealBytes
// call is reading it.
// AllowUnlockedCredentialsEnv is the explicit, disabled-by-default opt-in
// environment variable for constrained containers whose runtime forbids raising
// RLIMIT_MEMLOCK. When set to a truthy value ("1", "true", "yes") and mlock is
// unavailable, credentials are held in zeroized byte slices scrubbed on Close
// and GC cleanup rather than failing closed with ErrLockedMemory.
const AllowUnlockedCredentialsEnv = "MANVI_ALLOW_UNLOCKED_CREDENTIALS"

// allowUnlockedCredentials gates unlocked zeroized fallback. Strictly false by
// default so fail-closed ErrLockedMemory semantics remain the invariant.
var allowUnlockedCredentials atomic.Bool

// SetAllowUnlockedCredentials explicitly enables or disables the unlocked
// zeroized credential fallback for constrained containers.
func SetAllowUnlockedCredentials(allow bool) {
	allowUnlockedCredentials.Store(allow)
}

// AllowUnlockedCredentialsEnabled reports whether explicit unlocked fallback is active.
func AllowUnlockedCredentialsEnabled() bool {
	return allowUnlockedCredentials.Load()
}

// ConfigureUnlockedCredentials enables the unlocked zeroized fallback when
// flagEnabled is true or MANVI_ALLOW_UNLOCKED_CREDENTIALS is set to 1/true/yes.
// When enabled, it emits an audible security warning to warn (if non-nil).
func ConfigureUnlockedCredentials(flagEnabled bool, warn io.Writer) bool {
	enabled := flagEnabled || parseEnvOptIn(os.Getenv(AllowUnlockedCredentialsEnv))
	SetAllowUnlockedCredentials(enabled)
	if enabled && warn != nil {
		_, _ = fmt.Fprintf(
			warn,
			"manvi: WARNING: unlocked credential fallback enabled (%s / --allow-unlocked-credentials); credentials may be held in zeroized unlocked memory (pageable to swap or core dumps) when RLIMIT_MEMLOCK is unavailable. Raise RLIMIT_MEMLOCK (--ulimit memlock=-1:-1 or ulimit -l) whenever possible.\n",
			AllowUnlockedCredentialsEnv,
		)
	}
	return enabled
}

func parseEnvOptIn(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func zeroBytes(b []byte) {
	clear(b)
}

type lockedHandle struct {
	mu       sync.RWMutex
	buf      *memguard.LockedBuffer
	unlocked []byte // non-nil only when explicit unlocked opt-in was active
	wiped    bool
}

func (h *lockedHandle) close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wiped = true
	if h.buf != nil {
		h.buf.Destroy()
		h.buf = nil
	}
	if h.unlocked != nil {
		zeroBytes(h.unlocked)
		h.unlocked = nil
	}
}

type Secret struct {
	handle *lockedHandle
	// source names where it came from, for diagnostics. Safe to print.
	source string
	// length is cached because reporting it must not require reading the buffer.
	// It is the one fact about a credential this package prints.
	length int
	// err is why a supplied value could not be locked. Such a secret is
	// present — a credential was given — but every Reveal returns err, so the
	// failure surfaces where the key is used rather than as a missing key.
	err error
}

// errSecretWiped is returned when a Secret's locked buffer has been destroyed
// (for example, by a memguard Purge) rather than silently returning "".
var errSecretWiped = errors.New("credentials: the locked credential buffer was wiped")

// NewSecret locks a value read from source in a frozen memguard LockedBuffer.
//
// The caller hands in a string it cannot wipe, which is unavoidable at this
// boundary — os.LookupEnv has no other shape. That copy is the last unlocked
// one; everything downstream holds the frozen locked buffer.
//
// Allocation can fail when the process cannot get locked memory
// (ErrLockedMemory). NewSecret has no error to return, so the failure is
// carried in the Secret and returned by Reveal and RevealBytes, which every
// caller already checks. The value is not kept anywhere in that case. Resolve
// reports the same failure directly.
func NewSecret(value, source string) Secret {
	s, err := seal(value, source)
	if err != nil {
		return Secret{source: source, length: len(value), err: err}
	}
	return s
}

// seal is NewSecret with the failure returned. Cold buffer allocation runs
// through guarded so ErrLockedMemory protection remains active.
func seal(value, source string) (Secret, error) {
	if value == "" {
		return Secret{source: source}, nil
	}
	buf, err := guarded(pagesFor(len(value)), func() *memguard.LockedBuffer {
		return memguard.NewBuffer(len(value))
	}, func(late *memguard.LockedBuffer) {
		if late != nil {
			late.Destroy()
		}
	})
	if err != nil {
		if errors.Is(err, ErrLockedMemory) && AllowUnlockedCredentialsEnabled() {
			raw := make([]byte, len(value))
			copy(raw, value)
			h := &lockedHandle{unlocked: raw}
			runtime.AddCleanup(h, zeroBytes, raw)
			return Secret{handle: h, source: source, length: len(value)}, nil
		}
		return Secret{}, fmt.Errorf("credentials: sealing the credential from %s: %w", source, err)
	}
	buf.Move([]byte(value))
	buf.Freeze()
	h := &lockedHandle{buf: buf}
	runtime.AddCleanup(h, func(b *memguard.LockedBuffer) {
		b.Destroy()
	}, buf)
	return Secret{handle: h, source: source, length: len(value)}, nil
}

// Close explicitly destroys the secret's locked buffer or zeroes its unlocked
// byte slice immediately instead of waiting for garbage collection.
func (s Secret) Close() {
	if s.handle != nil {
		s.handle.close()
	}
}

// bytes returns the credential slice inside the frozen locked buffer (or
// explicit unlocked zeroized buffer) without entering guarded or acquiring
// memguardSlot. Callers must keep s.handle alive for as long as the returned
// slice is read.
func (s Secret) bytes() ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.handle == nil {
		return nil, fmt.Errorf("credentials: reading the credential from %s: %w", s.source, errSecretWiped)
	}
	s.handle.mu.RLock()
	defer s.handle.mu.RUnlock()
	if s.handle.wiped {
		return nil, fmt.Errorf("credentials: reading the credential from %s: %w", s.source, errSecretWiped)
	}
	if s.handle.unlocked != nil {
		if len(s.handle.unlocked) == 0 {
			return nil, fmt.Errorf("credentials: reading the credential from %s: %w", s.source, errSecretWiped)
		}
		return s.handle.unlocked, nil
	}
	if s.handle.buf == nil || !s.handle.buf.IsAlive() {
		return nil, fmt.Errorf("credentials: reading the credential from %s: %w", s.source, errSecretWiped)
	}
	raw := s.handle.buf.Bytes()
	if len(raw) == 0 {
		return nil, fmt.Errorf("credentials: reading the credential from %s: %w", s.source, errSecretWiped)
	}
	return raw, nil
}

// matches reports whether s holds a live buffer from source whose bytes
// equal value.
func (s Secret) matches(source string, value []byte) bool {
	if s.source != source || s.handle == nil {
		return false
	}
	s.handle.mu.RLock()
	var ok bool
	if !s.handle.wiped {
		if s.handle.unlocked != nil {
			ok = subtle.ConstantTimeCompare(s.handle.unlocked, value) == 1
		} else if s.handle.buf != nil {
			ok = s.handle.buf.IsAlive() && s.handle.buf.EqualTo(value)
		}
	}
	s.handle.mu.RUnlock()
	runtime.KeepAlive(s.handle)
	return ok
}

// Present reports whether a credential was found.
func (s Secret) Present() bool { return s.handle != nil || s.err != nil }

// Source names where the credential came from — an environment variable name,
// never its contents.
func (s Secret) Source() string { return s.source }

// Reveal returns the credential itself.
//
// Every call is a place the value can escape, so there should be very few, and
// each should hand the result straight to the thing that consumes it. Assigning
// it to a variable that later reaches a formatted string undoes the type.
//
// It returns an error rather than an empty string on failure. Reading a locked
// buffer can fail if allocation failed or the buffer was wiped — and an empty
// key produces a 401 that reads like a bad credential, which sends whoever is
// holding the pager to the wrong place. Every call site is already inside a
// function that returns an error.
func (s Secret) Reveal() (string, error) {
	if !s.Present() {
		return "", nil
	}
	raw, err := s.bytes()
	if err != nil {
		return "", err
	}
	// string(raw) copies out of the guarded page so the caller receives an
	// ordinary Go string independent of the buffer's lifetime.
	out := string(raw)
	runtime.KeepAlive(s.handle)
	return out, nil
}

// RevealBytes runs fn with the credential in frozen guarded memory.
//
// This is the form to prefer. Reveal has to materialise a Go string, which
// cannot be wiped and outlives the call; the bytes handed to fn live directly
// in the read-only mlocked buffer. fn must not retain or write to the slice.
// Reveal remains for the callers that hand the value to an API taking a string,
// which is what http.Header.Set is.
func (s Secret) RevealBytes(fn func([]byte) error) error {
	if !s.Present() {
		return fn(nil)
	}
	raw, err := s.bytes()
	if err != nil {
		return err
	}
	defer runtime.KeepAlive(s.handle)
	return fn(raw)
}

// Len returns the credential's length, which is safe to report and is often
// enough to diagnose a truncated or padded key without printing it.
func (s Secret) Len() int { return s.length }

// String redacts.
func (s Secret) String() string {
	if !s.Present() {
		return "[absent]"
	}
	return Redacted
}

// Format redacts under every verb, including %v, %+v, %#v, and %q. Without
// this, a struct holding a Secret printed with %#v would render the field's
// contents directly.
func (s Secret) Format(f fmt.State, verb rune) { _, _ = fmt.Fprint(f, s.String()) }

// GoString redacts under %#v.
func (s Secret) GoString() string { return "credentials.Secret(" + s.String() + ")" }

// MarshalJSON redacts, so a struct carrying a secret can be written to the
// session log without the log becoming a credential store.
func (s Secret) MarshalJSON() ([]byte, error) {
	return []byte(`"` + s.String() + `"`), nil
}

// MarshalText redacts for every encoder that prefers it over MarshalJSON.
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// UnmarshalJSON refuses. A credential arriving from a document is a credential
// stored in that document, and this package's premise is that none are.
func (s *Secret) UnmarshalJSON([]byte) error {
	return errors.New("credentials: a Secret cannot be decoded from a document; keys come from the environment")
}

// EnvVarRole classifies an environment variable declared in a Requirement so
// one catalogue entry governs resolution, child environment withholding, and
// scrubber arming without maintaining parallel lists.
type EnvVarRole int

const (
	// RolePrimarySecret is a primary credential variable consulted in order by
	// Resolve (first non-empty wins). Withheld from children and scrubbed.
	RolePrimarySecret EnvVarRole = iota
	// RoleCompanionSecret is a companion credential field that travels
	// alongside a primary credential (e.g. AWS_ACCESS_KEY_ID, AWS_SESSION_TOKEN
	// for Bedrock SigV4). Resolved as part of a Bundle, withheld from children,
	// and scrubbed.
	RoleCompanionSecret
	// RoleRelatedSecret is a secret variable used by vendor tooling that
	// travels with the provider (e.g. ANTHROPIC_AUTH_TOKEN). Not returned by
	// Resolve or ResolveBundle, but withheld from children and scrubbed.
	RoleRelatedSecret
	// RoleRouting is a non-secret routing or scoping variable (e.g.
	// ANTHROPIC_WORKSPACE_ID, ANTHROPIC_WORKSPACE_ID_FALLBACK, AWS_PROFILE).
	// Withheld from children so child processes cannot bill or route the host's
	// account, but excluded from scrubbing because its value is not a secret.
	RoleRouting
)

// IsSecret reports whether variables with this role carry secret material that
// must be sealed in locked memory and scrubbed from output.
func (r EnvVarRole) IsSecret() bool {
	return r != RoleRouting
}

// EnvVar declares one environment variable belonging to a Requirement with its
// role.
type EnvVar struct {
	Name string
	Role EnvVarRole
}

// Bundle holds all resolved credential fields for a provider keyed by variable
// name (for example "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY",
// "AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK").
//
// Like Secret, Bundle redacts under every formatting and marshaling interface
// so logging or serializing a Bundle never discloses plaintext values.
type Bundle struct {
	provider string
	secrets  map[string]Secret
}

// Provider names the provider this bundle was resolved for.
func (b Bundle) Provider() string { return b.provider }

// Get returns the resolved Secret for variable name, or false when absent.
func (b Bundle) Get(name string) (Secret, bool) {
	if len(b.secrets) == 0 {
		return Secret{}, false
	}
	s, ok := b.secrets[name]
	if !ok || !s.Present() {
		return Secret{}, false
	}
	return s, true
}

// Present reports whether the bundle holds at least one credential field.
func (b Bundle) Present() bool {
	for _, s := range b.secrets {
		if s.Present() {
			return true
		}
	}
	return false
}

// Names returns the sorted variable names present in the bundle. Safe to log.
func (b Bundle) Names() []string {
	if len(b.secrets) == 0 {
		return nil
	}
	names := make([]string, 0, len(b.secrets))
	for name, s := range b.secrets {
		if s.Present() {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// Secrets returns the present secrets in sorted variable-name order.
func (b Bundle) Secrets() []Secret {
	names := b.Names()
	if len(names) == 0 {
		return nil
	}
	out := make([]Secret, 0, len(names))
	for _, name := range names {
		out = append(out, b.secrets[name])
	}
	return out
}

// String redacts.
func (b Bundle) String() string {
	if !b.Present() {
		return "[absent]"
	}
	return Redacted
}

// Format redacts under every verb, including %v, %+v, %#v, and %q.
func (b Bundle) Format(f fmt.State, verb rune) { _, _ = fmt.Fprint(f, b.String()) }

// GoString redacts under %#v.
func (b Bundle) GoString() string { return "credentials.Bundle(" + b.String() + ")" }

// MarshalJSON redacts.
func (b Bundle) MarshalJSON() ([]byte, error) {
	return []byte(`"` + b.String() + `"`), nil
}

// MarshalText redacts.
func (b Bundle) MarshalText() ([]byte, error) { return []byte(b.String()), nil }

// Requirement describes one provider's credential.
type Requirement struct {
	// Provider is the adapter name, matching llm.Provider.Name — or, for
	// AnthropicFallback, the name of a second credential an adapter holds.
	Provider string
	// EnvVars are the environment variables consulted, in order. The first one
	// set wins, and the winner's name is recorded as the source.
	EnvVars []string
	// Doc points at where an operator gets the key.
	Doc string
	// Optional marks a provider that works without a credential, which is the
	// normal case for a server on loopback that ignores authorisation. Resolve
	// then returns an absent Secret and no error, and the adapter sends no
	// Authorization header rather than an empty bearer.
	//
	// It is per-provider rather than a global relaxation because the failure it
	// would otherwise cause is specific: a harness that treats "no key" as a
	// hard error cannot talk to the one class of endpoint that never wanted
	// one. Every provider that does require a key keeps refusing without it.
	Optional bool
	// Related names variables that are not this provider's key but travel
	// with it: the account or workspace the key acts in, or another bearer
	// form the vendor's own tooling reads. Resolve never consults them. They
	// are here so that ProviderEnv, the set no child process may inherit, is
	// derived from this catalogue rather than hand-listed beside it.
	Related []string
	// Vars declares typed environment variables and their roles for this
	// provider. When populated, Vars governs multi-secret bundle resolution,
	// child environment withholding (ProviderEnv), and scrubber arming. Legacy
	// EnvVars and Related entries not listed in Vars remain supported and
	// default to RolePrimarySecret and RoleRelatedSecret respectively.
	Vars []EnvVar
}

// EffectiveVars returns every environment variable declared for req with its
// resolved EnvVarRole, deduplicated in deterministic order. Declared roles in
// req.Vars take precedence; unlisted req.EnvVars default to RolePrimarySecret
// and unlisted req.Related default to RoleRelatedSecret.
func (req Requirement) EffectiveVars() []EnvVar {
	declared := make(map[string]EnvVarRole, len(req.Vars))
	for _, v := range req.Vars {
		if v.Name != "" {
			declared[v.Name] = v.Role
		}
	}
	seen := make(map[string]bool, len(req.EnvVars)+len(req.Vars)+len(req.Related))
	out := make([]EnvVar, 0, len(req.EnvVars)+len(req.Vars)+len(req.Related))
	add := func(name string, defaultRole EnvVarRole) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		role := defaultRole
		if r, ok := declared[name]; ok {
			role = r
		}
		out = append(out, EnvVar{Name: name, Role: role})
	}
	for _, name := range req.EnvVars {
		add(name, RolePrimarySecret)
	}
	for _, v := range req.Vars {
		add(v.Name, v.Role)
	}
	for _, name := range req.Related {
		add(name, RoleRelatedSecret)
	}
	return out
}

// AllEnvVars returns every unique environment variable name associated with req
// across EnvVars, Vars, and Related.
func (req Requirement) AllEnvVars() []string {
	vars := req.EffectiveVars()
	names := make([]string, len(vars))
	for i, v := range vars {
		names[i] = v.Name
	}
	return names
}

func (req Requirement) roleOf(name string) (EnvVarRole, bool) {
	for _, v := range req.EffectiveVars() {
		if v.Name == name {
			return v.Role, true
		}
	}
	return RolePrimarySecret, false
}

// AnthropicWorkspaceEnv names the workspace an Anthropic key that is not
// scoped to one acts in. It is not a secret, but it routes the key's spend,
// so it is withheld from children with the key.
const AnthropicWorkspaceEnv = "ANTHROPIC_WORKSPACE_ID"

// AnthropicFallback is the requirement for a second Anthropic key, in another
// organisation, that the anthropic adapter moves a request to when the primary
// key's organisation has run out of prepaid credit. Credit lives in an
// organisation and cannot be pooled across two, so two funded organisations
// are two keys.
//
// It is a requirement of its own, not a second variable on "anthropic",
// because Resolve's "first variable set wins" would then pick one key and
// never both. Being in the catalogue is what withholds it from children
// (ProviderEnv) and arms the scrubber against it (WatchAll). It is not an
// adapter: buildProvider constructs no provider by this name.
const AnthropicFallback = "anthropic-fallback"

// AnthropicFallbackKeyEnv and AnthropicFallbackWorkspaceEnv carry the fallback
// key and the workspace it acts in. The workspace is the fallback's own: the
// primary's ANTHROPIC_WORKSPACE_ID belongs to the primary's organisation and
// is a 404 under any other key.
const (
	AnthropicFallbackKeyEnv       = "ANTHROPIC_API_KEY_FALLBACK"
	AnthropicFallbackWorkspaceEnv = "ANTHROPIC_WORKSPACE_ID_FALLBACK"
)

// ProviderEnv names every environment variable that carries a provider
// credential or scopes one — each requirement's EnvVars, Vars, and Related —
// sorted, each once.
//
// It is the one answer to "what must a child of this process never see".
// Every child environment is either built from an allowlist that a test
// checks against this set, or is this process's environment with this set
// removed.
func ProviderEnv() []string {
	seen := map[string]bool{}
	var names []string
	for _, req := range DefaultRequirements() {
		for _, name := range req.AllEnvVars() {
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}

// ErrMissing reports that no credential was found for a provider.
type ErrMissing struct {
	Provider string
	EnvVars  []string
	Doc      string
	// Reason is why a fallback that has a key for this provider did not hand
	// it over (a refused endpoint, a locked Keychain), or "".
	Reason string
}

func (e *ErrMissing) Error() string {
	msg := fmt.Sprintf("no credential for %s: set one of %s", e.Provider, strings.Join(e.EnvVars, ", "))
	if e.Doc != "" {
		msg += " (" + e.Doc + ")"
	}
	if e.Reason != "" {
		msg += "; " + e.Reason
	}
	return msg
}

// Fallback supplies a credential the environment does not hold: on macOS, the
// Anthropic key anthropic-account keeps in the Keychain for the account this
// directory would be launched on.
//
// The environment always wins. A fallback is asked only for a provider none of
// whose variables is set, so a launch through anthropic-account exec, which
// puts the key in the environment, never reaches it.
type Fallback interface {
	// Resolve returns the provider's credential and true, false when this
	// source has none for the provider, or an error when it has one it may not
	// or could not hand over. The resolver reports such an error as a missing
	// credential carrying the reason: nothing is held, and the operator, who
	// did store a key, learns why it was not used.
	Resolve(provider string) (Secret, bool, error)
	// Status says where the provider's credential would come from and whether
	// it is there, without reading the secret. handled is false when this
	// source has none for the provider.
	Status(provider string) (source string, present, handled bool, err error)
}

var (
	fallbackMu      sync.RWMutex
	defaultFallback Fallback
)

// SetFallback installs the source every Resolver made after it consults when
// the environment has no key. A program's main installs it; nothing else does,
// so a test that builds a resolver never reaches a real Keychain.
func SetFallback(f Fallback) {
	fallbackMu.Lock()
	defer fallbackMu.Unlock()
	defaultFallback = f
}

// Resolver answers credential lookups.
type Resolver struct {
	mu           sync.RWMutex
	requirements map[string]Requirement
	// lookup is injected for tests; nil means os.LookupEnv.
	lookup func(string) (string, bool)
	// overrides hold provider-level credentials supplied in-process, which is
	// how a test or an embedding program provides one without touching the
	// environment.
	overrides map[string]Secret
	// varOverrides hold per-variable credentials supplied in-process (via
	// SetVar/SetBundle) or via MANVI_CREDENTIAL_FD, keyed by provider -> envVar.
	varOverrides map[string]map[string]Secret
	// envCache caches resolved environment credentials per variable name so
	// steady-state lookups reuse the existing frozen LockedBuffer without
	// entering guarded. Replaced entries are dropped from the map without
	// calling Destroy so concurrent Reveal/RevealBytes callers holding a
	// previously returned Secret can finish reading safely.
	envCache map[string]Secret
	// fallback is the source installed by SetFallback when this resolver was
	// made, or nil.
	fallback Fallback
}

// NewResolver returns a resolver with the harness's provider requirements.
func NewResolver() *Resolver {
	fallbackMu.RLock()
	fb := defaultFallback
	fallbackMu.RUnlock()
	// The credential fd, when the host handed one, outranks every other source.
	r := &Resolver{
		requirements: map[string]Requirement{},
		overrides:    map[string]Secret{},
		varOverrides: fdVarSource(),
		envCache:     map[string]Secret{},
		fallback:     fb,
	}
	for _, req := range DefaultRequirements() {
		r.requirements[req.Provider] = req
	}
	return r
}

// DefaultRequirements is the harness's credential catalogue.
//
// The variable names are each vendor's own documented convention, and several
// are listed per provider because the surrounding tooling is not consistent:
// an operator who already has a working CLI should not have to discover a
// second name for the same key.
func DefaultRequirements() []Requirement {
	return []Requirement{
		{
			Provider: "anthropic",
			EnvVars:  []string{"ANTHROPIC_API_KEY"},
			Doc:      "https://console.anthropic.com/settings/keys",
			// ANTHROPIC_AUTH_TOKEN is the bearer form the vendor SDK and
			// Claude Code read for a gateway. This harness does not use it,
			// but a child that inherited it would bill the account it names.
			Related: []string{AnthropicWorkspaceEnv, "ANTHROPIC_AUTH_TOKEN"},
			Vars: []EnvVar{
				{Name: "ANTHROPIC_API_KEY", Role: RolePrimarySecret},
				{Name: AnthropicWorkspaceEnv, Role: RoleRouting},
				{Name: "ANTHROPIC_AUTH_TOKEN", Role: RoleRelatedSecret},
			},
		},
		{
			Provider: AnthropicFallback,
			EnvVars:  []string{AnthropicFallbackKeyEnv},
			Doc:      "a key from a second Console organisation, used when the first is out of credit (https://console.anthropic.com/settings/keys)",
			Related:  []string{AnthropicFallbackWorkspaceEnv},
			Vars: []EnvVar{
				{Name: AnthropicFallbackKeyEnv, Role: RolePrimarySecret},
				{Name: AnthropicFallbackWorkspaceEnv, Role: RoleRouting},
			},
		},
		{
			Provider: "xai",
			EnvVars:  []string{"XAI_API_KEY", "GROK_API_KEY"},
			Doc:      "https://console.x.ai",
		},
		{
			Provider: "gemini",
			EnvVars:  []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"},
			// A Google Cloud console API key, which is where this harness's
			// keys are issued. AI Studio hands out keys for the same endpoint,
			// but sending an operator there produces a key on a different
			// project from the one whose quota and restrictions they manage.
			// Either console's key travels in the same x-goog-api-key header,
			// so the variable names below are unchanged by the choice.
			Doc: "https://console.cloud.google.com/apis/credentials (a Cloud console API key for the Generative Language API)",
		},
		{
			Provider: "local",
			EnvVars:  []string{"LOCAL_API_KEY", "OPENAI_API_KEY"},
			Doc: "any value the local server accepts; most ignore it, so none is required. " +
				"OPENAI_API_KEY is honoured as a convenience, but only for a base URL on this " +
				"machine — a key set for another vendor's service is not sent to an arbitrary host",
			// A server on loopback that never checks a key must not be
			// unreachable because the harness insisted on one.
			Optional: true,
			// OPENAI_API_KEY is borrowed from a different vendor's tooling, and
			// llm.local.base_url does not have to name this machine. The
			// destination check that keeps those two facts from combining into
			// a credential leak lives in llm/local
			// (checkCredentialDestination), because this package knows which
			// variable answered and only the adapter knows where the request is
			// going. A variable added here that names someone else's service
			// must be added to that check too.
		},
		{
			Provider: "labs-vm",
			EnvVars:  []string{"MANVI_LABS_SESSION_TOKEN"},
			Doc: "available only inside a Waylode sandboxed Labs VM through the isolated " +
				"Bedrock proxy Unix domain socket; access is gated by socket group permissions",
			Optional: true,
		},
		{
			Provider: "bedrock",
			EnvVars:  []string{"AWS_BEARER_TOKEN_BEDROCK", "AWS_SECRET_ACCESS_KEY", "AWS_PROFILE"},
			Doc:      "AWS credentials (AWS_ACCESS_KEY_ID + AWS_SECRET_ACCESS_KEY, AWS_BEARER_TOKEN_BEDROCK, or AWS_PROFILE) for Amazon Bedrock Runtime",
			Optional: true,
			Vars: []EnvVar{
				{Name: "AWS_BEARER_TOKEN_BEDROCK", Role: RolePrimarySecret},
				{Name: "AWS_SECRET_ACCESS_KEY", Role: RolePrimarySecret},
				{Name: "AWS_ACCESS_KEY_ID", Role: RoleCompanionSecret},
				{Name: "AWS_SESSION_TOKEN", Role: RoleCompanionSecret},
				{Name: "AWS_PROFILE", Role: RoleRouting},
			},
		},
	}
}

// invalidateProviderCacheLocked drops cached environment secrets for all
// variables belonging to provider. Caller holds r.mu for writing.
func (r *Resolver) invalidateProviderCacheLocked(provider string) {
	if req, ok := r.requirements[provider]; ok {
		for _, name := range req.AllEnvVars() {
			delete(r.envCache, name)
		}
	}
}

// Require registers or replaces a requirement.
func (r *Resolver) Require(req Requirement) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.requirements == nil {
		r.requirements = map[string]Requirement{}
	}
	r.invalidateProviderCacheLocked(req.Provider)
	r.requirements[req.Provider] = req
	for _, name := range req.AllEnvVars() {
		delete(r.envCache, name)
	}
}

// Set supplies a credential in-process, bypassing the environment.
func (r *Resolver) Set(provider string, secret Secret) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.overrides == nil {
		r.overrides = map[string]Secret{}
	}
	r.overrides[provider] = secret
	r.invalidateProviderCacheLocked(provider)
}

// SetVar supplies one named credential variable for provider in-process,
// bypassing the environment. Passing a zero Secret clears the override for
// envVar.
func (r *Resolver) SetVar(provider, envVar string, secret Secret) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.varOverrides == nil {
		r.varOverrides = map[string]map[string]Secret{}
	}
	if !secret.Present() {
		if m := r.varOverrides[provider]; m != nil {
			delete(m, envVar)
			if len(m) == 0 {
				delete(r.varOverrides, provider)
			}
		}
	} else {
		if r.varOverrides[provider] == nil {
			r.varOverrides[provider] = map[string]Secret{}
		}
		r.varOverrides[provider][envVar] = secret
	}
	delete(r.envCache, envVar)
}

// SetBundle supplies multiple named credential variables for provider
// in-process, bypassing the environment.
func (r *Resolver) SetBundle(provider string, secrets map[string]Secret) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.varOverrides == nil {
		r.varOverrides = map[string]map[string]Secret{}
	}
	for envVar, secret := range secrets {
		if !secret.Present() {
			if m := r.varOverrides[provider]; m != nil {
				delete(m, envVar)
			}
		} else {
			if r.varOverrides[provider] == nil {
				r.varOverrides[provider] = map[string]Secret{}
			}
			r.varOverrides[provider][envVar] = secret
		}
		delete(r.envCache, envVar)
	}
	if len(r.varOverrides[provider]) == 0 {
		delete(r.varOverrides, provider)
	}
}

// Resolve returns the credential for a provider, or *ErrMissing naming every
// variable that would have satisfied it. The error is deliberately specific:
// "authentication failed" sends an operator to the wrong place.
func (r *Resolver) Resolve(provider string) (Secret, error) {
	return r.resolve(provider, true)
}

// resolveEnvVar looks up a single environment variable via lookup, trims it,
// and returns a cached frozen LockedBuffer when unchanged, sealing on miss.
func (r *Resolver) resolveEnvVar(name string, lookup func(string) (string, bool)) (Secret, bool, error) {
	value, ok := lookup(name)
	if !ok {
		return Secret{}, false, nil
	}
	// A variable that is set but empty is a misconfiguration, not a
	// credential. Treating it as present produces a 401 that looks like
	// a bad key rather than a missing one.
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return Secret{}, false, nil
	}
	r.mu.RLock()
	cached, hasCached := r.envCache[name]
	r.mu.RUnlock()
	if hasCached && cached.matches(name, []byte(trimmed)) {
		return cached, true, nil
	}
	secret, err := r.sealAndCacheVar(name, trimmed)
	if err != nil {
		return Secret{}, false, err
	}
	return secret, true, nil
}

// resolve is Resolve, consulting the fallback only when asked to: a report of
// what is present must not read a secret to find out.
func (r *Resolver) resolve(provider string, useFallback bool) (Secret, error) {
	r.mu.RLock()
	req, known := r.requirements[provider]
	override, hasOverride := r.overrides[provider]
	varOverrides := copyVarMap(r.varOverrides[provider])
	lookup := r.lookup
	r.mu.RUnlock()

	if hasOverride && override.Present() {
		// An override NewSecret could not seal is reported here, where the
		// caller expects a resolution failure, rather than handed back as a
		// credential that fails only when it is revealed.
		if override.err != nil {
			return Secret{}, override.err
		}
		return override, nil
	}
	if !known {
		return Secret{}, fmt.Errorf("credentials: no requirement registered for provider %q", provider)
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	for _, name := range req.EnvVars {
		if ov, ok := varOverrides[name]; ok && ov.Present() {
			if ov.err != nil {
				return Secret{}, ov.err
			}
			return ov, nil
		}
		secret, ok, err := r.resolveEnvVar(name, lookup)
		if err != nil {
			return Secret{}, err
		}
		if ok {
			return secret, nil
		}
	}
	if useFallback && r.fallback != nil {
		secret, ok, err := r.fallback.Resolve(provider)
		if err != nil {
			// Still missing — this process holds no key for the provider, so a
			// scrubber has nothing to watch and stays armed — with the reason
			// the key that exists was not used.
			return Secret{}, &ErrMissing{Provider: provider, EnvVars: req.EnvVars, Doc: req.Doc, Reason: err.Error()}
		}
		if ok {
			return secret, nil
		}
	}
	if req.Optional {
		// Absent, but not an error: the caller learns this from Secret.Present,
		// and an adapter for such a provider sends no auth header. The source
		// records why it is empty so a diagnostic does not read as a lookup
		// that silently found nothing.
		return NewSecret("", "not required"), nil
	}
	return Secret{}, &ErrMissing{Provider: provider, EnvVars: req.EnvVars, Doc: req.Doc}
}

// ResolveBundle resolves all primary and companion secret fields declared for
// provider into a Bundle keyed by variable name. Overrides (Set, SetVar,
// SetBundle, and MANVI_CREDENTIAL_FD) take precedence over the environment.
//
// For non-optional providers, ResolveBundle returns *ErrMissing when no
// credential field is present. For optional providers (such as bedrock), an
// empty Bundle and nil error are returned when nothing is set. Any seal error
// fails closed and is returned immediately.
func (r *Resolver) ResolveBundle(provider string) (Bundle, error) {
	r.mu.RLock()
	req, known := r.requirements[provider]
	override, hasOverride := r.overrides[provider]
	varOverrides := copyVarMap(r.varOverrides[provider])
	lookup := r.lookup
	r.mu.RUnlock()

	if !known {
		return Bundle{}, fmt.Errorf("credentials: no requirement registered for provider %q", provider)
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}

	secrets := map[string]Secret{}
	hasPrimary := false

	// Apply provider-level override from Set(provider, secret).
	if hasOverride && override.Present() {
		if override.err != nil {
			return Bundle{}, override.err
		}
		target := ""
		if _, ok := req.roleOf(override.Source()); ok {
			target = override.Source()
		} else if len(req.EnvVars) > 0 {
			target = req.EnvVars[0]
		}
		if target != "" {
			secrets[target] = override
			hasPrimary = true
		}
	}

	// Resolve all primary and companion secret variables.
	for _, v := range req.EffectiveVars() {
		if v.Role != RolePrimarySecret && v.Role != RoleCompanionSecret {
			continue
		}
		if _, already := secrets[v.Name]; already {
			continue
		}
		if ov, ok := varOverrides[v.Name]; ok && ov.Present() {
			if ov.err != nil {
				return Bundle{}, ov.err
			}
			secrets[v.Name] = ov
			if v.Role == RolePrimarySecret {
				hasPrimary = true
			}
			continue
		}
		secret, ok, err := r.resolveEnvVar(v.Name, lookup)
		if err != nil {
			return Bundle{}, err
		}
		if ok {
			secrets[v.Name] = secret
			if v.Role == RolePrimarySecret {
				hasPrimary = true
			}
		}
	}

	// Consult fallback if no primary credential was found.
	if !hasPrimary && r.fallback != nil {
		secret, ok, err := r.fallback.Resolve(provider)
		if err != nil {
			if len(secrets) == 0 && !req.Optional {
				return Bundle{}, &ErrMissing{Provider: provider, EnvVars: req.EnvVars, Doc: req.Doc, Reason: err.Error()}
			}
		} else if ok && secret.Present() {
			if secret.err != nil {
				return Bundle{}, secret.err
			}
			target := ""
			if _, ok := req.roleOf(secret.Source()); ok {
				target = secret.Source()
			} else if len(req.EnvVars) > 0 {
				target = req.EnvVars[0]
			}
			if target != "" {
				secrets[target] = secret
			}
		}
	}

	if len(secrets) == 0 {
		if req.Optional {
			return Bundle{provider: provider}, nil
		}
		return Bundle{}, &ErrMissing{Provider: provider, EnvVars: req.EnvVars, Doc: req.Doc}
	}
	return Bundle{provider: provider, secrets: secrets}, nil
}

func copyVarMap(m map[string]Secret) map[string]Secret {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]Secret, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// sealAndCacheVar seals an environment credential and caches it under r.mu by
// variable name. Double-checked locking prevents concurrent cold lookups from
// allocating duplicate locked buffers, and replacing an entry never destroys
// the previous buffer while concurrent Reveal or RevealBytes calls may still be
// reading it.
func (r *Resolver) sealAndCacheVar(source, value string) (Secret, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cached, ok := r.envCache[source]; ok && cached.matches(source, []byte(value)) {
		return cached, nil
	}
	secret, err := seal(value, source)
	if err != nil {
		return Secret{}, err
	}
	if r.envCache == nil {
		r.envCache = map[string]Secret{}
	}
	r.envCache[source] = secret
	return secret, nil
}

// Status is what a provider's credential looks like from the outside: enough to
// diagnose, nothing that could be used.
type Status struct {
	Provider string `json:"provider"`
	Present  bool   `json:"present"`
	Source   string `json:"source,omitempty"`
	Length   int    `json:"length,omitempty"`
	Detail   string `json:"detail,omitempty"`
	// EnvVars and Doc are set when the credential is missing: the variables
	// any one of which would satisfy it, and where a key is issued. They are
	// the structured form of Detail, for a display that lays them out rather
	// than printing one sentence.
	EnvVars []string `json:"env_vars,omitempty"`
	Doc     string   `json:"doc,omitempty"`
}

// providers names every registered provider, sorted.
func (r *Resolver) providers() []string {
	r.mu.RLock()
	names := make([]string, 0, len(r.requirements))
	for name := range r.requirements {
		names = append(names, name)
	}
	r.mu.RUnlock()
	sort.Strings(names)
	return names
}

// Statuses reports every registered provider, sorted, for `harness doctor`.
func (r *Resolver) Statuses() []Status {
	names := r.providers()
	out := make([]Status, 0, len(names))
	for _, name := range names {
		secret, err := r.resolve(name, false)
		status := Status{Provider: name}
		var missing *ErrMissing
		if errors.As(err, &missing) && r.fallback != nil {
			// Not in the environment: say whether the fallback has it, from
			// its presence alone.
			if source, present, handled, ferr := r.fallback.Status(name); handled {
				switch {
				case ferr != nil:
					status.Detail = ferr.Error()
				case present:
					status.Present, status.Source = true, source
				default:
					status.Detail = missing.Error() + "; " + source + " is not there"
					status.EnvVars, status.Doc = missing.EnvVars, missing.Doc
				}
				out = append(out, status)
				continue
			}
		}
		switch {
		case err != nil:
			status.Detail = err.Error()
			var missing *ErrMissing
			if errors.As(err, &missing) {
				status.EnvVars = missing.EnvVars
				status.Doc = missing.Doc
			}
		case secret.Present():
			status.Present = true
			status.Source = secret.Source()
			status.Length = secret.Len()
		default:
			// Resolved, but with nothing in it: an optional provider with no key
			// set. Reporting Present here would claim a credential that does not
			// exist, which is the kind of small lie a doctor command is for
			// catching rather than telling.
			status.Detail = "no credential set, and none is required for this provider"
		}
		out = append(out, status)
	}
	return out
}

// Scrubber removes known credential values from text on its way to a log, a
// terminal, or a model.
//
// It is the backstop, not the mechanism. The Secret type is what keeps
// credentials out of formatted output; this catches the cases the type cannot
// reach — a provider that echoes a key back inside an error body, a subprocess
// that prints its own environment, a stack trace assembled by something outside
// this program.
type scrubEntry struct {
	locked   *memguard.LockedBuffer
	unlocked []byte
}

// newLockedScrubEntry holds a frozen buffer for as long as the entry is
// reachable. memguard keeps every buffer in a global list, so without the
// cleanup a scrubber dropped without Close kept its pages locked for the life
// of the process, and RLIMIT_MEMLOCK (8 MiB by default on Linux) ran out.
func newLockedScrubEntry(buf *memguard.LockedBuffer) *scrubEntry {
	e := &scrubEntry{locked: buf}
	runtime.AddCleanup(e, func(b *memguard.LockedBuffer) { b.Destroy() }, buf)
	return e
}

func (e *scrubEntry) equalTo(raw []byte) bool {
	if e == nil {
		return false
	}
	// The entry's cleanup frees the buffer, so the entry must outlive the read.
	defer runtime.KeepAlive(e)
	if e.unlocked != nil {
		return subtle.ConstantTimeCompare(e.unlocked, raw) == 1
	}
	return e.locked != nil && e.locked.EqualTo(raw)
}

func (e *scrubEntry) Size() int {
	if e == nil {
		return 0
	}
	defer runtime.KeepAlive(e)
	if e.unlocked != nil {
		return len(e.unlocked)
	}
	if e.locked != nil {
		return e.locked.Size()
	}
	return 0
}

// String returns the watched value. For a locked entry the string points into
// the locked page, so the caller must keep the entry reachable (see Clean) until
// it has finished with the string.
func (e *scrubEntry) String() string {
	if e == nil {
		return ""
	}
	if e.unlocked != nil {
		return string(e.unlocked)
	}
	if e.locked != nil {
		return e.locked.String()
	}
	return ""
}

func (e *scrubEntry) Destroy() {
	if e == nil {
		return
	}
	if e.locked != nil {
		e.locked.Destroy()
		e.locked = nil
	}
	if e.unlocked != nil {
		zeroBytes(e.unlocked)
		e.unlocked = nil
	}
}

type Scrubber struct {
	mu sync.RWMutex
	// values are held in guarded, mlocked buffers (or zeroized unlocked slices
	// when explicit container opt-in is active) rather than as strings.
	values []*scrubEntry
	// unarmed is why a value this scrubber was asked to watch is not among
	// values — it could not be opened, or there was no locked memory to hold
	// it — or why values themselves are gone. Once set it stays set: the
	// scrubber can no longer say a text is free of every credential it was
	// given, so Clean withholds text rather than pass it on as cleaned.
	unarmed error
}

// minScrubLen is the shortest value Watch keeps; see Watch.
const minScrubLen = 8

// Withheld begins what Clean returns in place of a text once the scrubber is
// unarmed. It is followed by the reason, which names a source and an errno and
// never a value.
const Withheld = "[withheld: the credential scrubber is not armed"

// errScrubberWiped is the reason when a watched buffer has been destroyed
// under the scrubber, which only a memguard Purge does.
var errScrubberWiped = errors.New("credentials: a watched value was wiped by memguard")

// markUnarmed records the first reason the scrubber stopped covering
// everything it was given. Callers hold s.mu for writing.
func (s *Scrubber) markUnarmed(err error) {
	if s.unarmed == nil {
		s.unarmed = err
	}
}

// NewScrubber returns an empty scrubber.
func NewScrubber() *Scrubber { return &Scrubber{} }

// Watch adds a secret's value to the set that gets removed.
//
// It returns nothing, and its callers re-arm on every use, so a value it cannot
// take is not reported here: it leaves the scrubber unarmed, and Clean says so
// in place of every text from then on.
func (s *Scrubber) Watch(secret Secret) {
	if !secret.Present() {
		return
	}
	// Very short values are not scrubbed. A three-character "key" would match
	// ordinary prose and turn every log line into redaction marks, which
	// destroys the diagnostics without protecting anything worth protecting.
	if secret.Len() < minScrubLen {
		return
	}
	// RevealBytes rather than Reveal: the value goes from one guarded buffer
	// straight into another without a Go string in between. A secret that
	// cannot be opened, or a value with no locked memory to hold it
	// (ErrLockedMemory), is never held in pageable memory instead; it unarms
	// the scrubber.
	//
	// The write lock is taken only to publish. Callers re-arm on every use, so
	// nearly every call finds its value already watched, and that check runs
	// under the read lock: holding the write lock across opening the enclave
	// and the scan stalled every Clean behind a call that changed nothing.
	err := secret.RevealBytes(func(raw []byte) error {
		if s.watching(raw) {
			return nil
		}
		// Allocate-and-copy, not NewBufferFromBytes. That constructor *moves*:
		// it wipes its source, and the source here is the buffer Enclave.Open
		// returned, which memguard hands back read-only. Writing to it is a
		// SIGBUS on a guarded page — a fault at the wipe, not at the mistake.
		var entry *scrubEntry
		buf, err := guarded(pagesFor(len(raw)), func() *memguard.LockedBuffer {
			return memguard.NewBuffer(len(raw))
		}, func(late *memguard.LockedBuffer) { late.Destroy() })
		if err != nil {
			if errors.Is(err, ErrLockedMemory) && AllowUnlockedCredentialsEnabled() {
				cp := make([]byte, len(raw))
				copy(cp, raw)
				entry = &scrubEntry{unlocked: cp}
			} else {
				return err
			}
		} else {
			buf.Copy(raw)
			buf.Freeze()
			entry = newLockedScrubEntry(buf)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		// Another Watch may have published the same value while this one built
		// its buffer, so the check is made again, now that nothing can race it.
		if s.watchingLocked(raw) {
			entry.Destroy()
			return nil
		}
		// Publish a new slice rather than appending to and sorting the one
		// Clean may be walking: Clean takes the slice header under the lock
		// and iterates it after releasing it, so a slice that has been handed
		// out is never written again. Longest first, so a key that contains
		// another key's prefix is replaced whole rather than leaving a tail
		// behind.
		next := make([]*scrubEntry, len(s.values), len(s.values)+1)
		copy(next, s.values)
		next = append(next, entry)
		sort.Slice(next, func(i, j int) bool { return next[i].Size() > next[j].Size() })
		s.values = next
		return nil
	})
	if err != nil {
		s.mu.Lock()
		s.markUnarmed(fmt.Errorf("credentials: the scrubber could not watch the value from %s: %w", secret.Source(), err))
		s.mu.Unlock()
	}
}

// Close destroys all locked buffers and zeroes all unlocked byte slices held by
// this scrubber.
func (s *Scrubber) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.values {
		s.values[i].Destroy()
	}
	s.values = nil
}

// watching reports whether raw is already among the watched values.
func (s *Scrubber) watching(raw []byte) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.watchingLocked(raw)
}

// watchingLocked is watching for a caller that holds s.mu.
func (s *Scrubber) watchingLocked(raw []byte) bool {
	for _, existing := range s.values {
		if existing.equalTo(raw) {
			return true
		}
	}
	return false
}

// WatchValue watches a raw value that is not a provider key — an environment
// variable forwarded to a child process, say. A value that is already watched,
// or too short to scrub, is skipped before it is sealed, so callers may re-arm
// on every use without paying for the same enclave twice.
func (s *Scrubber) WatchValue(value, source string) {
	if len(value) < minScrubLen {
		return
	}
	if s.watching([]byte(value)) {
		return
	}
	s.Watch(NewSecret(value, source))
}

// WatchAll adds every secret credential a resolver can currently produce across
// all declared secret roles (primary, companion, and secret related variables),
// in-process overrides, credential-fd overrides, and fallback credentials.
// Non-secret routing fields (RoleRouting) are excluded from scrubbing.
//
// An unset variable is skipped. One that is set but cannot be sealed unarms
// the scrubber: the value is still in this process's environment, where a child
// or an error body can echo it, and the scrubber does not hold it.
func (s *Scrubber) WatchAll(r *Resolver) {
	if r == nil {
		return
	}
	r.mu.RLock()
	lookup := r.lookup
	fallback := r.fallback
	r.mu.RUnlock()
	if lookup == nil {
		lookup = os.LookupEnv
	}

	for _, name := range r.providers() {
		r.mu.RLock()
		req, known := r.requirements[name]
		override, hasOverride := r.overrides[name]
		varOverrides := copyVarMap(r.varOverrides[name])
		r.mu.RUnlock()
		if !known {
			continue
		}

		hasPrimary := false

		// 1. Provider-level override (Set).
		if hasOverride && override.Present() {
			if override.err != nil {
				s.mu.Lock()
				s.markUnarmed(override.err)
				s.mu.Unlock()
			} else {
				s.Watch(override)
			}
			hasPrimary = true
		}

		// 2. Per-variable overrides (SetVar / SetBundle / MANVI_CREDENTIAL_FD).
		for envVar, ov := range varOverrides {
			role, declared := req.roleOf(envVar)
			if declared && !role.IsSecret() {
				continue
			}
			if !ov.Present() {
				continue
			}
			if ov.err != nil {
				s.mu.Lock()
				s.markUnarmed(ov.err)
				s.mu.Unlock()
			} else {
				s.Watch(ov)
			}
			if !declared || role == RolePrimarySecret {
				hasPrimary = true
			}
		}

		// 3. Every declared secret variable across all secret roles.
		for _, v := range req.EffectiveVars() {
			if !v.Role.IsSecret() {
				continue
			}
			secret, ok, err := r.resolveEnvVar(v.Name, lookup)
			if err != nil {
				s.mu.Lock()
				s.markUnarmed(err)
				s.mu.Unlock()
				continue
			}
			if !ok {
				continue
			}
			s.Watch(secret)
			if v.Role == RolePrimarySecret {
				hasPrimary = true
			}
		}

		// 4. Fallback credential when no primary override or primary env var was set.
		if !hasPrimary && fallback != nil {
			secret, ok, err := fallback.Resolve(name)
			if err != nil {
				// Fallback errors mean this process holds no key for the
				// provider (same contract as Resolve returning *ErrMissing).
				continue
			}
			if ok && secret.Present() {
				if secret.err != nil {
					s.mu.Lock()
					s.markUnarmed(secret.err)
					s.mu.Unlock()
				} else {
					s.Watch(secret)
				}
			}
		}
	}
}

// Clean returns text with every watched credential replaced.
//
// An unarmed scrubber returns Withheld and the reason instead of the text,
// because the text may carry a value it was never able to watch. So does one
// whose buffers memguard has destroyed: a destroyed buffer reads as the empty
// string, and replacing "" would put a redaction mark between every character
// of the text while removing nothing.
func (s *Scrubber) Clean(text string) string {
	s.mu.RLock()
	values, unarmed := s.values, s.unarmed
	s.mu.RUnlock()
	if unarmed != nil {
		return withheld(unarmed)
	}
	for _, v := range values {
		needle := v.String()
		if needle == "" {
			s.mu.Lock()
			s.markUnarmed(errScrubberWiped)
			unarmed = s.unarmed
			s.mu.Unlock()
			return withheld(unarmed)
		}
		text = strings.ReplaceAll(text, needle, Redacted)
	}
	// Each needle points into its entry's locked page, which is freed once the
	// entry is unreachable.
	runtime.KeepAlive(values)
	return text
}

func withheld(reason error) string { return Withheld + ": " + reason.Error() + "]" }

// MaxLen is the length in bytes of the longest value being scrubbed, zero when
// there is none. A caller that searches a stream for these values in windows
// needs it: a window must overlap the next by one byte less than this for a
// value that straddles the edge to be found whole. values is sorted longest
// first (see Watch), so it is the first one's size.
func (s *Scrubber) MaxLen() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.values) == 0 {
		return 0
	}
	return s.values[0].Size()
}

// SafeCut is the greatest offset, no more than limit, at which text can be cut
// when more is still to come: no watched value lies across it, and none that
// further text could complete begins before it. A caller that passes a stream on
// as it arrives keeps what follows the cut. Cleaning the parts then finds what
// cleaning the whole would.
//
// It answers with an offset and never a value. An unarmed scrubber has nothing
// to look for and answers limit; Clean is what withholds its text.
func (s *Scrubber) SafeCut(text string, limit int) int {
	s.mu.RLock()
	values, unarmed := s.values, s.unarmed
	s.mu.RUnlock()
	if unarmed != nil {
		return limit
	}
	cut := limit
	for _, v := range values {
		needle := v.String()
		if needle == "" {
			// Wiped by memguard, which Clean records and reports.
			return limit
		}
		for at := max(0, len(text)-len(needle)+1); at < cut; at++ {
			if strings.HasPrefix(needle, text[at:]) {
				cut = at
				break
			}
		}
	}
	// Moving the cut to the start of one value can put it inside another.
	for moved := true; moved; {
		moved = false
		for _, v := range values {
			needle := v.String()
			if needle == "" {
				return limit
			}
			for at := max(0, cut-len(needle)+1); at < cut; at++ {
				if strings.HasPrefix(text[at:], needle) {
					cut, moved = at, true
					break
				}
			}
		}
	}
	return cut
}

// Count reports how many distinct values are being scrubbed, so a run report
// can say the backstop is armed without describing what it holds.
func (s *Scrubber) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.values)
}
