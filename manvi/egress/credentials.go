// Package egress implements a lightweight host-side HTTP and HTTPS CONNECT
// domain-allowlist proxy with origin-bound credential injection and JSONL audit
// logging.
//
// Real API credentials never enter sandboxed child environments. Instead,
// children receive placeholder tokens of the form "waylode-proxy-<id>". When
// an outbound HTTP request (or origin-gateway request) reaches the proxy for
// the exact bound origin, the proxy replaces the placeholder with the real
// sealed credential. Requests targeting any other origin are refused without
// disclosing or forwarding the real credential.
package egress

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// PlaceholderPrefix is the prefix of placeholder tokens handed to sandboxed
// child processes in place of real credentials.
const PlaceholderPrefix = "waylode-proxy-"

var (
	// ErrInvalidBinding is returned when a credential binding is malformed.
	ErrInvalidBinding = errors.New("egress: invalid credential binding")
	// ErrOriginMismatch is returned when a placeholder token is sent to an
	// origin other than its exact bound origin.
	ErrOriginMismatch = errors.New("egress: placeholder token sent to unauthorized origin")
)

// CredentialBinding binds a placeholder token ("waylode-proxy-<ID>") to an
// exact normalized origin ("scheme://host[:port]") and a sealed secret.
type CredentialBinding struct {
	ID          string
	Origin      string
	Secret      credentials.Secret
	HeaderNames []string
}

type normalizedBinding struct {
	id          string
	placeholder string
	origin      string
	targetURL   *url.URL
	secret      credentials.Secret
	headerNames map[string]bool
}

// CredentialStore manages origin-bound credentials sealed in memguard enclaves.
type CredentialStore struct {
	mu          sync.RWMutex
	byID        map[string]*normalizedBinding
	placeholder map[string]*normalizedBinding
}

// NewCredentialStore constructs an empty CredentialStore.
func NewCredentialStore() *CredentialStore {
	return &CredentialStore{
		byID:        make(map[string]*normalizedBinding),
		placeholder: make(map[string]*normalizedBinding),
	}
}

// PlaceholderFor returns the deterministic placeholder token for binding id.
func PlaceholderFor(id string) string {
	return PlaceholderPrefix + id
}

// Bind registers or updates a credential binding.
//
// ID must be non-empty and free of whitespace or '/' characters. Origin must be
// an absolute http or https URL with no path, query, fragment, or userinfo.
func (s *CredentialStore) Bind(b CredentialBinding) error {
	id := strings.TrimSpace(b.ID)
	if id == "" || strings.ContainsAny(id, " \t\r\n/\\") {
		return fmt.Errorf("%w: invalid binding id %q", ErrInvalidBinding, b.ID)
	}
	origin, parsed, err := normalizeOriginURL(b.Origin)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidBinding, err)
	}
	if !b.Secret.Present() {
		return fmt.Errorf("%w: secret for %q is empty", ErrInvalidBinding, id)
	}

	var headers map[string]bool
	if len(b.HeaderNames) > 0 {
		headers = make(map[string]bool, len(b.HeaderNames))
		for _, h := range b.HeaderNames {
			canonical := http.CanonicalHeaderKey(strings.TrimSpace(h))
			if canonical != "" {
				headers[canonical] = true
			}
		}
	}

	ph := PlaceholderFor(id)
	nb := &normalizedBinding{
		id:          id,
		placeholder: ph,
		origin:      origin,
		targetURL:   parsed,
		secret:      b.Secret,
		headerNames: headers,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.byID[id] = nb
	s.placeholder[ph] = nb
	return nil
}

// TargetOrigin returns the bound target URL for gateway requests (/proxy/<id>/...).
func (s *CredentialStore) TargetOrigin(id string) (*url.URL, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	nb, ok := s.byID[id]
	if !ok {
		return nil, false
	}
	cp := *nb.targetURL
	return &cp, true
}

// InjectHeaders scans headers for any placeholder token ("waylode-proxy-<id>").
//
// If a placeholder appears in a request whose targetOrigin does NOT exactly
// match the binding's origin, InjectHeaders fails closed with ErrOriginMismatch
// and returns the binding ID without modifying headers.
//
// When targetOrigin matches exactly, every occurrence of the placeholder in
// permitted headers is replaced with the revealed secret (and the binding ID
// is returned).
func (s *CredentialStore) InjectHeaders(headers http.Header, targetOrigin string) (injectedID string, err error) {
	if s == nil {
		return "", nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.placeholder) == 0 {
		return "", nil
	}

	type match struct {
		headerKey string
		valueIdx  int
		binding   *normalizedBinding
	}
	var matches []match

	for k, vals := range headers {
		canonicalKey := http.CanonicalHeaderKey(k)
		for idx, val := range vals {
			if !strings.Contains(val, PlaceholderPrefix) {
				continue
			}
			for ph, nb := range s.placeholder {
				if !strings.Contains(val, ph) {
					continue
				}
				if targetOrigin != nb.origin {
					return nb.id, fmt.Errorf("%w: binding %q bound to %s, got %s",
						ErrOriginMismatch, nb.id, nb.origin, targetOrigin)
				}
				if len(nb.headerNames) > 0 && !nb.headerNames[canonicalKey] {
					return nb.id, fmt.Errorf("%w: binding %q cannot be injected into header %s",
						ErrOriginMismatch, nb.id, canonicalKey)
				}
				matches = append(matches, match{
					headerKey: k,
					valueIdx:  idx,
					binding:   nb,
				})
			}
		}
	}

	for _, m := range matches {
		revealed, revealErr := m.binding.secret.Reveal()
		if revealErr != nil {
			return m.binding.id, fmt.Errorf("egress: opening sealed credential %q: %w", m.binding.id, revealErr)
		}
		vals := headers[m.headerKey]
		vals[m.valueIdx] = strings.ReplaceAll(vals[m.valueIdx], m.binding.placeholder, revealed)
		injectedID = m.binding.id
	}
	return injectedID, nil
}

// normalizeOriginURL validates and normalizes an origin URL to "scheme://host[:port]".
// Default ports (80 for http, 443 for https) are stripped for canonical matching.
func normalizeOriginURL(raw string) (string, *url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", nil, fmt.Errorf("parse origin %q: %w", raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", nil, fmt.Errorf("origin %q must use http or https scheme", raw)
	}
	if u.User != nil {
		return "", nil, fmt.Errorf("origin %q must not contain userinfo", raw)
	}
	if u.Path != "" && u.Path != "/" {
		return "", nil, fmt.Errorf("origin %q must not contain a path", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", nil, fmt.Errorf("origin %q must not contain query or fragment", raw)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", nil, fmt.Errorf("origin %q omits host", raw)
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	hostPort := host
	if strings.Contains(host, ":") {
		hostPort = "[" + host + "]"
	}
	if port != "" {
		hostPort += ":" + port
	}
	norm := scheme + "://" + hostPort
	parsed := &url.URL{
		Scheme: scheme,
		Host:   hostPort,
	}
	return norm, parsed, nil
}

// originFromURL computes the canonical "scheme://host[:port]" string for u.
func originFromURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if scheme == "" || host == "" {
		return ""
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	hostPort := host
	if strings.Contains(host, ":") {
		hostPort = "[" + host + "]"
	}
	if port != "" {
		hostPort += ":" + port
	}
	return scheme + "://" + hostPort
}
