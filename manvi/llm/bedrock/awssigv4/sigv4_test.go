package awssigv4

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestCanonicalURISingleVsDoubleEncoding(t *testing.T) {
	// Bedrock ARN path segment contains ':' and '/' escaped as %3A and %2F.
	arn := "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/abc123"
	u, err := url.Parse("https://bedrock.us-east-1.amazonaws.com/model-invocation-job/" + url.PathEscape(arn))
	if err != nil {
		t.Fatal(err)
	}
	gotBedrock := CanonicalURI(u, "bedrock")
	if !strings.Contains(gotBedrock, "%253A") || !strings.Contains(gotBedrock, "%252F") {
		t.Fatalf("bedrock canonical URI = %q, want double-encoded %%253A and %%252F", gotBedrock)
	}

	// S3 key with space escaped as %20 must remain single-encoded.
	s3u, err := url.Parse("https://s3.us-east-1.amazonaws.com/my-bucket/batches/job%201/input.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	gotS3 := CanonicalURI(s3u, "s3")
	if gotS3 != "/my-bucket/batches/job%201/input.jsonl" {
		t.Fatalf("s3 canonical URI = %q, want single-encoded /my-bucket/batches/job%%201/input.jsonl", gotS3)
	}
	if strings.Contains(gotS3, "%2520") {
		t.Fatalf("s3 canonical URI was double-encoded: %q", gotS3)
	}
}

func TestCanonicalQueryStringSortingAndEncoding(t *testing.T) {
	got := CanonicalQueryString("prefix=batches/job+1/&list-type=2")
	want := "list-type=2&prefix=batches%2Fjob%201%2F"
	if got != want {
		t.Fatalf("CanonicalQueryString = %q, want %q", got, want)
	}
}

func TestSignProducesDifferentSignaturesForS3AndBedrock(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	creds := Credentials{
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		SessionToken:    "tok-123",
	}
	u := "https://example.amazonaws.com/bucket/a%20b"
	reqS3, err := http.NewRequest(http.MethodPut, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	Sign(reqS3, []byte("hello"), creds, "us-east-1", "s3", now)

	reqBedrock, err := http.NewRequest(http.MethodPut, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	Sign(reqBedrock, []byte("hello"), creds, "us-east-1", "bedrock", now)

	authS3 := reqS3.Header.Get("Authorization")
	authBedrock := reqBedrock.Header.Get("Authorization")
	if !strings.Contains(authS3, "/20261212/us-east-1/s3/aws4_request,") {
		t.Fatalf("unexpected S3 Authorization header: %q", authS3)
	}
	if !strings.Contains(authBedrock, "/20261212/us-east-1/bedrock/aws4_request,") {
		t.Fatalf("unexpected Bedrock Authorization header: %q", authBedrock)
	}
	if reqS3.Header.Get("X-Amz-Security-Token") != "tok-123" {
		t.Fatalf("missing X-Amz-Security-Token header")
	}
	if authS3 == authBedrock {
		t.Fatal("expected distinct S3 and Bedrock signatures")
	}
}
