package credentials

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFDSourceAcceptsBedrockSTSBundle(t *testing.T) {
	bundle := `{"access_key_id":"ASIATEST","secret_access_key":"secret-key-12345","session_token":"token-xyz","region":"us-east-1","remaining_nano_usd":20000000000,"lease_id":"lease-42"}`
	payload, err := json.Marshal(map[string]string{
		BedrockSTSBundleEnv: bundle,
	})
	if err != nil {
		t.Fatal(err)
	}

	secrets, err := parseFDPayload(payload)
	if err != nil {
		t.Fatalf("parseFDPayload: %v", err)
	}
	sec, ok := secrets["bedrock"]
	if !ok {
		t.Fatalf("expected bedrock secret in %v", secrets)
	}
	val, err := sec.Reveal()
	if err != nil {
		t.Fatalf("Reveal: %v", err)
	}
	if val != bundle {
		t.Fatalf("revealed bundle mismatch: got %q, want %q", val, bundle)
	}
	if sec.Source() != "credential fd" {
		t.Fatalf("source = %q, want credential fd", sec.Source())
	}
}

func TestDefaultRequirementsIncludeBedrockAndAWSVarsInProviderEnv(t *testing.T) {
	withheld := "," + strings.Join(ProviderEnv(), ",") + ","
	for _, name := range []string{
		BedrockSTSBundleEnv,
		"AWS_ACCESS_KEY_ID",
		"AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN",
		"AWS_REGION",
		"AWS_PROFILE",
	} {
		if !strings.Contains(withheld, ","+name+",") {
			t.Errorf("ProviderEnv missing %s", name)
		}
	}
}
