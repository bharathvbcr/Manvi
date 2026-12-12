package bedrock

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// ServiceName is the AWS Signature Version 4 service identifier for Amazon Bedrock Runtime.
	ServiceName = "bedrock"
	// sigV4Algorithm is the AWS SigV4 algorithm identifier.
	sigV4Algorithm = "AWS4-HMAC-SHA256"
)

// awsCredentials holds the resolved AWS credentials used to sign a Bedrock Runtime request.
type awsCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// resolveAWSCredentials loads AWS credentials from the standard environment variables,
// falling back to ~/.aws/credentials (or AWS_SHARED_CREDENTIALS_FILE) for the active profile.
func resolveAWSCredentials(getenv func(string) string) (awsCredentials, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	ak := strings.TrimSpace(getenv("AWS_ACCESS_KEY_ID"))
	sk := strings.TrimSpace(getenv("AWS_SECRET_ACCESS_KEY"))
	st := strings.TrimSpace(getenv("AWS_SESSION_TOKEN"))
	if ak != "" && sk != "" {
		return awsCredentials{
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			SessionToken:    st,
		}, nil
	}

	profile := strings.TrimSpace(getenv("AWS_PROFILE"))
	if profile == "" {
		profile = strings.TrimSpace(getenv("AWS_DEFAULT_PROFILE"))
	}
	if profile == "" {
		profile = "default"
	}

	credFile := strings.TrimSpace(getenv("AWS_SHARED_CREDENTIALS_FILE"))
	if credFile == "" {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			credFile = filepath.Join(home, ".aws", "credentials")
		}
	}
	if credFile != "" {
		if creds, ok, err := readSharedCredentials(credFile, profile); err == nil && ok {
			return creds, nil
		}
	}

	return awsCredentials{}, errors.New("bedrock: no AWS credentials found; set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, configure ~/.aws/credentials, or set AWS_BEARER_TOKEN_BEDROCK")
}

// readSharedCredentials parses an INI-style AWS credentials file for profile.
func readSharedCredentials(path, profile string) (awsCredentials, bool, error) {
	f, err := os.Open(filepath.Clean(path)) // #nosec G304 -- operator's own ~/.aws/credentials or AWS_SHARED_CREDENTIALS_FILE
	if err != nil {
		return awsCredentials{}, false, err
	}
	defer func() { _ = f.Close() }()

	var creds awsCredentials
	inSection := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.TrimSpace(line[1 : len(line)-1])
			inSection = section == profile
			continue
		}
		if !inSection {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "aws_access_key_id":
			creds.AccessKeyID = v
		case "aws_secret_access_key":
			creds.SecretAccessKey = v
		case "aws_session_token":
			creds.SessionToken = v
		}
	}
	if err := scanner.Err(); err != nil {
		return awsCredentials{}, false, err
	}
	if creds.AccessKeyID != "" && creds.SecretAccessKey != "" {
		return creds, true, nil
	}
	return awsCredentials{}, false, nil
}

// signRequest applies AWS Signature Version 4 headers to req.
func signRequest(req *http.Request, payload []byte, region, service string, creds awsCredentials, now time.Time) {
	now = now.UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	payloadHash := sha256Hex(payload)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	}

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}

	// Build canonical headers (lowercase, sorted).
	headerMap := map[string]string{
		"host":                 strings.TrimSpace(host),
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if ct := strings.TrimSpace(req.Header.Get("Content-Type")); ct != "" {
		headerMap["content-type"] = ct
	}
	if creds.SessionToken != "" {
		headerMap["x-amz-security-token"] = creds.SessionToken
	}

	keys := make([]string, 0, len(headerMap))
	for k := range headerMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var canonHeaders strings.Builder
	for _, k := range keys {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(headerMap[k])
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(keys, ";")

	canonicalURI := canonicalizeURI(req.URL)
	canonicalQuery := canonicalizeQuery(req.URL.Query())

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	stringToSign := strings.Join([]string{
		sigV4Algorithm,
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	signingKey := deriveSigningKey(creds.SecretAccessKey, dateStamp, region, service)
	signature := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))

	authHeader := fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		sigV4Algorithm, creds.AccessKeyID, credentialScope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
}

func canonicalizeURI(u *url.URL) string {
	raw := u.EscapedPath()
	if raw == "" {
		return "/"
	}
	// AWS SigV4 requires double-encoding path segments for non-S3 services like Bedrock.
	parts := strings.Split(raw, "/")
	for i, part := range parts {
		parts[i] = awsPercentEncode(part)
	}
	return strings.Join(parts, "/")
}

func canonicalizeQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	type kv struct{ k, v string }
	var pairs []kv
	for k, vals := range q {
		ek := awsPercentEncode(k)
		for _, v := range vals {
			pairs = append(pairs, kv{ek, awsPercentEncode(v)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k == pairs[j].k {
			return pairs[i].v < pairs[j].v
		}
		return pairs[i].k < pairs[j].k
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

func awsPercentEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func deriveSigningKey(secretKey, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	return hmacSHA256(kService, "aws4_request")
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
