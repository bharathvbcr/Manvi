package bedrock

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	llmbedrock "github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock/awsprofile"
)

type awsClient struct {
	region          string
	bedrockEndpoint string
	s3Endpoint      string
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
	resolver        *credentials.Resolver
	profile         *awsprofile.Source
	httpClient      *http.Client
	now             func() time.Time
}

func newAWSClient(cfg Config) *awsClient {
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_REGION"))
	}
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
	}
	if region == "" {
		region = "us-east-1"
	}
	bedrockEP := strings.TrimRight(strings.TrimSpace(cfg.BedrockEndpoint), "/")
	if bedrockEP == "" {
		bedrockEP = fmt.Sprintf("https://bedrock.%s.amazonaws.com", region)
	}
	s3EP := strings.TrimRight(strings.TrimSpace(cfg.S3Endpoint), "/")
	if s3EP == "" {
		s3EP = fmt.Sprintf("https://s3.%s.amazonaws.com", region)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	now := cfg.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	resolver := cfg.Resolver
	if resolver == nil {
		resolver = credentials.NewResolver()
	}
	return &awsClient{
		region:          region,
		bedrockEndpoint: bedrockEP,
		s3Endpoint:      s3EP,
		accessKeyID:     strings.TrimSpace(cfg.AccessKeyID),
		secretAccessKey: strings.TrimSpace(cfg.SecretAccessKey),
		sessionToken:    strings.TrimSpace(cfg.SessionToken),
		resolver:        resolver,
		profile:         awsprofile.FromEnv(),
		httpClient:      hc,
		now:             now,
	}
}

func (c *awsClient) credentialsFromBundle(ctx context.Context, bundle credentials.Bundle) (accessKey, secretKey, sessionToken string, err error) {
	accessKey = c.accessKeyID
	if accessKey == "" {
		if akSec, ok := bundle.Get("AWS_ACCESS_KEY_ID"); ok {
			v, err := akSec.Reveal()
			if err != nil {
				return "", "", "", err
			}
			accessKey = v
		}
	}
	secretKey = c.secretAccessKey
	if secretKey == "" {
		if skSec, ok := bundle.Get("AWS_SECRET_ACCESS_KEY"); ok {
			v, err := skSec.Reveal()
			if err != nil {
				return "", "", "", err
			}
			secretKey = v
		}
	}
	sessionToken = c.sessionToken
	if sessionToken == "" {
		if stSec, ok := bundle.Get("AWS_SESSION_TOKEN"); ok {
			v, err := stSec.Reveal()
			if err != nil {
				return "", "", "", err
			}
			sessionToken = v
		}
	}
	// A named profile (AWS_PROFILE) last, as for the streaming adapter: keys
	// in the environment or the config win over it.
	if (accessKey == "" || secretKey == "") && c.accessKeyID == "" && c.secretAccessKey == "" && c.profile != nil {
		k, err := c.profile.Keys(ctx)
		if err != nil {
			return "", "", "", fmt.Errorf("batch/bedrock: %w", err)
		}
		accessKey, secretKey, sessionToken = k.AccessKeyID, k.SecretAccessKey, k.SessionToken
	}
	if accessKey == "" || secretKey == "" {
		return "", "", "", errors.New("batch/bedrock: missing AWS credentials (set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or AWS_PROFILE)")
	}
	return accessKey, secretKey, sessionToken, nil
}

func (c *awsClient) credentials(ctx context.Context) (accessKey, secretKey, sessionToken string, err error) {
	var bundle credentials.Bundle
	if c.accessKeyID == "" || c.secretAccessKey == "" || c.sessionToken == "" {
		bundle, err = c.resolver.ResolveBundle(llmbedrock.Name)
		if err != nil {
			return "", "", "", err
		}
	}
	return c.credentialsFromBundle(ctx, bundle)
}

func (c *awsClient) doSigned(ctx context.Context, service, method, rawURL string, payload []byte, contentType string) ([]byte, int, error) {
	var bodyReader io.Reader
	if len(payload) > 0 {
		bodyReader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if service == "bedrock" && c.accessKeyID == "" && c.secretAccessKey == "" {
		bundle, err := c.resolver.ResolveBundle(llmbedrock.Name)
		if err != nil {
			return nil, 0, err
		}
		if bearerSec, ok := bundle.Get("AWS_BEARER_TOKEN_BEDROCK"); ok {
			bearer, err := bearerSec.Reveal()
			if err != nil {
				return nil, 0, err
			}
			req.Header.Set("Authorization", "Bearer "+bearer)
		} else {
			ak, sk, st, err := c.credentialsFromBundle(ctx, bundle)
			if err != nil {
				return nil, 0, err
			}
			signSigV4(req, payload, ak, sk, st, c.region, service, c.now())
		}
	} else {
		ak, sk, st, err := c.credentials(ctx)
		if err != nil {
			return nil, 0, err
		}
		signSigV4(req, payload, ak, sk, st, c.region, service, c.now())
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return respBody, resp.StatusCode, fmt.Errorf("batch/bedrock: %s %s returned HTTP %d: %s",
			service, method, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, resp.StatusCode, nil
}

// --- S3 operations ---

func (c *awsClient) s3ObjectURL(bucket, key string) string {
	key = strings.TrimLeft(key, "/")
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return fmt.Sprintf("%s/%s/%s", c.s3Endpoint, url.PathEscape(bucket), strings.Join(parts, "/"))
}

func (c *awsClient) PutObject(ctx context.Context, bucket, key string, data []byte) error {
	_, _, err := c.doSigned(ctx, "s3", http.MethodPut, c.s3ObjectURL(bucket, key), data, "application/jsonl")
	return err
}

func (c *awsClient) GetObject(ctx context.Context, bucket, key string) ([]byte, error) {
	body, _, err := c.doSigned(ctx, "s3", http.MethodGet, c.s3ObjectURL(bucket, key), nil, "")
	return body, err
}

func (c *awsClient) DeleteObject(ctx context.Context, bucket, key string) error {
	_, _, err := c.doSigned(ctx, "s3", http.MethodDelete, c.s3ObjectURL(bucket, key), nil, "")
	return err
}

type listBucketResult struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key string `xml:"Key"`
	} `xml:"Contents"`
}

func (c *awsClient) ListObjects(ctx context.Context, bucket, prefix string) ([]string, error) {
	var keys []string
	token := ""
	for {
		q := url.Values{}
		q.Set("list-type", "2")
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		rawURL := fmt.Sprintf("%s/%s?%s", c.s3Endpoint, url.PathEscape(bucket), q.Encode())
		body, _, err := c.doSigned(ctx, "s3", http.MethodGet, rawURL, nil, "")
		if err != nil {
			return nil, err
		}
		var parsed listBucketResult
		if err := xml.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("batch/bedrock: parse S3 list response: %w", err)
		}
		for _, item := range parsed.Contents {
			if item.Key != "" {
				keys = append(keys, item.Key)
			}
		}
		if !parsed.IsTruncated || parsed.NextContinuationToken == "" {
			break
		}
		token = parsed.NextContinuationToken
	}
	return keys, nil
}

