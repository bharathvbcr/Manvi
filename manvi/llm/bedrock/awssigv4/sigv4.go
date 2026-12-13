// Package awssigv4 implements pure-Go AWS Signature Version 4 request signing
// without external AWS SDK dependencies.
//
// It supports both standard AWS services (such as "bedrock"), which require
// double-encoded canonical URI paths, and Amazon S3 ("s3"), which requires
// single-encoded canonical URI paths.
package awssigv4

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Credentials holds AWS SigV4 signing credentials.
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// Sign signs req in place using AWS Signature Version 4.
//
// For service "s3", the canonical URI is single-encoded per AWS S3 SigV4 rules.
// For all other services (including "bedrock"), path segments are
// double-encoded per standard SigV4 rules.
func Sign(req *http.Request, payload []byte, creds Credentials, region, service string, now time.Time) {
	amzDate := now.UTC().Format("20060102T150405Z")
	dateStamp := now.UTC().Format("20060102")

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
	if req.Header.Get("Host") == "" {
		req.Header.Set("Host", host)
	}

	canonicalHeaders, signedHeaders := buildCanonicalHeaders(req, host)
	canonicalURI := CanonicalURI(req.URL, service)
	canonicalQuery := CanonicalQueryString(req.URL.RawQuery)

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+creds.SecretAccessKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		creds.AccessKeyID, credentialScope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
}

// CanonicalURI returns the SigV4 canonical URI for u and service.
// S3 uses single-encoded paths; non-S3 services (such as Bedrock) double-encode
// already-escaped path segments. Characters outside the RFC 3986 unreserved
// set (such as ':' in AWS ARNs and Bedrock model IDs) are percent-encoded
// before optional double-encoding.
func CanonicalURI(u *url.URL, service string) string {
	escapedPath := u.EscapedPath()
	if escapedPath == "" {
		return "/"
	}
	canonicalURI := encodePathRFC3986(escapedPath)
	if service != "s3" {
		canonicalURI = doubleEncodePath(canonicalURI)
	}
	return canonicalURI
}

func encodePathRFC3986(escapedPath string) string {
	var b strings.Builder
	b.Grow(len(escapedPath))
	for i := 0; i < len(escapedPath); i++ {
		c := escapedPath[i]
		if c == '%' && i+2 < len(escapedPath) && isHex(escapedPath[i+1]) && isHex(escapedPath[i+2]) {
			b.WriteByte('%')
			b.WriteByte(toUpperHex(escapedPath[i+1]))
			b.WriteByte(toUpperHex(escapedPath[i+2]))
			i += 2
			continue
		}
		if isUnreserved(c) || c == '/' {
			b.WriteByte(c)
			continue
		}
		const hexDigits = "0123456789ABCDEF"
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0F])
	}
	return b.String()
}

func isUnreserved(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '_' || c == '.' || c == '~'
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'A' && c <= 'F') || (c >= 'a' && c <= 'f')
}

func toUpperHex(c byte) byte {
	if c >= 'a' && c <= 'f' {
		return c - ('a' - 'A')
	}
	return c
}

// CanonicalQueryString sorts and RFC-3986 encodes rawQuery per AWS SigV4 rules.
func CanonicalQueryString(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return rawQuery
	}
	type pair struct {
		k string
		v string
	}
	var pairs []pair
	for k, vs := range values {
		ek := uriEncode(k)
		if len(vs) == 0 {
			pairs = append(pairs, pair{k: ek, v: ""})
			continue
		}
		for _, v := range vs {
			pairs = append(pairs, pair{k: ek, v: uriEncode(v)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

func uriEncode(s string) string {
	// url.QueryEscape encodes spaces as '+' and leaves '~' encoded; SigV4
	// requires RFC 3986 unreserved characters (A-Z, a-z, 0-9, '-', '_', '.', '~')
	// and '%20' for spaces.
	esc := url.QueryEscape(s)
	esc = strings.ReplaceAll(esc, "+", "%20")
	esc = strings.ReplaceAll(esc, "%7E", "~")
	return esc
}

func buildCanonicalHeaders(req *http.Request, host string) (string, string) {
	keys := make([]string, 0, len(req.Header)+1)
	vals := make(map[string]string, len(req.Header)+1)
	vals["host"] = host
	keys = append(keys, "host")
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "host" {
			continue
		}
		joined := make([]string, len(v))
		for i, item := range v {
			joined[i] = strings.Join(strings.Fields(strings.TrimSpace(item)), " ")
		}
		vals[lk] = strings.Join(joined, ",")
		keys = append(keys, lk)
	}
	sort.Strings(keys)
	var canonical strings.Builder
	for _, k := range keys {
		canonical.WriteString(k)
		canonical.WriteByte(':')
		canonical.WriteString(vals[k])
		canonical.WriteByte('\n')
	}
	return canonical.String(), strings.Join(keys, ";")
}

func doubleEncodePath(escapedPath string) string {
	// Percent signs in already-escaped path segments become %25 for SigV4.
	return strings.ReplaceAll(escapedPath, "%", "%25")
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}
