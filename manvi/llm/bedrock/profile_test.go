package bedrock

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// writeProfileFiles points the AWS shared-config environment at a temporary
// config and keys file so a test never reads the operator's own ~/.aws.
func writeProfileFiles(t *testing.T, config, keys string) {
	t.Helper()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config")
	keysPath := filepath.Join(dir, "keys")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keysPath, []byte(keys), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", configPath)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", keysPath)
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
}

// AWS_PROFILE alone is a credential `manvi providers` reports as ready, so the
// signer must turn it into keys. Before the fix every request failed with
// "missing AWS credentials" although the profile held usable keys.
func TestAuthorizeRequestResolvesAWSProfileStaticKeys(t *testing.T) {
	writeProfileFiles(t,
		"[profile work]\nregion = us-east-2\n",
		"[work]\naws_access_key_id = AKIAPROFILEKEY01\naws_secret_access_key = profile-secret-key-0123\n")
	t.Setenv("AWS_PROFILE", "work")

	var gotAuth string
	srv := bedrockSuccessServer(t, func(r *http.Request) { gotAuth = r.Header.Get("Authorization") })
	defer srv.Close()

	adapter := New(Config{
		Region:     "us-east-2",
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) },
	}, nil)
	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:    DefaultModel,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream with AWS_PROFILE only: %v", err)
	}
	drainStream(t, stream)
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKIAPROFILEKEY01/20261220/us-east-2/bedrock/aws4_request,") {
		t.Fatalf("Authorization = %q, want SigV4 with the profile's key", gotAuth)
	}
}

// Keys set in the environment win over a profile, as they do for the AWS CLI
// and SDKs, so setting AWS_PROFILE beside exported keys changes nothing.
func TestEnvironmentKeysWinOverAWSProfile(t *testing.T) {
	writeProfileFiles(t, "", "[work]\naws_access_key_id = AKIAPROFILEKEY01\naws_secret_access_key = profile-secret-key-0123\n")
	t.Setenv("AWS_PROFILE", "work")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAENVKEY000001")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret-key-0123")

	var gotAuth string
	srv := bedrockSuccessServer(t, func(r *http.Request) { gotAuth = r.Header.Get("Authorization") })
	defer srv.Close()
	adapter := New(Config{Region: "us-east-1", Endpoint: srv.URL, HTTPClient: srv.Client()}, nil)
	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:    DefaultModel,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	drainStream(t, stream)
	if !strings.Contains(gotAuth, "Credential=AKIAENVKEY000001/") {
		t.Fatalf("Authorization = %q, want the environment's key", gotAuth)
	}
}

// A profile that names nothing usable fails before any request is sent, and
// the error names the profile rather than claiming no credential was set.
func TestUnusableAWSProfileFailsBeforeSending(t *testing.T) {
	writeProfileFiles(t, "[profile empty]\nregion = us-east-1\n", "")
	t.Setenv("AWS_PROFILE", "empty")

	sent := false
	srv := bedrockSuccessServer(t, func(*http.Request) { sent = true })
	defer srv.Close()
	adapter := New(Config{Region: "us-east-1", Endpoint: srv.URL, HTTPClient: srv.Client()}, nil)
	_, err := adapter.Stream(context.Background(), llm.Request{
		Model:    DefaultModel,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err == nil || !strings.Contains(err.Error(), `"empty"`) {
		t.Fatalf("err = %v, want one naming the profile", err)
	}
	if sent {
		t.Fatal("a request was sent without credentials")
	}
}
