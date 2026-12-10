package bedrock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

func TestCatalogueAndPricingAreCompleteAndValid(t *testing.T) {
	models := Models()
	if len(models) == 0 {
		t.Fatal("bedrock catalogue is empty")
	}
	for _, m := range models {
		cap, ok := Capability(m)
		if !ok {
			t.Fatalf("Capability(%q) returned false", m)
		}
		if cap.Provider != Name || cap.Model != m {
			t.Fatalf("Capability(%q) = %+v, want provider=%s model=%s", m, cap, Name, m)
		}
		if cap.ContextWindow <= 0 || cap.MaxOutputTokens <= 0 {
			t.Fatalf("Capability(%q) has invalid limits: %+v", m, cap)
		}
		p, ok := PriceOf(m)
		if !ok {
			t.Fatalf("PriceOf(%q) missing price entry", m)
		}
		if err := p.Validate(); err != nil {
			t.Fatalf("PriceOf(%q).Validate(): %v", m, err)
		}
	}
	if _, ok := Capability(DefaultProbeModel); !ok {
		t.Fatalf("DefaultProbeModel %q is not in catalogue", DefaultProbeModel)
	}
}

func TestSigV4SignRequestSetsHeadersAndDoubleEncodesModelID(t *testing.T) {
	payload := []byte(`{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`)
	req, err := http.NewRequest(http.MethodPost,
		"https://bedrock-runtime.us-east-1.amazonaws.com/model/us.anthropic.claude-haiku-4-5-20251001-v1%3A0/converse-stream",
		bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")

	creds := Credentials{
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		SessionToken:    "AQoDYXdzEJr//////////wEaTestSessionToken",
		Region:          "us-east-1",
	}
	fixed := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	if err := SignRequest(req, payload, creds, "bedrock", fixed); err != nil {
		t.Fatalf("SignRequest: %v", err)
	}

	if got := req.Header.Get(headerAmzDate); got != "20261210T120000Z" {
		t.Fatalf("X-Amz-Date = %q, want 20261210T120000Z", got)
	}
	if got := req.Header.Get(headerAmzToken); got != creds.SessionToken {
		t.Fatalf("X-Amz-Security-Token = %q, want %q", got, creds.SessionToken)
	}
	if got := req.Header.Get(headerAmzSHA256); got != sha256Hex(payload) {
		t.Fatalf("X-Amz-Content-Sha256 = %q, want %q", got, sha256Hex(payload))
	}
	auth := req.Header.Get(headerAuth)
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261210/us-east-1/bedrock/aws4_request, SignedHeaders=") {
		t.Fatalf("unexpected Authorization header: %q", auth)
	}
	if !strings.Contains(auth, "x-amz-security-token") {
		t.Fatalf("SignedHeaders missing x-amz-security-token: %q", auth)
	}
	if got := canonicalURI(req.URL); !strings.Contains(got, "%253A0") {
		t.Fatalf("canonicalURI(%s) = %q, want double-encoded %%253A0", req.URL, got)
	}

	// Deterministic re-signing produces identical signature.
	req2, _ := http.NewRequest(http.MethodPost, req.URL.String(), bytes.NewReader(payload))
	req2.Header.Set("Content-Type", "application/json")
	if err := SignRequest(req2, payload, creds, "bedrock", fixed); err != nil {
		t.Fatal(err)
	}
	if req2.Header.Get(headerAuth) != auth {
		t.Fatalf("non-deterministic signature:\n%s\nvs\n%s", auth, req2.Header.Get(headerAuth))
	}
}

