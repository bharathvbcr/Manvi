package serve

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestValidateRelayBaseURL(t *testing.T) {
	valid := []string{
		"https://relay.waylode.dev",
		"https://relay.waylode.dev/",
		"http://127.0.0.1:8080",
		"http://localhost:9000",
		"http://[::1]:9000",
	}
	for _, raw := range valid {
		if _, err := ValidateRelayBaseURL(raw); err != nil {
			t.Errorf("ValidateRelayBaseURL(%q) unexpected error: %v", raw, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"http://relay.waylode.dev",
		"http://10.0.0.5:8080",
		"ftp://relay.waylode.dev",
		"https://user:pass@relay.waylode.dev",
	}
	for _, raw := range invalid {
		if _, err := ValidateRelayBaseURL(raw); err == nil {
			t.Errorf("ValidateRelayBaseURL(%q) expected error, got nil", raw)
		}
	}
}

func TestHTTPRelayCreditAuthorizerAuthorizeAndFailClosed(t *testing.T) {
	const secretToken = "relay-bearer-secret-987654321"

	var gotPath, gotAuth, gotConsent string
	var gotBody relayReserveRequest
	var status int
	var respPayload any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotConsent = r.Header.Get(MeteredComputeConsentHeader)
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 16*1024))
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(respPayload)
	}))
	defer srv.Close()

	auth, err := NewHTTPRelayCreditAuthorizer(HTTPRelayCreditAuthorizerConfig{
		BaseURL:     srv.URL,
		BearerToken: secretToken,
		Timeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewHTTPRelayCreditAuthorizer: %v", err)
	}

	// 1. Successful reservation.
	status = http.StatusOK
	respPayload = map[string]any{
		"reservation_id":              "res-123",
		"authorized_usd_ceiling_nano": 5_000_000_000,
		"expires_at_ms":               2_000_000_000_000,
	}
	res, err := auth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{
		RootTaskID:        "task-1",
		Kind:              "spawn",
		RequestID:         "req-1",
		ConsumedSpendNano: 100_000_000,
		EstimatedCostNano: 250_000_000,
		USDCeilingNano:    5_000_000_000,
	})
	if err != nil {
		t.Fatalf("AuthorizeSpend success case failed: %v", err)
	}
	if !res.Allowed || res.AuthorizedUSDCeilingNano != 5_000_000_000 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if gotPath != RelayCreditReservePath {
		t.Fatalf("path = %q, want %q", gotPath, RelayCreditReservePath)
	}
	if gotAuth != "Bearer "+secretToken {
		t.Fatalf("Authorization header mismatch")
	}
	if gotConsent != DefaultMeteredComputeConsentValue {
		t.Fatalf("consent header = %q, want %q", gotConsent, DefaultMeteredComputeConsentValue)
	}
	if gotBody.RootTaskID != "task-1" || gotBody.RequestedUSDCeilingNano != 5_000_000_000 {
		t.Fatalf("unexpected request body: %+v", gotBody)
	}

	// 2. HTTP 402 Payment Required denial scrubs any echoed bearer token.
	status = http.StatusPaymentRequired
	respPayload = map[string]any{
		"reason_code": "insufficient_credits",
		"message":     "grant exhausted for token " + secretToken,
	}
	res, err = auth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{
		RootTaskID: "task-1", Kind: "spawn", RequestID: "req-2", USDCeilingNano: 1_000_000_000,
	})
	if err != nil {
		t.Fatalf("402 denial should return Allowed=false, got err: %v", err)
	}
	if res.Allowed || res.ReasonCode != "insufficient_credits" {
		t.Fatalf("expected denial, got %+v", res)
	}
	if strings.Contains(res.Message, secretToken) {
		t.Fatalf("bearer token leaked in denial message: %q", res.Message)
	}

	// 3. Zero authorized ceiling fails closed.
	status = http.StatusOK
	respPayload = map[string]any{
		"reservation_id":              "res-zero",
		"authorized_usd_ceiling_nano": 0,
	}
	if _, err := auth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{
		RootTaskID: "task-1", Kind: "spawn", RequestID: "req-3", USDCeilingNano: 1_000_000_000,
	}); err == nil {
		t.Fatal("expected zero authorized_usd_ceiling_nano to fail closed")
	}

	// 4. HTTP 500 fails closed with scrubbed error.
	status = http.StatusInternalServerError
	respPayload = map[string]any{
		"error": "upstream failure " + secretToken,
	}
	if _, err := auth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{
		RootTaskID: "task-1", Kind: "verification", RequestID: "req-4", USDCeilingNano: 1_000_000_000,
	}); err == nil {
		t.Fatal("expected HTTP 500 to fail closed")
	} else if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("bearer token leaked in 500 error: %q", err.Error())
	}

	// 5. Transport failure (closed server) fails closed.
	srv.Close()
	if _, err := auth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{
		RootTaskID: "task-1", Kind: "spawn", RequestID: "req-5", USDCeilingNano: 1_000_000_000,
	}); err == nil {
		t.Fatal("expected transport error to fail closed")
	}
}

func TestNewHTTPRelayCreditAuthorizerFromEnvPartialFailsClosed(t *testing.T) {
	t.Setenv(RelayURLEnv, "")
	t.Setenv(ManviRelayURLEnv, "")
	t.Setenv(RelayTokenEnv, "")
	t.Setenv(ManviRelayTokenEnv, "")
	t.Setenv(LegacyRelayTokenEnv, "")

	// Unset returns nil, nil.
	if a, err := NewHTTPRelayCreditAuthorizerFromEnv(); err != nil || a != nil {
		t.Fatalf("unset env = (%v, %v), want (nil, nil)", a, err)
	}

	// URL without token fails closed.
	t.Setenv(RelayURLEnv, "https://relay.waylode.dev")
	if _, err := NewHTTPRelayCreditAuthorizerFromEnv(); err == nil {
		t.Fatal("expected URL without token to fail closed")
	}

	// Non-HTTPS URL fails closed even with token.
	t.Setenv(RelayURLEnv, "http://relay.waylode.dev")
	t.Setenv(RelayTokenEnv, "tok-secret")
	if _, err := NewHTTPRelayCreditAuthorizerFromEnv(); err == nil {
		t.Fatal("expected non-HTTPS relay URL to fail closed")
	}

	// Valid HTTPS URL + token succeeds.
	t.Setenv(RelayURLEnv, "https://relay.waylode.dev")
	a, err := NewHTTPRelayCreditAuthorizerFromEnv()
	if err != nil || a == nil {
		t.Fatalf("valid env = (%v, %v), want non-nil authorizer", a, err)
	}
}
