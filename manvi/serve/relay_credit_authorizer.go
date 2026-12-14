package serve

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

const (
	// RelayCreditReservePath is the gitpulse-relay endpoint for credit reservation,
	// matching GitPulse-labs's CREDIT_RESERVE_PATH.
	RelayCreditReservePath = "/v1/credits/reserve"

	// RelayURLEnv configures the gitpulse-relay base URL for direct metered credit authorization.
	RelayURLEnv = "WAYLODE_RELAY_URL"
	// ManviRelayURLEnv is the Manvi-scoped operator alias for RelayURLEnv.
	ManviRelayURLEnv = "MANVI_RELAY_URL"
	// RelayTokenEnv holds the scoped bearer token for gitpulse-relay credit authorization.
	RelayTokenEnv = "WAYLODE_RELAY_TOKEN"
	// ManviRelayTokenEnv is the Manvi-scoped operator alias for RelayTokenEnv.
	ManviRelayTokenEnv = "MANVI_RELAY_TOKEN"
	// LegacyRelayTokenEnv is the legacy GITPULSE_* alias for RelayTokenEnv.
	LegacyRelayTokenEnv = "GITPULSE_RELAY_TOKEN"

	// MeteredComputeConsentHeader matches GitPulse-labs's CONSENT_HEADER.
	MeteredComputeConsentHeader = "X-Waylode-Metered-Compute-Consent"
	// DefaultMeteredComputeConsentValue matches GitPulse-labs's active disclosure consent header value.
	DefaultMeteredComputeConsentValue = "ack;version=2026-12-metered-compute-v1"

	defaultRelayHTTPTimeout  = 15 * time.Second
	maxRelayResponseBytes    = 64 * 1024
	defaultRelayCapabilityID = "metered_bedrock_inference"
)

// HTTPRelayCreditAuthorizerConfig configures HTTPRelayCreditAuthorizer.
type HTTPRelayCreditAuthorizerConfig struct {
	BaseURL       string
	BearerToken   string
	ConsentHeader string
	Timeout       time.Duration
	HTTPClient    *http.Client
}

// HTTPRelayCreditAuthorizer authorizes metered spend directly against
// gitpulse-relay (POST /v1/credits/reserve) with TLS enforcement, strict
// timeouts, fail-closed semantics, and scrubbed bearer tokens.
type HTTPRelayCreditAuthorizer struct {
	baseURL       string
	bearerToken   credentials.Secret
	consentHeader string
	client        *http.Client
}

type relayReserveRequest struct {
	RootTaskID              string `json:"root_task_id"`
	Repository              string `json:"repository"`
	PullNumber              uint64 `json:"pull_number"`
	HeadSHA                 string `json:"head_sha"`
	RequestedUSDCeilingNano uint64 `json:"requested_usd_ceiling_nano"`
	Capability              string `json:"capability"`
	Kind                    string `json:"kind,omitempty"`
	RequestID               string `json:"request_id,omitempty"`
	ConsumedSpendNano       uint64 `json:"consumed_spend_nano,omitempty"`
	EstimatedCostNano       uint64 `json:"estimated_cost_nano,omitempty"`
}

type relayReserveResponse struct {
	Allowed                  *bool  `json:"allowed,omitempty"`
	ReservationID            string `json:"reservation_id,omitempty"`
	AuthorizedUSDCeilingNano uint64 `json:"authorized_usd_ceiling_nano"`
	ExpiresAtMs              uint64 `json:"expires_at_ms,omitempty"`
	ReasonCode               string `json:"reason_code,omitempty"`
	Message                  string `json:"message,omitempty"`
	Error                    string `json:"error,omitempty"`
}

// ValidateRelayBaseURL rejects empty or non-HTTPS relay URLs except loopback
// test hosts (http://127.0.0.1, http://localhost, http://[::1]), matching
// GitPulse-labs's HttpMeteredCreditClient::new.
func ValidateRelayBaseURL(raw string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return "", errors.New("gitpulse-relay URL is empty")
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("gitpulse-relay URL is malformed")
	}
	if parsed.User != nil {
		return "", errors.New("gitpulse-relay URL must not embed credentials")
	}
	isHTTPS := strings.HasPrefix(base, "https://")
	isLoopback := strings.HasPrefix(base, "http://127.0.0.1") ||
		strings.HasPrefix(base, "http://localhost") ||
		strings.HasPrefix(base, "http://[::1]")
	if !isHTTPS && !isLoopback {
		return "", errors.New("gitpulse-relay URL must use https://")
	}
	return base, nil
}

// NewHTTPRelayCreditAuthorizer builds a fail-closed HTTP credit authorizer.
func NewHTTPRelayCreditAuthorizer(cfg HTTPRelayCreditAuthorizerConfig) (*HTTPRelayCreditAuthorizer, error) {
	base, err := ValidateRelayBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(cfg.BearerToken)
	if token == "" {
		return nil, errors.New("gitpulse-relay bearer token is required")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultRelayHTTPTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				Proxy: nil,
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
				},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	consent := strings.TrimSpace(cfg.ConsentHeader)
	if consent == "" {
		consent = DefaultMeteredComputeConsentValue
	}
	return &HTTPRelayCreditAuthorizer{
		baseURL:       base,
		bearerToken:   credentials.NewSecret(token, RelayTokenEnv),
		consentHeader: consent,
		client:        client,
	}, nil
}

