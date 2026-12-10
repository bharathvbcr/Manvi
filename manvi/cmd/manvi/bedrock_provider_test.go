package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func TestBedrockRegisteredInProviderNamesAndProbeModel(t *testing.T) {
	if !slices.Contains(providerNames(), bedrock.Name) {
		t.Fatalf("providerNames() = %v, missing %q", providerNames(), bedrock.Name)
	}
	if !knownProvider(bedrock.Name) {
		t.Fatal("knownProvider(bedrock) = false")
	}
	if got := probeModel(bedrock.Name); got != bedrock.DefaultProbeModel {
		t.Fatalf("probeModel(bedrock) = %q, want %q", got, bedrock.DefaultProbeModel)
	}
}

func TestBuildProviderBedrockEnforcesLeaseCapForBrokeredSTS(t *testing.T) {
	bundle, _ := json.Marshal(bedrock.Credentials{
		AccessKeyID:      "ASIATESTKEY123456789",
		SecretAccessKey:  "test-secret-access-key-0123456789",
		SessionToken:     "test-sts-session-token",
		Region:           "us-east-1",
		ExpiresAt:        time.Now().UTC().Add(15 * time.Minute),
		RemainingNanoUSD: 12_000_000_000,
		LeaseID:          "lease-abc",
	})
	t.Setenv(credentials.BedrockSTSBundleEnv, string(bundle))

	p, err := buildProvider(context.Background(), bedrock.Name, registry(t), credentials.NewResolver(), io.Discard, "")
	if err != nil {
		t.Fatalf("buildProvider(bedrock): %v", err)
	}
	bp, ok := p.(*budget.Provider)
	if !ok {
		t.Fatalf("expected *budget.Provider for brokered STS lease, got %T", p)
	}
	if bp.LeaseCap == nil || bp.LeaseCap.Limit() != 12_000_000_000 {
		t.Fatalf("unexpected LeaseCap: %+v", bp.LeaseCap)
	}
}

func TestProbeBedrockStreamsResponseAndRecordsUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			http.Error(w, "missing sigv4", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
		writeEv := func(evType, body string) {
			_, _ = w.Write(bedrock.EncodeEventFrame(map[string]string{
				":message-type": "event",
				":event-type":   evType,
			}, []byte(body)))
		}
		writeEv("messageStart", `{"role":"assistant"}`)
		writeEv("contentBlockStart", `{"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"toolu_probe","name":"manvi_probe_echo"}}}`)
		writeEv("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"toolUse":{"input":"{\"word\":\"ok\"}"}}}`)
		writeEv("contentBlockStop", `{"contentBlockIndex":0}`)
		writeEv("messageStop", `{"stopReason":"tool_use"}`)
		writeEv("metadata", `{"usage":{"inputTokens":64,"outputTokens":16}}`)
	}))
	defer srv.Close()

	bundle, _ := json.Marshal(bedrock.Credentials{
		AccessKeyID:      "ASIATESTKEY123456789",
		SecretAccessKey:  "test-secret-access-key-0123456789",
		SessionToken:     "test-sts-session-token",
		Region:           "us-east-1",
		Endpoint:         srv.URL,
		ExpiresAt:        time.Now().UTC().Add(15 * time.Minute),
		RemainingNanoUSD: 20_000_000_000,
		LeaseID:          "lease-probe",
	})
	t.Setenv(credentials.BedrockSTSBundleEnv, string(bundle))

	var out bytes.Buffer
	if err := probe(context.Background(), &out, registry(t), []string{bedrock.Name}); err != nil {
		t.Fatalf("probe bedrock failed: %v\noutput:\n%s", err, out.String())
	}
	got := out.String()
	if !strings.Contains(got, "probing bedrock/") || !strings.Contains(got, "manvi_probe_echo") {
		t.Fatalf("unexpected probe output:\n%s", got)
	}
}