// --- Bedrock Control Plane operations ---

type createJobRequest struct {
	JobName          string           `json:"jobName"`
	RoleARN          string           `json:"roleArn"`
	ModelID          string           `json:"modelId"`
	InputDataConfig  jobInputDataCfg  `json:"inputDataConfig"`
	OutputDataConfig jobOutputDataCfg `json:"outputDataConfig"`
}

type jobInputDataCfg struct {
	S3InputDataConfig jobS3Config `json:"s3InputDataConfig"`
}

type jobOutputDataCfg struct {
	S3OutputDataConfig jobS3Config `json:"s3OutputDataConfig"`
}

type jobS3Config struct {
	S3URI string `json:"s3Uri"`
}

type createJobResponse struct {
	JobARN string `json:"jobArn"`
}

// JobInfo is the status returned by GetModelInvocationJob.
type JobInfo struct {
	JobARN           string           `json:"jobArn"`
	JobName          string           `json:"jobName"`
	ModelID          string           `json:"modelId"`
	Status           string           `json:"status"`
	Message          string           `json:"message,omitempty"`
	OutputDataConfig jobOutputDataCfg `json:"outputDataConfig"`
}

func (c *awsClient) CreateModelInvocationJob(ctx context.Context, req createJobRequest) (string, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("batch/bedrock: marshal CreateModelInvocationJob: %w", err)
	}
	rawURL := c.bedrockEndpoint + "/model-invocation-job"
	body, _, err := c.doSigned(ctx, "bedrock", http.MethodPost, rawURL, payload, "application/json")
	if err != nil {
		return "", err
	}
	var resp createJobResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("batch/bedrock: decode CreateModelInvocationJob response: %w", err)
	}
	if strings.TrimSpace(resp.JobARN) == "" {
		return "", errors.New("batch/bedrock: CreateModelInvocationJob returned empty jobArn")
	}
	return resp.JobARN, nil
}

func (c *awsClient) GetModelInvocationJob(ctx context.Context, jobARN string) (JobInfo, error) {
	rawURL := fmt.Sprintf("%s/model-invocation-job/%s", c.bedrockEndpoint, url.PathEscape(jobARN))
	body, _, err := c.doSigned(ctx, "bedrock", http.MethodGet, rawURL, nil, "")
	if err != nil {
		return JobInfo{}, err
	}
	var info JobInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return JobInfo{}, fmt.Errorf("batch/bedrock: decode GetModelInvocationJob response: %w", err)
	}
	return info, nil
}

// --- AWS SigV4 ---

func signSigV4(req *http.Request, payload []byte, accessKey, secretKey, sessionToken, region, service string, now time.Time) {
	amzDate := now.UTC().Format("20060102T150405Z")
	dateStamp := now.UTC().Format("20060102")

	payloadHash := sha256Hex(payload)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", sessionToken)
	}
	if req.Header.Get("Host") == "" {
		req.Header.Set("Host", req.URL.Host)
	}

	canonicalHeaders, signedHeaders := buildCanonicalHeaders(req)
	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	if service != "s3" {
		canonicalURI = strings.ReplaceAll(canonicalURI, "%", "%25")
	}

	canonicalQuery := buildCanonicalQuery(req.URL.Query())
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

	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, credentialScope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
}

func buildCanonicalQuery(values url.Values) string {
	if len(values) == 0 {
		return ""
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), values[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, awsPercentEncode(k)+"="+awsPercentEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func awsPercentEncode(s string) string {
	escaped := url.QueryEscape(s)
	escaped = strings.ReplaceAll(escaped, "+", "%20")
	escaped = strings.ReplaceAll(escaped, "*", "%2A")
	escaped = strings.ReplaceAll(escaped, "%7E", "~")
	return escaped
}

func buildCanonicalHeaders(req *http.Request) (string, string) {
	keys := make([]string, 0, len(req.Header)+1)
	vals := make(map[string]string, len(req.Header)+1)
	vals["host"] = req.URL.Host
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

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}
