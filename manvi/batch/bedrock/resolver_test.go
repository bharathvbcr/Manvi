package bedrock

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	llmbedrock "github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
)

func TestBatchClientSignsViaResolverSigV4WithSessionToken(t *testing.T) {
	var s3Auth, s3Token string
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s3Auth = r.Header.Get("Authorization")
		s3Token = r.Header.Get("X-Amz-Security-Token")
		w.WriteHeader(http.StatusOK)
	}))
	defer s3Srv.Close()

	var brAuth, brToken string
	brSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		brAuth = r.Header.Get("Authorization")
		brToken = r.Header.Get("X-Amz-Security-Token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jobArn":"arn:aws:bedrock:us-west-2:123456789012:model-invocation-job/abc"}`))
	}))
	defer brSrv.Close()

	r := credentials.NewResolver()
	r.SetBundle(llmbedrock.Name, map[string]credentials.Secret{
		"AWS_ACCESS_KEY_ID":     credentials.NewSecret("ASIABATCHRESOLVER01", "in-process"),
		"AWS_SECRET_ACCESS_KEY": credentials.NewSecret("batch-resolver-secret-key", "in-process"),
		"AWS_SESSION_TOKEN":     credentials.NewSecret("batch-resolver-session-token", "in-process"),
	})

	client := newAWSClient(Config{
		Region:          "us-west-2",
		BedrockEndpoint: brSrv.URL,
		S3Endpoint:      s3Srv.URL,
		Resolver:        r,
		HTTPClient:      s3Srv.Client(),
		Now:             func() time.Time { return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) },
	})

	if err := client.PutObject(context.Background(), "my-bucket", "in/input.jsonl", []byte("{}\n")); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if !strings.HasPrefix(s3Auth, "AWS4-HMAC-SHA256 Credential=ASIABATCHRESOLVER01/20261216/us-west-2/s3/aws4_request,") {
		t.Fatalf("unexpected S3 Authorization: %q", s3Auth)
	}
	if s3Token != "batch-resolver-session-token" {
		t.Fatalf("S3 X-Amz-Security-Token = %q, want %q", s3Token, "batch-resolver-session-token")
	}

	arn, err := client.CreateModelInvocationJob(context.Background(), createJobRequest{
		JobName: "test-job",
		RoleARN: "arn:aws:iam::123456789012:role/test",
		ModelID: llmbedrock.DefaultModel,
	})
	if err != nil {
		t.Fatalf("CreateModelInvocationJob: %v", err)
	}
	if arn == "" {
		t.Fatal("expected non-empty job ARN")
	}
	if !strings.HasPrefix(brAuth, "AWS4-HMAC-SHA256 Credential=ASIABATCHRESOLVER01/20261216/us-west-2/bedrock/aws4_request,") {
		t.Fatalf("unexpected Bedrock Authorization: %q", brAuth)
	}
	if brToken != "batch-resolver-session-token" {
		t.Fatalf("Bedrock X-Amz-Security-Token = %q, want %q", brToken, "batch-resolver-session-token")
	}
}

// The batch client signs S3 and Bedrock calls itself, so AWS_PROFILE has to
// reach it as it reaches the streaming adapter; before the fix it failed with
// "missing AWS credentials" for a profile with usable keys.
func TestBatchClientSignsWithAWSProfile(t *testing.T) {
	dir := t.TempDir()
	configPath, keysPath := filepath.Join(dir, "config"), filepath.Join(dir, "keys")
	if err := os.WriteFile(configPath, []byte("[profile batch]\nregion = us-east-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keysPath, []byte("[batch]\naws_access_key_id = AKIABATCHPROFILE1\naws_secret_access_key = batch-profile-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", configPath)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", keysPath)
	t.Setenv("AWS_PROFILE", "batch")
	for _, v := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK"} {
		t.Setenv(v, "")
	}

	var s3Auth, brAuth string
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s3Auth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer s3Srv.Close()
	brSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		brAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jobArn":"arn:aws:bedrock:us-east-2:123456789012:model-invocation-job/ghi"}`))
	}))
	defer brSrv.Close()

	client := newAWSClient(Config{
		Region:          "us-east-2",
		BedrockEndpoint: brSrv.URL,
		S3Endpoint:      s3Srv.URL,
		HTTPClient:      s3Srv.Client(),
		Now:             func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) },
	})
	if err := client.PutObject(context.Background(), "my-bucket", "in/input.jsonl", []byte("{}\n")); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if !strings.HasPrefix(s3Auth, "AWS4-HMAC-SHA256 Credential=AKIABATCHPROFILE1/20261220/us-east-2/s3/aws4_request,") {
		t.Fatalf("S3 Authorization = %q, want SigV4 with the profile's key", s3Auth)
	}
	if _, err := client.CreateModelInvocationJob(context.Background(), createJobRequest{
		JobName: "test-job",
		RoleARN: "arn:aws:iam::123456789012:role/test",
		ModelID: llmbedrock.DefaultModel,
	}); err != nil {
		t.Fatalf("CreateModelInvocationJob: %v", err)
	}
	if !strings.HasPrefix(brAuth, "AWS4-HMAC-SHA256 Credential=AKIABATCHPROFILE1/20261220/us-east-2/bedrock/aws4_request,") {
		t.Fatalf("Bedrock Authorization = %q, want SigV4 with the profile's key", brAuth)
	}
}

func TestBatchClientUsesResolverBearerTokenForBedrockAndSigV4ForS3(t *testing.T) {
	var s3Auth, brAuth string
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s3Auth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer s3Srv.Close()

	brSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		brAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jobArn":"arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/def"}`))
	}))
	defer brSrv.Close()

	r := credentials.NewResolver()
	r.SetBundle(llmbedrock.Name, map[string]credentials.Secret{
		"AWS_BEARER_TOKEN_BEDROCK": credentials.NewSecret("batch-bedrock-bearer-tok", "in-process"),
		"AWS_ACCESS_KEY_ID":        credentials.NewSecret("AKIABATCHS3KEY01", "in-process"),
		"AWS_SECRET_ACCESS_KEY":    credentials.NewSecret("batch-s3-secret-key", "in-process"),
	})

	client := newAWSClient(Config{
		Region:          "us-east-1",
		BedrockEndpoint: brSrv.URL,
		S3Endpoint:      s3Srv.URL,
		Resolver:        r,
		HTTPClient:      s3Srv.Client(),
		Now:             func() time.Time { return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) },
	})

	if err := client.PutObject(context.Background(), "my-bucket", "in/input.jsonl", []byte("{}\n")); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if !strings.HasPrefix(s3Auth, "AWS4-HMAC-SHA256 Credential=AKIABATCHS3KEY01/20261216/us-east-1/s3/aws4_request,") {
		t.Fatalf("S3 should sign with SigV4, got %q", s3Auth)
	}

	if _, err := client.CreateModelInvocationJob(context.Background(), createJobRequest{
		JobName: "test-job",
		RoleARN: "arn:aws:iam::123456789012:role/test",
		ModelID: llmbedrock.DefaultModel,
	}); err != nil {
		t.Fatalf("CreateModelInvocationJob: %v", err)
	}
	if brAuth != "Bearer batch-bedrock-bearer-tok" {
		t.Fatalf("Bedrock Authorization = %q, want %q", brAuth, "Bearer batch-bedrock-bearer-tok")
	}
}
