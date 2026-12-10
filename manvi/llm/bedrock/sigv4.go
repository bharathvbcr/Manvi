package bedrock

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	sigV4Algorithm   = "AWS4-HMAC-SHA256"
	sigV4Service     = "bedrock"
	amzDateFormat    = "20060102T150405Z"
	shortDateFormat  = "20060102"
	headerAmzDate    = "X-Amz-Date"
	headerAmzSHA256  = "X-Amz-Content-Sha256"
	headerAmzToken   = "X-Amz-Security-Token"
	headerAuth       = "Authorization"
)

// SignRequest signs an HTTP request in place using AWS Signature Version 4.
// It sets X-Amz-Date, X-Amz-Content-Sha256, optional X-Amz-Security-Token, and
// Authorization headers.
func SignRequest(req *http.Request, payload []byte, creds Credentials, service string, now time.Time) error {
	if req == nil || req.URL == nil {
		return errors.New("sigv4: request and URL are required")
	}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return errors.New("sigv4: access key id and secret access key are required")
	}
	region := strings.TrimSpace(creds.Region)
	if region == "" {
		return errors.New("sigv4: region is required")
	}
	if service == "" {
		service = sigV4Service
	}

	now = now.UTC()
	amzDate := now.Format(amzDateFormat)
	dateStamp := now.Format(shortDateFormat)

	payloadHash := sha256Hex(payload)

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}

	req.Header.Set(headerAmzDate, amzDate)
	req.Header.Set(headerAmzSHA256, payloadHash)
	if creds.SessionToken != "" {
		req.Header.Set(headerAmzToken, creds.SessionToken)
	} else {
		req.Header.Del(headerAmzToken)
	}
	// Remove any previous Authorization header before re-signing on retry.
	req.Header.Del(headerAuth)

	canonicalHeaders, signedHeaders := buildCanonicalHeaders(host, req.Header)
	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI(req.URL),
		canonicalQueryString(req.URL.Query()),
		canonicalHeaders,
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
	signature := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))

	authHeader := fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		sigV4Algorithm, creds.AccessKeyID, credentialScope, signedHeaders, signature)
	req.Header.Set(headerAuth, authHeader)
	return nil
}

// canonicalURI encodes the request path according to AWS SigV4 rules for
// non-S3 services (each path segment is URI-encoded once more on top of the
// wire EscapedPath, so e.g. a colon in a Bedrock model ID becomes %253A).
func canonicalURI(u *url.URL) string {
	escaped := u.EscapedPath()
	if escaped == "" {
		return "/"
	}
	segments := strings.Split(escaped, "/")
	for i, seg := range segments {
		segments[i] = awsURIEncode(seg, false)
	}
	return strings.Join(segments, "/")
}

func canonicalQueryString(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		ek := awsURIEncode(k, true)
		for _, v := range vals {
			parts = append(parts, ek+"="+awsURIEncode(v, true))
		}
	}
	return strings.Join(parts, "&")
}

func buildCanonicalHeaders(host string, h http.Header) (canonical string, signed string) {
	collected := map[string][]string{
		"host": {strings.TrimSpace(host)},
	}
	for k, vals := range h {
		lk := strings.ToLower(k)
		if lk == "authorization" {
			continue
		}
		if lk == "host" || lk == "content-type" || strings.HasPrefix(lk, "x-amz-") {
			for _, v := range vals {
				collected[lk] = append(collected[lk], collapseWhitespace(v))
			}
		}
	}

	keys := make([]string, 0, len(collected))
	for k := range collected {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(':')
		b.WriteString(strings.Join(collected[k], ","))
		b.WriteByte('\n')
	}
	return b.String(), strings.Join(keys, ";")
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func awsURIEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' || (!encodeSlash && c == '/') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func deriveSigningKey(secretKey, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte("aws4_request"))
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
