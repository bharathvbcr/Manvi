package credentials

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

// CredentialFDEnv names the (non-secret) variable that tells this process which
// inherited file descriptor carries its provider credentials: "credential fd v1".
//
// A host that would otherwise put a key in this process's environment — where
// `ps e`, /proc/<pid>/environ and every sibling process of the same user can
// read it — writes one JSON object ({"ANTHROPIC_API_KEY":"..."}) into a pipe,
// closes the write end, and hands the read end to this process as a descriptor
// number >= 3. ClaimFD reads it once at process start, closes it, removes the
// variable, and keeps the values in memory only.
const CredentialFDEnv = "MANVI_CREDENTIAL_FD" //nolint:gosec // G101: the name of the environment variable that says which descriptor carries the key, not a key

// CredentialFDVersion is the protocol version `manvi version --json` reports as
// accepts_credential_fd. Absent from that JSON means a build that predates it.
const CredentialFDVersion = 1

// MaxCredentialFDPayload bounds what ClaimFD reads. A larger payload is an
// error, not a truncation: a cut-off JSON object must not half-apply.
const MaxCredentialFDPayload = 16 << 10

// fdCredentialProviders is the closed set of names the credential fd accepts,
// each with the provider whose credential it supplies. A name outside it is an
// error rather than ignored, so a host that believes it delivered a credential
// learns that this build does not take it.
var fdCredentialProviders = map[string]string{
	"ANTHROPIC_API_KEY":        "anthropic",
	"AWS_BEARER_TOKEN_BEDROCK": "bedrock",
	"AWS_ACCESS_KEY_ID":        "bedrock",
	"AWS_SECRET_ACCESS_KEY":    "bedrock",
	"AWS_SESSION_TOKEN":        "bedrock",
}

var (
	fdMu         sync.RWMutex
	fdVarSecrets map[string]map[string]Secret // provider -> envVar -> credential read from the fd
)

// FDHolds reports whether the credential fd supplied provider's credential, so a
// caller that decides where a key came from (and so which workspace pairs with
// it) does not mistake a missing environment variable for a missing key.
func FDHolds(provider string) bool {
	fdMu.RLock()
	defer fdMu.RUnlock()
	return len(fdVarSecrets[provider]) > 0
}

// fdVarSource returns a copy of what ClaimFD kept, keyed by provider and
// variable name, for NewResolver to seed.
func fdVarSource() map[string]map[string]Secret {
	fdMu.RLock()
	defer fdMu.RUnlock()
	out := make(map[string]map[string]Secret, len(fdVarSecrets))
	for provider, vars := range fdVarSecrets {
		copied := make(map[string]Secret, len(vars))
		for envVar, secret := range vars {
			copied[envVar] = secret
		}
		out[provider] = copied
	}
	return out
}

// ClaimFD takes this process's credentials from the descriptor named by
// MANVI_CREDENTIAL_FD, if that variable is set. Call it first thing in main,
// before any resolver is built or any child is started. With the variable
// unset it does nothing.
//
// The values become the highest-precedence source for their providers in every
// Resolver made afterwards. They are never written to the environment, so no
// child of this process can inherit them. Every failure — a bad number, an
// unreadable or oversized payload, bad JSON, an unknown or empty entry —
// returns an error that does not contain the payload, and the variable is
// removed from the environment whether or not the claim succeeded.
func ClaimFD() error {
	return claimFD(os.LookupEnv, os.Unsetenv, readFD)
}

func claimFD(lookup func(string) (string, bool), unset func(string) error, read func(fd int) ([]byte, error)) error {
	raw, set := lookup(CredentialFDEnv)
	if !set {
		return nil
	}
	if err := unset(CredentialFDEnv); err != nil {
		return fmt.Errorf("credential fd: cannot remove %s from the environment: %w", CredentialFDEnv, err)
	}
	fd, err := parseFDNumber(raw)
	if err != nil {
		return err
	}
	payload, err := read(fd)
	if err != nil {
		return err
	}
	secrets, err := parseFDPayload(payload)
	if err != nil {
		return err
	}
	fdMu.Lock()
	fdVarSecrets = secrets
	fdMu.Unlock()
	return nil
}

// parseFDNumber accepts decimal digits only: no sign, no space, no prefix.
func parseFDNumber(raw string) (int, error) {
	if raw == "" || len(raw) > 9 {
		return 0, fmt.Errorf("credential fd: %s is not a descriptor number", CredentialFDEnv)
	}
	fd := 0
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("credential fd: %s is not a descriptor number", CredentialFDEnv)
		}
		fd = fd*10 + int(c-'0')
	}
	if fd < 3 {
		return 0, fmt.Errorf("credential fd: %s must name a descriptor of 3 or more", CredentialFDEnv)
	}
	return fd, nil
}

// readFD reads descriptor fd to EOF and closes it.
func readFD(fd int) ([]byte, error) {
	f := os.NewFile(uintptr(fd), "credential-fd")
	if f == nil {
		return nil, errors.New("credential fd: descriptor is not open")
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, MaxCredentialFDPayload+1))
	if err != nil {
		return nil, errors.New("credential fd: descriptor could not be read")
	}
	if len(data) > MaxCredentialFDPayload {
		return nil, fmt.Errorf("credential fd: payload is larger than %d bytes", MaxCredentialFDPayload)
	}
	return data, nil
}

// parseFDPayload decodes exactly one JSON object of string to string. Its errors
// never quote the payload: encoding/json's own messages are not forwarded.
func parseFDPayload(data []byte) (map[string]map[string]Secret, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var entries map[string]string
	if err := dec.Decode(&entries); err != nil || entries == nil {
		return nil, errors.New("credential fd: payload is not one JSON object of strings")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("credential fd: payload has data after the JSON object")
	}
	if len(entries) == 0 {
		return nil, errors.New("credential fd: payload names no credential")
	}
	secrets := make(map[string]map[string]Secret, len(entries))
	for name, value := range entries {
		provider, known := fdCredentialProviders[name]
		if !known {
			return nil, errors.New("credential fd: payload names a credential this build does not accept")
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, errors.New("credential fd: payload has an empty credential")
		}
		if secrets[provider] == nil {
			secrets[provider] = make(map[string]Secret)
		}
		secrets[provider][name] = NewSecret(value, "credential fd")
	}
	return secrets, nil
}