// NewHTTPRelayCreditAuthorizerFromEnv constructs an HTTPRelayCreditAuthorizer
// when relay environment variables are configured. Returns (nil, nil) when
// neither URL nor token is set, and fails closed if configuration is partial or
// invalid.
func NewHTTPRelayCreditAuthorizerFromEnv() (*HTTPRelayCreditAuthorizer, error) {
	rawURL := strings.TrimSpace(os.Getenv(RelayURLEnv))
	if rawURL == "" {
		rawURL = strings.TrimSpace(os.Getenv(ManviRelayURLEnv))
	}
	rawToken := strings.TrimSpace(os.Getenv(RelayTokenEnv))
	if rawToken == "" {
		rawToken = strings.TrimSpace(os.Getenv(ManviRelayTokenEnv))
	}
	if rawToken == "" {
		rawToken = strings.TrimSpace(os.Getenv(LegacyRelayTokenEnv))
	}
	if rawURL == "" && rawToken == "" {
		return nil, nil
	}
	if rawURL == "" {
		return nil, errors.New("gitpulse-relay token configured without relay URL")
	}
	if rawToken == "" {
		return nil, errors.New("gitpulse-relay URL configured without bearer token")
	}
	return NewHTTPRelayCreditAuthorizer(HTTPRelayCreditAuthorizerConfig{
		BaseURL:     rawURL,
		BearerToken: rawToken,
	})
}

func (a *HTTPRelayCreditAuthorizer) scrub(msg string) string {
	cleaned := ScrubBudgetEnvelopes(msg)
	if tok, err := a.bearerToken.Reveal(); err == nil && tok != "" {
		cleaned = strings.ReplaceAll(cleaned, tok, credentials.Redacted)
	}
	return cleaned
}

// AuthorizeSpend posts a metered credit reservation request to gitpulse-relay
// and fails closed on any transport error, non-2xx status, denial, or zero
// authorized USD ceiling.
func (a *HTTPRelayCreditAuthorizer) AuthorizeSpend(ctx context.Context, req RelayCreditAuthRequest) (RelayCreditAuthResult, error) {
	if a == nil {
		return RelayCreditAuthResult{}, errors.New("relay credit authorizer is nil")
	}
	requestedCeiling := req.USDCeilingNano
	if requestedCeiling == 0 {
		requestedCeiling = saturatingAddUint64(req.ConsumedSpendNano, req.EstimatedCostNano)
	}
	payload := relayReserveRequest{
		RootTaskID:              req.RootTaskID,
		RequestedUSDCeilingNano: requestedCeiling,
		Capability:              defaultRelayCapabilityID,
		Kind:                    req.Kind,
		RequestID:               req.RequestID,
		ConsumedSpendNano:       req.ConsumedSpendNano,
		EstimatedCostNano:       req.EstimatedCostNano,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return RelayCreditAuthResult{}, fmt.Errorf("encode relay credit reserve request: %w", err)
	}

	endpoint := a.baseURL + RelayCreditReservePath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return RelayCreditAuthResult{}, errors.New(a.scrub(fmt.Sprintf("build relay credit reserve request: %v", err)))
	}
	token, err := a.bearerToken.Reveal()
	if err != nil || strings.TrimSpace(token) == "" {
		return RelayCreditAuthResult{}, errors.New("gitpulse-relay bearer token unavailable")
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if a.consentHeader != "" {
		httpReq.Header.Set(MeteredComputeConsentHeader, a.consentHeader)
	}

	resp, err := a.client.Do(httpReq)
	if err != nil {
		return RelayCreditAuthResult{}, errors.New(a.scrub(fmt.Sprintf("relay credit reservation request failed: %v", err)))
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxRelayResponseBytes+1))
	if err != nil {
		return RelayCreditAuthResult{}, errors.New(a.scrub(fmt.Sprintf("read relay credit reservation reply: %v", err)))
	}
	if len(respBody) > maxRelayResponseBytes {
		return RelayCreditAuthResult{}, errors.New("relay credit reservation reply exceeded maximum size")
	}

	var parsed relayReserveResponse
	_ = json.Unmarshal(respBody, &parsed)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		reason := strings.TrimSpace(parsed.ReasonCode)
		if reason == "" {
			reason = fmt.Sprintf("http_%d", resp.StatusCode)
		}
		msg := strings.TrimSpace(parsed.Message)
		if msg == "" {
			msg = strings.TrimSpace(parsed.Error)
		}
		if msg == "" {
			msg = fmt.Sprintf("relay credit reservation failed (HTTP %d)", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusPaymentRequired || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			return RelayCreditAuthResult{
				Allowed:    false,
				ReasonCode: a.scrub(reason),
				Message:    a.scrub(msg),
			}, nil
		}
		return RelayCreditAuthResult{}, errors.New(a.scrub(msg))
	}

	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return RelayCreditAuthResult{}, errors.New("decode relay credit reservation reply: invalid JSON")
	}
	if parsed.Allowed != nil && !*parsed.Allowed {
		reason := strings.TrimSpace(parsed.ReasonCode)
		if reason == "" {
			reason = "credit_denied"
		}
		msg := strings.TrimSpace(parsed.Message)
		if msg == "" {
			msg = "relay denied credit reservation"
		}
		return RelayCreditAuthResult{
			Allowed:                  false,
			AuthorizedUSDCeilingNano: parsed.AuthorizedUSDCeilingNano,
			ReasonCode:               a.scrub(reason),
			Message:                  a.scrub(msg),
		}, nil
	}
	if parsed.AuthorizedUSDCeilingNano == 0 {
		return RelayCreditAuthResult{}, errors.New("relay authorized zero USD ceiling")
	}
	return RelayCreditAuthResult{
		Allowed:                  true,
		AuthorizedUSDCeilingNano: parsed.AuthorizedUSDCeilingNano,
		ReasonCode:               a.scrub(parsed.ReasonCode),
		Message:                  a.scrub(parsed.Message),
	}, nil
}