func TestEventStreamRoundTripAndCRCCheck(t *testing.T) {
	var wire bytes.Buffer
	wire.Write(EncodeEventFrame(map[string]string{
		":message-type": "event",
		":event-type":   "contentBlockDelta",
		":content-type": "application/json",
	}, []byte(`{"contentBlockIndex":0,"delta":{"text":"hello"}}`)))
	wire.Write(EncodeEventFrame(map[string]string{
		":message-type": "event",
		":event-type":   "messageStop",
	}, []byte(`{"stopReason":"end_turn"}`)))

	r := NewEventStreamReader(bytes.NewReader(wire.Bytes()))
	f1, err := r.Next()
	if err != nil {
		t.Fatalf("frame 1: %v", err)
	}
	if f1.EventType != "contentBlockDelta" || string(f1.Payload) != `{"contentBlockIndex":0,"delta":{"text":"hello"}}` {
		t.Fatalf("frame 1 = %+v", f1)
	}
	f2, err := r.Next()
	if err != nil {
		t.Fatalf("frame 2: %v", err)
	}
	if f2.EventType != "messageStop" {
		t.Fatalf("frame 2 = %+v", f2)
	}
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}

	// Corrupt a payload byte and verify CRC rejection.
	bad := append([]byte(nil), wire.Bytes()...)
	bad[len(bad)-6] ^= 0xff
	rBad := NewEventStreamReader(bytes.NewReader(bad))
	if _, err := rBad.Next(); err != nil {
		t.Fatalf("first frame should still decode: %v", err)
	}
	if _, err := rBad.Next(); err == nil || !strings.Contains(err.Error(), "CRC mismatch") {
		t.Fatalf("expected CRC mismatch error, got %v", err)
	}
}

