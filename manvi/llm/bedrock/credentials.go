package bedrock

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// Credentials holds the AWS signing material and optional broker lease metadata
// for a Bedrock request.
type Credentials struct {
	AccessKeyID      string    `json:"access_key_id"`
	SecretAccessKey  string    `json:"secret_access_key"`
	SessionToken     string    `json:"session_token,omitempty"`
	Region           string    `json:"region"`
	Endpoint         string    `json:"endpoint,omitempty"`
	ExpiresAt        time.Time `json:"expires_at,omitempty"`
	RemainingNanoUSD int64     `json:"remaining_nano_usd,omitempty"`
	LeaseID          string    `json:"lease_id,omitempty"`
	AllowedModels    []string  `json:"allowed_models,omitempty"`
}

// IsBrokered reports whether these credentials came from an STS token broker
// lease carrying a lease identifier or broker-reported balance.
func (c Credentials) IsBrokered() bool {
	return c.LeaseID != "" || c.RemainingNanoUSD > 0
}

// ParseBundle decodes a JSON-encoded Bedrock STS credential bundle as delivered
// over MANVI_CREDENTIAL_FD (or MANVI_BEDROCK_STS_BUNDLE).
func ParseBundle(raw string) (Credentials, error) {
	return parseBundleAt(raw, time.Now().UTC())
}

func parseBundleAt(raw string, now time.Time) (Credentials, error) {
	var c Credentials
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &c); err != nil {
		return Credentials{}, errors.New("bedrock: credential bundle is not valid JSON")
	}
	c.AccessKeyID = strings.TrimSpace(c.AccessKeyID)
	c.SecretAccessKey = strings.TrimSpace(c.SecretAccessKey)
	c.SessionToken = strings.TrimSpace(c.SessionToken)
	c.Region = strings.TrimSpace(c.Region)
	c.Endpoint = strings.TrimSpace(c.Endpoint)
	c.LeaseID = strings.TrimSpace(c.LeaseID)

	if c.AccessKeyID == "" || c.SecretAccessKey == "" {
		return Credentials{}, errors.New("bedrock: credential bundle missing access_key_id or secret_access_key")
	}
	if c.Region == "" {
		c.Region = DefaultRegion
	}
	if !c.ExpiresAt.IsZero() && !now.Before(c.ExpiresAt) {
		return Credentials{}, fmt.Errorf("bedrock: STS credential lease expired at %s", c.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if c.RemainingNanoUSD < 0 {
		return Credentials{}, errors.New("bedrock: credential bundle has negative remaining_nano_usd")
	}
	return c, nil
}

// ResolveCredentials converts a resolved credentials.Secret into AWS Bedrock
// signing credentials. It supports:
//  1. Scoped STS credential bundle JSON (from MANVI_CREDENTIAL_FD or MANVI_BEDROCK_STS_BUNDLE)
//  2. BYOK AWS environment variables (AWS_ACCESS_KEY_ID + AWS_SECRET_ACCESS_KEY)
//  3. BYOK AWS shared profile (AWS_PROFILE / AWS_DEFAULT_PROFILE)
func ResolveCredentials(secret credentials.Secret) (Credentials, error) {
	return resolveCredentialsWith(secret, os.LookupEnv, time.Now().UTC())
}

func resolveCredentialsWith(secret credentials.Secret, lookupEnv func(string) (string, bool), now time.Time) (Credentials, error) {
	val, err := secret.Reveal()
	if err != nil {
		return Credentials{}, fmt.Errorf("bedrock: revealing credential: %w", err)
	}
	val = strings.TrimSpace(val)
	source := secret.Source()

	// 1. Scoped STS bundle from credential fd or MANVI_BEDROCK_STS_BUNDLE.
	if source == "credential fd" || source == credentials.BedrockSTSBundleEnv || strings.HasPrefix(val, "{") {
		return parseBundleAt(val, now)
	}

	// 2. BYOK AWS static/session env vars.
	if source == "AWS_ACCESS_KEY_ID" {
		secretKey, ok := lookupEnv("AWS_SECRET_ACCESS_KEY")
		secretKey = strings.TrimSpace(secretKey)
		if !ok || secretKey == "" {
			return Credentials{}, errors.New("bedrock: AWS_ACCESS_KEY_ID is set without AWS_SECRET_ACCESS_KEY")
		}
		sessionToken, _ := lookupEnv("AWS_SESSION_TOKEN")
		region := resolveRegionEnv(lookupEnv)
		return Credentials{
			AccessKeyID:     val,
			SecretAccessKey: secretKey,
			SessionToken:    strings.TrimSpace(sessionToken),
			Region:          region,
		}, nil
	}

	// 3. BYOK AWS shared credentials/config profile.
	if source == "AWS_PROFILE" || source == "AWS_DEFAULT_PROFILE" {
		return loadAWSProfile(val, lookupEnv)
	}

	return Credentials{}, fmt.Errorf("bedrock: unsupported credential source %q", source)
}

func resolveRegionEnv(lookupEnv func(string) (string, bool)) string {
	for _, key := range []string{"AWS_REGION", "AWS_DEFAULT_REGION"} {
		if v, ok := lookupEnv(key); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return DefaultRegion
}

func loadAWSProfile(profile string, lookupEnv func(string) (string, bool)) (Credentials, error) {
	credsPath := ""
	if p, ok := lookupEnv("AWS_SHARED_CREDENTIALS_FILE"); ok && strings.TrimSpace(p) != "" {
		credsPath = strings.TrimSpace(p)
	} else if home, err := os.UserHomeDir(); err == nil {
		credsPath = filepath.Join(home, ".aws", "credentials")
	}

	configPath := ""
	if p, ok := lookupEnv("AWS_CONFIG_FILE"); ok && strings.TrimSpace(p) != "" {
		configPath = strings.TrimSpace(p)
	} else if home, err := os.UserHomeDir(); err == nil {
		configPath = filepath.Join(home, ".aws", "config")
	}

	credsSection, err := readINISection(credsPath, profile)
	if err != nil {
		return Credentials{}, fmt.Errorf("bedrock: loading AWS profile %q: %w", profile, err)
	}

	accessKey := strings.TrimSpace(credsSection["aws_access_key_id"])
	secretKey := strings.TrimSpace(credsSection["aws_secret_access_key"])
	sessionToken := strings.TrimSpace(credsSection["aws_session_token"])
	if accessKey == "" || secretKey == "" {
		return Credentials{}, fmt.Errorf("bedrock: AWS profile %q missing aws_access_key_id or aws_secret_access_key", profile)
	}

	region := strings.TrimSpace(credsSection["region"])
	if region == "" && configPath != "" {
		sectionName := "profile " + profile
		if profile == "default" {
			sectionName = "default"
		}
		if cfgSection, err := readINISection(configPath, sectionName); err == nil {
			region = strings.TrimSpace(cfgSection["region"])
		}
	}
	if region == "" {
		region = resolveRegionEnv(lookupEnv)
	}

	return Credentials{
		AccessKeyID:     accessKey,
		SecretAccessKey: secretKey,
		SessionToken:    sessionToken,
		Region:          region,
	}, nil
}

func readINISection(path, targetSection string) (map[string]string, error) {
	if path == "" {
		return nil, errors.New("credentials file path is empty")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	out := map[string]string{}
	inSection := false
	found := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			name := strings.TrimSpace(line[1 : len(line)-1])
			inSection = (name == targetSection)
			if inSection {
				found = true
			}
			continue
		}
		if !inSection {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("profile section [%s] not found", targetSection)
	}
	return out, nil
}
