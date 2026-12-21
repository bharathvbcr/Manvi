package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock/awsprofile"
)

// setAWSProfileEnv points AWS_PROFILE at profile over the given files, with no
// other AWS credential in the environment.
func setAWSProfileEnv(t *testing.T, profile, config, keys string) {
	t.Helper()
	dir := t.TempDir()
	configPath, keysPath := filepath.Join(dir, "config"), filepath.Join(dir, "keys")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keysPath, []byte(keys), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", configPath)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", keysPath)
	t.Setenv("AWS_PROFILE", profile)
	for _, v := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK"} {
		t.Setenv(v, "")
	}
}

// bedrockRow sets the profile up as setAWSProfileEnv does and returns the
// bedrock row of `manvi providers`.
func bedrockRow(t *testing.T, profile, config, keys string) providerRow {
	t.Helper()
	setAWSProfileEnv(t, profile, config, keys)
	for _, row := range providerRows(t.Context(), pinnedTo(t, "http://127.0.0.1:1/v1")) {
		if row.name == bedrock.Name {
			return row
		}
	}
	t.Fatal("no bedrock row")
	return providerRow{}
}

// Before the fix, `manvi providers` reported Bedrock ready on AWS_PROFILE
// alone, while the signer could not use the profile and every turn failed
// with "missing AWS credentials". Ready now means the profile yields keys.
func TestProvidersBedrockProfileReadinessIsTheProfiles(t *testing.T) {
	t.Run("unusable profile is unavailable", func(t *testing.T) {
		row := bedrockRow(t, "nokeys", "[profile nokeys]\nregion = us-east-2\n", "")
		if row.state != stateUnavailable {
			t.Fatalf("state = %q, want %q for a profile with no keys (facts %v)", row.state, stateUnavailable, row.facts)
		}
		if !strings.Contains(strings.Join(row.facts, " "), `"nokeys"`) {
			t.Fatalf("facts %v do not name the profile", row.facts)
		}
	})
	t.Run("assume-role profile is refused by name", func(t *testing.T) {
		row := bedrockRow(t, "chain", "[profile chain]\nrole_arn = arn:aws:iam::1:role/x\nsource_profile = base\n", "")
		if row.state != stateUnavailable || !strings.Contains(strings.Join(row.facts, " "), "role_arn") {
			t.Fatalf("row = %+v, want unavailable naming role_arn", row)
		}
	})
	t.Run("static keys are ready", func(t *testing.T) {
		row := bedrockRow(t, "keys", "", "[keys]\naws_access_key_id = AKIAREADYKEY01\naws_secret_access_key = ready-secret-value\n")
		if row.state != stateReady {
			t.Fatalf("state = %q, want %q (facts %v)", row.state, stateReady, row.facts)
		}
		joined := strings.Join(row.facts, " ")
		if !strings.Contains(joined, "static keys") || strings.Contains(joined, "ready-secret-value") || strings.Contains(joined, "AKIAREADYKEY01") {
			t.Fatalf("facts %v: want the kind reported and no key material", row.facts)
		}
	})
}

// doctor said "credential from AWS_PROFILE" for a profile that yields no keys,
// the same claim `manvi providers` made; it now says whether the profile works.
func TestDoctorSaysWhetherTheBedrockProfileYieldsKeys(t *testing.T) {
	setAWSProfileEnv(t, "doctor-nokeys", "[profile doctor-nokeys]\nregion = us-east-2\n", "")
	var out bytes.Buffer
	if err := doctor(t.Context(), &out, pinnedTo(t, "http://127.0.0.1:1/v1")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `UNUSABLE: AWS profile "doctor-nokeys"`) {
		t.Fatalf("doctor did not report the unusable profile:\n%s", out.String())
	}
}

// The run's scrubber is built before the first request is signed, so profile
// keys do not exist yet when it is armed. They must still be redacted, with
// no re-arming in between (acp.go cleans a provider error that way).
func TestArmedScrubberRedactsProfileKeysIssuedAfterIt(t *testing.T) {
	setAWSProfileEnv(t, "late-keys", "", "[late-keys]\naws_access_key_id = AKIALATEARMED001\naws_secret_access_key = late-armed-secret-value\naws_session_token = late-armed-session-token\n")
	s := newArmedScrubber(nil)
	if _, err := awsprofile.FromEnv().Keys(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := s.Clean("provider said: AKIALATEARMED001 late-armed-secret-value late-armed-session-token")
	for _, v := range []string{"AKIALATEARMED001", "late-armed-secret-value", "late-armed-session-token"} {
		if strings.Contains(out, v) {
			t.Errorf("%s reached output past the armed scrubber: %q", v, out)
		}
	}
}