func TestAdapterStreamsConverseWithSigV4AndToolCalls(t *testing.T) {
	var gotAuth, gotDate, gotToken, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotDate = r.Header.Get("X-Amz-Date")
		gotToken = r.Header.Get("X-Amz-Security-Token")
		gotPath = r.URL.EscapedPath()

		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.Header().Set("x-amzn-requestid", "req-bedrock-123")
		w.WriteHeader(http.StatusOK)

		writeEv := func(evType string, body string) {
			_, _ = w.Write(EncodeEventFrame(map[string]string{
				":message-type": "event",
				":event-type":   evType,
				":content-type": "application/json",
			}, []byte(body)))
		}
		writeEv("messageStart", `{"role":"assistant"}`)
		writeEv("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"Calling tool."}}`)
		writeEv("contentBlockStart", `{"contentBlockIndex":1,"start":{"toolUse":{"toolUseId":"toolu_1","name":"manvi_probe_echo"}}}`)
		writeEv("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"toolUse":{"input":"{\"word\":"}}}`)
		writeEv("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"toolUse":{"input":"\"ok\"}"}}}`)
		writeEv("contentBlockStop", `{"contentBlockIndex":1}`)
		writeEv("messageStop", `{"stopReason":"tool_use"}`)
		writeEv("metadata", `{"usage":{"inputTokens":120,"outputTokens":45,"cacheReadInputTokens":20,"cacheWriteInputTokens":10}}`)
	}))
	defer srv.Close()

	bundle, _ := json.Marshal(Credentials{
		AccessKeyID:      "ASIATESTKEY123456789",
		SecretAccessKey:  "test-secret-access-key-0123456789",
		SessionToken:     "test-sts-session-token",
		Region:           "us-east-1",
		ExpiresAt:        time.Now().UTC().Add(15 * time.Minute),
		RemainingNanoUSD: 20_000_000_000,
		LeaseID:          "lease-1",
		AllowedModels:    []string{DefaultProbeModel},
	})
	secret := credentials.NewSecret(string(bundle), "credential fd")

	adapter := New(srv.URL, "", func() (credentials.Secret, error) { return secret, nil })
	var _ llm.Provider = adapter
	var _ budget.Pricer = adapter
	var _ budget.UnbilledRejector = adapter
	var _ transport.AttemptGatedProvider = adapter

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:  DefaultProbeModel,
		System: "Call the echo tool.",
		Messages: []llm.Message{{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "echo ok"}},
		}},
		Tools: []llm.ToolSchema{{
			Name:        "manvi_probe_echo",
			Description: "echo",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"word":{"type":"string"}}}`),
		}},
		MaxTokens: 256,
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var chunks []llm.Chunk
	for {
		c, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		chunks = append(chunks, c)
	}
	if len(chunks) == 0 {
		t.Fatal("expected streaming chunks")
	}

	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Fatalf("StopReason = %q, want tool_use", resp.StopReason)
	}
	if resp.Usage.InputTokens != 150 || resp.Usage.OutputTokens != 45 || resp.Usage.CacheReadTokens != 20 || resp.Usage.CacheWriteTokens != 10 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	if resp.Message.Provenance == nil || resp.Message.Provenance.Provider != Name {
		t.Fatalf("unexpected provenance: %+v", resp.Message.Provenance)
	}
	if len(resp.Message.Content) != 2 {
		t.Fatalf("expected 2 content blocks (text + tool call), got %d: %+v", len(resp.Message.Content), resp.Message.Content)
	}
	tc, ok := resp.Message.Content[1].(llm.ToolCallBlock)
	if !ok || tc.Name != "manvi_probe_echo" || string(tc.Arguments) != `{"word":"ok"}` {
		t.Fatalf("unexpected tool call block: %+v", resp.Message.Content[1])
	}

	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 ") || gotDate == "" || gotToken != "test-sts-session-token" {
		t.Fatalf("missing SigV4 headers: auth=%q date=%q token=%q", gotAuth, gotDate, gotToken)
	}
	if !strings.HasSuffix(gotPath, "/converse-stream") {
		t.Fatalf("unexpected path %q", gotPath)
	}
}

func TestAdapterRejectsUnapprovedModelInSTSBundle(t *testing.T) {
	bundle, _ := json.Marshal(Credentials{
		AccessKeyID:     "ASIATESTKEY123456789",
		SecretAccessKey: "test-secret-access-key-0123456789",
		SessionToken:    "test-sts-session-token",
		Region:          "us-east-1",
		ExpiresAt:       time.Now().UTC().Add(15 * time.Minute),
		AllowedModels:   []string{"us.anthropic.claude-haiku-4-5-20251001-v1:0"},
	})
	secret := credentials.NewSecret(string(bundle), "credential fd")
	adapter := New("http://127.0.0.1:1", "", func() (credentials.Secret, error) { return secret, nil })

	_, err := adapter.Stream(context.Background(), llm.Request{
		Model: "us.anthropic.claude-opus-4-1-20250805-v1:0",
		Messages: []llm.Message{{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}},
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "AccessDeniedException") {
		t.Fatalf("expected AccessDeniedException for unapproved model, got %v", err)
	}
}

func TestResolveCredentialsBYOKProfileAndExpiredBundle(t *testing.T) {
	dir := t.TempDir()
	credsFile := filepath.Join(dir, "credentials")
	configFile := filepath.Join(dir, "config")
	if err := os.WriteFile(credsFile, []byte("[dev-bedrock]\naws_access_key_id = AKIABYOKTEST\naws_secret_access_key = byok-secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configFile, []byte("[profile dev-bedrock]\nregion = us-west-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"AWS_SHARED_CREDENTIALS_FILE": credsFile,
		"AWS_CONFIG_FILE":             configFile,
	}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }

	secret := credentials.NewSecret("dev-bedrock", "AWS_PROFILE")
	creds, err := resolveCredentialsWith(secret, lookup, time.Now().UTC())
	if err != nil {
		t.Fatalf("resolveCredentialsWith profile: %v", err)
	}
	if creds.AccessKeyID != "AKIABYOKTEST" || creds.SecretAccessKey != "byok-secret-key" || creds.Region != "us-west-2" {
		t.Fatalf("unexpected BYOK creds: %+v", creds)
	}
	if creds.IsBrokered() {
		t.Fatal("BYOK profile credentials should not report IsBrokered() == true")
	}

	// Expired STS bundle must be refused.
	expiredBundle, _ := json.Marshal(Credentials{
		AccessKeyID:     "ASIAEXPIRED",
		SecretAccessKey: "secret",
		SessionToken:    "tok",
		Region:          "us-east-1",
		ExpiresAt:       time.Now().UTC().Add(-1 * time.Minute),
	})
	if _, err := ParseBundle(string(expiredBundle)); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired bundle error, got %v", err)
	}
}
