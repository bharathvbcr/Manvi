package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm/labs"
)

func TestLabsProviderRegisteredAndChildEnvScrubsToken(t *testing.T) {
	if !knownProvider(labs.Name) {
		t.Fatal("labs must be a known provider")
	}
	if got := probeModel(labs.Name); got == "" {
		t.Fatal("probeModel(labs) must return a default Bedrock model")
	}
	if !slices.Contains(childenv.Withheld(), credentials.LabsTokenEnv) {
		t.Fatalf("childenv.Withheld() = %v, missing %s", childenv.Withheld(), credentials.LabsTokenEnv)
	}
	cleaned := childenv.WithoutProviderCredentials([]string{
		"PATH=/usr/bin",
		credentials.LabsTokenEnv + "=secret-labs-token-1234",
		"HOME=/tmp",
	})
	for _, entry := range cleaned {
		if strings.HasPrefix(entry, credentials.LabsTokenEnv+"=") {
			t.Fatalf("MANVI_LABS_TOKEN was not scrubbed from child env: %v", cleaned)
		}
	}
}

func TestProbeLabsReportsNanoUSDUsageAndServerBalance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != labs.MessagesPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get(labs.HeaderSessionID) == "" || r.Header.Get(labs.HeaderNonce) == "" || r.Header.Get(labs.HeaderSignature) == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set(labs.HeaderRemainingNanoUSD, "19999000000")
		w.Header().Set(labs.HeaderSpentNanoUSD, "1000000")
		w.Header().Set(labs.HeaderCapNanoUSD, "20000000000")
		w.WriteHeader(http.StatusOK)
		events := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":50}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"manvi_probe_echo\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"word\\\":\\\"ok\\\"}\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":20}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, e := range events {
			_, _ = io.WriteString(w, e)
		}
	}))
	defer srv.Close()

	t.Setenv(credentials.LabsTokenEnv, "labs-probe-token-abcdef1234")
	t.Setenv(labs.EnvGatewayURL, srv.URL)
	t.Setenv(labs.EnvSessionID, "sess-probe-1")

	reg := pinnedTo(t, "http://127.0.0.1:1/v1")
	var out bytes.Buffer
	if err := probe(context.Background(), &out, reg, []string{labs.Name}); err != nil {
		t.Fatalf("probe labs failed: %v\noutput:\n%s", err, out.String())
	}
	text := out.String()
	for _, want := range []string{"nano-USD", "labs balance", "server-authoritative, read-only", "manvi_probe_echo"} {
		if !strings.Contains(text, want) {
			t.Errorf("probe labs output missing %q:\n%s", want, text)
		}
	}
}

func TestBudgetLabsDisplaysReadOnlyServerBalance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != labs.BalancePath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(labs.HeaderRemainingNanoUSD, "18500000000")
		w.Header().Set(labs.HeaderSpentNanoUSD, "1500000000")
		w.Header().Set(labs.HeaderCapNanoUSD, "20000000000")
		_, _ = io.WriteString(w, `{"remaining_nano_usd":18500000000,"spent_nano_usd":1500000000,"cap_nano_usd":20000000000,"read_only":true}`)
	}))
	defer srv.Close()

	t.Setenv(credentials.LabsTokenEnv, "labs-budget-token-abcdef1234")
	t.Setenv(labs.EnvGatewayURL, srv.URL)
	t.Setenv(labs.EnvSessionID, "sess-budget-1")

	var out bytes.Buffer
	if err := budgetCommand(context.Background(), &out, []string{"labs"}); err != nil {
		t.Fatalf("budget labs failed: %v", err)
	}
	text := out.String()
	for _, want := range []string{"server-authoritative, read-only", "18500000000 nano-USD", "20000000000 nano-USD"} {
		if !strings.Contains(text, want) {
			t.Errorf("budget labs output missing %q:\n%s", want, text)
		}
	}
}
