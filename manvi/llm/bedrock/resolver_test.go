package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func bedrockSuccessServer(t *testing.T, capture func(r *http.Request)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if capture != nil {
			capture(r)
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		events := []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":5,"output_tokens":0}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
			`{"type":"message_stop"}`,
		}
		for _, ev := range events {
			env, _ := json.Marshal(map[string]string{
				"bytes": base64.StdEncoding.EncodeToString([]byte(ev)),
			})
			_, _ = w.Write(encodeEventStreamFrame(env))
		}
	}))
}

func drainStream(t *testing.T, s llm.Stream) {
	t.Helper()
	defer func() { _ = s.Close() }()
	for {
		if _, err := s.Next(); err == io.EOF {
			return
		} else if err != nil {
			t.Fatalf("stream.Next: %v", err)
		}
	}
}

func TestAuthorizeRequestViaResolverSigV4WithSessionToken(t *testing.T) {
	var gotAuth, gotSessionToken string
	srv := bedrockSuccessServer(t, func(r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotSessionToken = r.Header.Get("X-Amz-Security-Token")
	})
	defer srv.Close()

	// Supply temporary STS/SSO credentials in-process via Resolver without mutating process env.
	r := credentials.NewResolver()
	r.SetBundle(Name, map[string]credentials.Secret{
		"AWS_ACCESS_KEY_ID":     credentials.NewSecret("ASIARESOLVERKEY01", "in-process"),
		"AWS_SECRET_ACCESS_KEY": credentials.NewSecret("resolver-secret-key-012345", "in-process"),
		"AWS_SESSION_TOKEN":     credentials.NewSecret("resolver-sts-session-token-987", "in-process"),
	})

	adapter := New(Config{
		Region:     "us-west-2",
		Endpoint:   srv.URL,
		Resolver:   r,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) },
	}, nil)

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	drainStream(t, stream)

	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=ASIARESOLVERKEY01/20261216/us-west-2/bedrock/aws4_request,") {
		t.Fatalf("unexpected Authorization header: %q", gotAuth)
	}
	if !strings.Contains(gotAuth, "x-amz-security-token") {
		t.Fatalf("expected x-amz-security-token in SignedHeaders: %q", gotAuth)
	}
	if gotSessionToken != "resolver-sts-session-token-987" {
		t.Fatalf("X-Amz-Security-Token = %q, want %q", gotSessionToken, "resolver-sts-session-token-987")
	}
}

func TestAuthorizeRequestViaResolverBearerToken(t *testing.T) {
	var gotAuth string
	srv := bedrockSuccessServer(t, func(r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
	})
	defer srv.Close()

	r := credentials.NewResolver()
	r.SetVar(Name, "AWS_BEARER_TOKEN_BEDROCK", credentials.NewSecret("bedrock-api-key-from-resolver", "in-process"))

	adapter := New(Config{
		Region:     "us-east-1",
		Endpoint:   srv.URL,
		Resolver:   r,
		HTTPClient: srv.Client(),
	}, nil)

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	drainStream(t, stream)

	if gotAuth != "Bearer bedrock-api-key-from-resolver" {
		t.Fatalf("Authorization = %q, want %q", gotAuth, "Bearer bedrock-api-key-from-resolver")
	}
}

func TestAuthorizeRequestConfigOverridesTakePrecedenceOverResolver(t *testing.T) {
	var gotAuth string
	srv := bedrockSuccessServer(t, func(r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
	})
	defer srv.Close()

	r := credentials.NewResolver()
	r.SetVar(Name, "AWS_BEARER_TOKEN_BEDROCK", credentials.NewSecret("should-not-win-over-cfg", "in-process"))

	adapter := New(Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "AKIACFGOVERRIDE",
		SecretAccessKey: "cfg-secret-override",
		Resolver:        r,
		HTTPClient:      srv.Client(),
		Now:             func() time.Time { return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) },
	}, nil)

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	drainStream(t, stream)

	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKIACFGOVERRIDE/20261216/us-east-1/bedrock/aws4_request,") {
		t.Fatalf("expected explicit Config SigV4 to win over Resolver bearer token, got %q", gotAuth)
	}
}
