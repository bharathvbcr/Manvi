package labs

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func TestAdapterSatisfiesContracts(t *testing.T) {
	a := New("", "sess-1", "manvi-test/1", func() (credentials.Secret, error) {
		return credentials.NewSecret("tok-secret-value-1234", "test"), nil
	})
	var _ llm.Provider = a
	var _ budget.Pricer = a
	var _ budget.UnbilledRejector = a

	if !a.AttemptGateSupported() {
		t.Fatal("AttemptGateSupported must be true")
	}
	for _, model := range Models() {
		p, ok := a.PriceOf(model)
		if !ok {
			t.Fatalf("model %q missing price", model)
		}
		if err := p.Validate(); err != nil {
			t.Fatalf("model %q invalid price: %v", model, err)
		}
		if _, ok := a.Capability(model); !ok {
			t.Fatalf("model %q missing capability", model)
		}
	}
	for _, status := range []int{400, 401, 402, 403, 404, 413, 429, 503, 529} {
		if !a.RejectionUnbilled(status) {
			t.Fatalf("expected status %d to be unbilled", status)
		}
	}
	if a.RejectionUnbilled(500) {
		t.Fatal("status 500 must not be marked unbilled")
	}
}

func TestStreamAttestationAndBalancePropagation(t *testing.T) {
	const rawToken = "labs-session-token-1234567890"
	const sessionID = "sess-abc-123"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != MessagesPath {
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if got := r.Header.Get("Authorization"); got != "Bearer "+rawToken {
			t.Errorf("Authorization = %q", got)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.Header.Get(HeaderSessionID); got != sessionID {
			t.Errorf("session header = %q, want %q", got, sessionID)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		ts := r.Header.Get(HeaderTimestamp)
		nonce := r.Header.Get(HeaderNonce)
		sig := r.Header.Get(HeaderSignature)
		if ts == "" || nonce == "" || sig == "" || r.Header.Get(HeaderHarnessVersion) == "" {
			t.Errorf("missing attestation headers")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		sum := sha256.Sum256(body)
		canonical := CanonicalAttestationString(r.Method, r.URL.Path, sessionID, ts, nonce, hex.EncodeToString(sum[:]))
		mac := hmac.New(sha256.New, []byte(rawToken))
		_, _ = mac.Write([]byte(canonical))
		wantSig := hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(sig), []byte(wantSig)) {
			t.Errorf("signature mismatch: got %q want %q", sig, wantSig)
			w.WriteHeader(http.StatusForbidden)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set(HeaderRemainingNanoUSD, "19850000000")
		w.Header().Set(HeaderSpentNanoUSD, "150000000")
		w.Header().Set(HeaderCapNanoUSD, "20000000000")
		w.WriteHeader(http.StatusOK)

		events := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":100}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello bedrock\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":25}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, e := range events {
			_, _ = io.WriteString(w, e)
		}
	}))
	defer srv.Close()

	a := New(srv.URL, sessionID, "manvi/test", func() (credentials.Secret, error) {
		return credentials.NewSecret(rawToken, "credential fd"), nil
	})
	st, err := a.Stream(context.Background(), llm.Request{
		Model: DefaultProbeModel,
		Messages: []llm.Message{{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}},
		}},
		MaxTokens: 128,
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer st.Close()

	var text strings.Builder
	for {
		ch, err := st.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		if ch.Kind == llm.ChunkText {
			text.WriteString(ch.Text)
		}
	}
	resp, err := st.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}
	if text.String() != "hello bedrock" {
		t.Fatalf("text = %q, want %q", text.String(), "hello bedrock")
	}
	if resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 25 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	bal, ok := a.LastBalance()
	if !ok {
		t.Fatal("expected LastBalance to be populated from response headers")
	}
	if bal.RemainingNanoUSD != 19_850_000_000 || bal.SpentNanoUSD != 150_000_000 || bal.CapNanoUSD != 20_000_000_000 || !bal.ReadOnly {
		t.Fatalf("unexpected balance: %+v", bal)
	}
}

func TestStreamHTTP402ReturnsGrantExhaustedWithBYOKGuidance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(HeaderRemainingNanoUSD, "0")
		w.Header().Set(HeaderCapNanoUSD, "20000000000")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, `{"error":{"type":"grant_exhausted","message":"$20.00 Labs grant limit reached"}}`)
	}))
	defer srv.Close()

	a := New(srv.URL, "sess-402", "manvi/test", func() (credentials.Secret, error) {
		return credentials.NewSecret("tok-402-secret-value", "credential fd"), nil
	})
	_, err := a.Stream(context.Background(), llm.Request{
		Model: DefaultProbeModel,
		Messages: []llm.Message{{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}},
		}},
		MaxTokens: 64,
	})
	var exhausted *GrantExhaustedError
	if !errors.As(err, &exhausted) {
		t.Fatalf("expected *GrantExhaustedError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "BYOK") || !strings.Contains(err.Error(), "manvi use anthropic") {
		t.Fatalf("error should explain how to switch to BYOK: %v", err)
	}
}
