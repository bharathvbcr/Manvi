// Package bedrock implements the AWS Bedrock Runtime provider for Manvi.
//
// Requests target Anthropic Claude models on AWS Bedrock via the Bedrock
// Runtime InvokeModelWithResponseStream API using AWS Signature Version 4
// (SigV4) authentication or an explicit AWS_BEARER_TOKEN_BEDROCK bearer token.
// Streaming responses are decoded directly from the AWS EventStream binary
// framing protocol without pulling in external AWS SDK dependencies.
package bedrock

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// Name is the adapter's stable provider identifier.
const Name = "bedrock"

// DefaultRegion is the default AWS region when none is configured.
const DefaultRegion = "us-east-1"

// DefaultModel is the default Bedrock model ID when none is configured.
const DefaultModel = "anthropic.claude-3-7-sonnet-20250219-v1:0"

// AnthropicBedrockVersion is the required anthropic_version payload field for
// Anthropic Claude models invoked through Bedrock Runtime.
const AnthropicBedrockVersion = "bedrock-2023-05-31"

const defaultMaxTokens = 8192

// Config configures the Bedrock Runtime adapter.
type Config struct {
	Region          string
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	HTTPClient      *http.Client
	Now             func() time.Time
	Batch           BatchConfig
}

// catalogue lists well-known Bedrock Claude model IDs with their capabilities.
var catalogue = llm.Catalogue{
	"anthropic.claude-3-7-sonnet-20250219-v1:0": {
		Provider:          Name,
		Model:             "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ContextWindow:     200000,
		MaxOutputTokens:   64000,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: true,
		EffortLevels:      []string{"low", "medium", "high"},
	},
	"anthropic.claude-3-5-sonnet-20241022-v2:0": {
		Provider:          Name,
		Model:             "anthropic.claude-3-5-sonnet-20241022-v2:0",
		ContextWindow:     200000,
		MaxOutputTokens:   8192,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: false,
	},
	"anthropic.claude-3-5-haiku-20241022-v1:0": {
		Provider:          Name,
		Model:             "anthropic.claude-3-5-haiku-20241022-v1:0",
		ContextWindow:     200000,
		MaxOutputTokens:   8192,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    false,
		SupportsReasoning: false,
	},
	"us.anthropic.claude-3-7-sonnet-20250219-v1:0": {
		Provider:          Name,
		Model:             "us.anthropic.claude-3-7-sonnet-20250219-v1:0",
		ContextWindow:     200000,
		MaxOutputTokens:   64000,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: true,
		EffortLevels:      []string{"low", "medium", "high"},
	},
	"us.anthropic.claude-3-5-sonnet-20241022-v2:0": {
		Provider:          Name,
		Model:             "us.anthropic.claude-3-5-sonnet-20241022-v2:0",
		ContextWindow:     200000,
		MaxOutputTokens:   8192,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: false,
	},
	"us.anthropic.claude-3-5-haiku-20241022-v1:0": {
		Provider:          Name,
		Model:             "us.anthropic.claude-3-5-haiku-20241022-v1:0",
		ContextWindow:     200000,
		MaxOutputTokens:   8192,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    false,
		SupportsReasoning: false,
	},
}

// Models returns the sorted list of built-in Bedrock model IDs.
func Models() []string { return catalogue.Models() }

// Capability returns the capability for a Bedrock model ID. Built-in catalogue
// entries return their exact capability; other valid Bedrock Anthropic model or
// inference-profile IDs (e.g. eu.anthropic.claude-*, apac.anthropic.claude-*,
// global.anthropic.claude-*, anthropic.claude-*) are also accepted with
// standard Claude capabilities.
func Capability(model string) (llm.Capability, bool) {
	if cap, ok := catalogue.Lookup(model); ok {
		return cap, true
	}
	if norm := normalizeModelID(model); norm != model {
		if cap, ok := catalogue.Lookup(norm); ok {
			cap.Model = model
			return cap, true
		}
	}
	if !IsValidModelID(model) {
		return llm.Capability{}, false
	}
	supportsReasoning := strings.Contains(model, "3-7") || strings.Contains(model, "sonnet-4") || strings.Contains(model, "opus-4")
	var effortLevels []string
	if supportsReasoning {
		effortLevels = []string{"low", "medium", "high"}
	}
	return llm.Capability{
		Provider:          Name,
		Model:             model,
		ContextWindow:     200000,
		MaxOutputTokens:   8192,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: supportsReasoning,
		EffortLevels:      effortLevels,
	}, true
}

// IsValidRegion reports whether region looks like an AWS region identifier
// (e.g. "us-east-1", "eu-west-2", "ap-southeast-1").
func IsValidRegion(region string) bool {
	region = strings.TrimSpace(region)
	if len(region) < 4 || len(region) > 64 {
		return false
	}
	for _, r := range region {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-') {
			return false
		}
	}
	return strings.Count(region, "-") >= 2 && !strings.HasPrefix(region, "-") && !strings.HasSuffix(region, "-")
}

// IsValidModelID reports whether model is a syntactically valid AWS Bedrock
// model or cross-region inference profile ID.
func IsValidModelID(model string) bool {
	model = strings.TrimSpace(model)
	if len(model) < 3 || len(model) > 256 {
		return false
	}
	for _, r := range model {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '-' || r == '_' || r == ':' || r == '/') {
			return false
		}
	}
	return strings.Contains(model, ".")
}

// prices are loaded at init from the shared versioned JSON pricing catalog
// embedded in package budget (manvi/llm/budget/pricing_catalog.json).
var prices = loadBedrockPrices()

func loadBedrockPrices() map[string]budget.Prices {
	cat, err := budget.DefaultCatalog()
	if err != nil {
		panic(fmt.Sprintf("bedrock: load shared pricing catalog: %v", err))
	}
	return cat.PricesForProvider(Name, nil)
}

func normalizeModelID(model string) string {
	m := strings.TrimSpace(model)
	for _, prefix := range []string{"us.", "eu.", "apac.", "global."} {
		if strings.HasPrefix(m, prefix) {
			return strings.TrimPrefix(m, prefix)
		}
	}
	return m
}

// PriceOf returns what a Bedrock model costs, for budget metering. Regional
// and global inference profile prefixes (us., eu., apac., global.) are
// normalized before lookup. Unknown models return false so active budget caps
// fail closed.
func PriceOf(model string) (budget.Prices, bool) {
	m := strings.TrimSpace(model)
	if p, ok := prices[m]; ok {
		return p, true
	}
	norm := normalizeModelID(m)
	if norm != m {
		if p, ok := prices[norm]; ok {
			return p, true
		}
	}
	return budget.Prices{}, false
}

// Adapter implements llm.Provider for AWS Bedrock Runtime.
type Adapter struct {
	region   string
	endpoint string
	resolve  func() (credentials.Secret, error)
	cfg      Config
	client   *transport.Client
	now      func() time.Time
}

// New constructs a Bedrock Runtime adapter for region.
func New(cfg Config, resolve func() (credentials.Secret, error)) *Adapter {
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_REGION"))
	}
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
	}
	if region == "" {
		region = DefaultRegion
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", region)
	}
	now := cfg.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	client := transport.New(Name, endpoint, func() (http.Header, error) {
		h := http.Header{}
		h.Set("Accept", "application/vnd.amazon.eventstream")
		return h, nil
	})
	client.RequestIDHeader = "x-amzn-requestid"
	if cfg.HTTPClient != nil {
		client.HTTP = cfg.HTTPClient
	}
	a := &Adapter{
		region:   region,
		endpoint: endpoint,
		resolve:  resolve,
		cfg:      cfg,
		client:   client,
		now:      now,
	}
	a.client.SignRequest = a.authorizeRequest
	return a
}

// Name returns "bedrock".
func (a *Adapter) Name() string { return Name }

// Region returns the configured AWS region.
func (a *Adapter) Region() string { return a.region }

// Capability returns the capability descriptor for model.
func (a *Adapter) Capability(model string) (llm.Capability, bool) {
	return Capability(model)
}

// PriceOf answers budget.Pricer.
func (a *Adapter) PriceOf(model string) (budget.Prices, bool) {
	return PriceOf(model)
}

// AttemptGateSupported declares that every Bedrock Runtime HTTP attempt,
// including retries, passes through transport.Client's admission gate.
func (*Adapter) AttemptGateSupported() bool { return true }

// AppliedMaxTokens answers budget.MaxTokensReporter with the exact max_tokens
// bound Stream sends for req.
func (a *Adapter) AppliedMaxTokens(req llm.Request) int {
	cap, ok := a.Capability(req.Model)
	if !ok {
		return req.MaxTokens
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
		if cap.MaxOutputTokens > 0 && maxTokens > cap.MaxOutputTokens {
			maxTokens = cap.MaxOutputTokens
		}
	}
	return maxTokens
}

// Stream begins a streaming Bedrock Runtime invocation for req.
// Flex tier requests route through ConverseStream with serviceTier={"type":"flex"};
// default tier requests use InvokeModelWithResponseStream.
func (a *Adapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if req.ServiceTier == llm.ServiceTierBatch {
		return nil, errors.New("bedrock: batch service tier must be executed via BatchProvider")
	}
	if req.ServiceTier == llm.ServiceTierFlex {
		return a.ConverseStream(ctx, req)
	}
	if req.ServiceTier != llm.ServiceTierDefault {
		return nil, fmt.Errorf("bedrock: unsupported service tier %q", req.ServiceTier)
	}

	cap, ok := a.Capability(req.Model)
	if !ok {
		return nil, fmt.Errorf("bedrock: unknown or invalid model %q (built-in: %v)", req.Model, Models())
	}
	if err := cap.Validate(req); err != nil {
		return nil, err
	}

	maxTokens := a.AppliedMaxTokens(req)

	bodyBytes, err := encodeAnthropicBedrockBody(req, maxTokens)
	if err != nil {
		return nil, fmt.Errorf("bedrock: encode request: %w", err)
	}

	escapedModel := url.PathEscape(req.Model)
	path := fmt.Sprintf("/model/%s/invoke-with-response-stream", escapedModel)

	resp, err := a.client.Post(ctx, path, json.RawMessage(bodyBytes))
	if err != nil {
		return nil, err
	}

	return &eventStream{
		body:             resp.Body,
		model:            req.Model,
		serviceTier:      req.ServiceTier,
		maxTokensApplied: maxTokens,
		toolCalls:        map[int]*pendingToolCall{},
	}, nil
}

// ConverseStream invokes Bedrock Runtime's /model/{model}/converse-stream API
// over transport.Client, decoding AWS EventStream frames with :event-type headers.
func (a *Adapter) ConverseStream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if req.ServiceTier == llm.ServiceTierBatch {
		return nil, errors.New("bedrock: batch service tier must be executed via BatchProvider")
	}
	cap, ok := a.Capability(req.Model)
	if !ok {
		return nil, fmt.Errorf("bedrock: unknown or invalid model %q (built-in: %v)", req.Model, Models())
	}
	if err := cap.Validate(req); err != nil {
		return nil, err
	}

	maxTokens := a.AppliedMaxTokens(req)
	bodyBytes, err := encodeConverseBody(req, maxTokens, cap.SupportsReasoning)
	if err != nil {
		return nil, fmt.Errorf("bedrock: encode converse-stream request: %w", err)
	}

	escapedModel := url.PathEscape(req.Model)
	path := fmt.Sprintf("/model/%s/converse-stream", escapedModel)

	resp, err := a.client.Post(ctx, path, json.RawMessage(bodyBytes)) //nolint:bodyclose // ownership of resp.Body transfers to converseEventStream.Close
	if err != nil {
		return nil, err
	}

	return &converseEventStream{
		body:             resp.Body,
		model:            req.Model,
		serviceTier:      req.ServiceTier,
		maxTokensApplied: maxTokens,
		toolCalls:        map[int]*pendingToolCall{},
	}, nil
}

// Converse invokes Bedrock Runtime's non-streaming /model/{model}/converse API
// over transport.Client and returns a settled llm.Response.
func (a *Adapter) Converse(ctx context.Context, req llm.Request) (llm.Response, error) {
	if req.ServiceTier == llm.ServiceTierBatch {
		return llm.Response{}, errors.New("bedrock: batch service tier must be executed via BatchProvider")
	}
	cap, ok := a.Capability(req.Model)
	if !ok {
		return llm.Response{}, fmt.Errorf("bedrock: unknown or invalid model %q (built-in: %v)", req.Model, Models())
	}
	if err := cap.Validate(req); err != nil {
		return llm.Response{}, err
	}

	maxTokens := a.AppliedMaxTokens(req)
	bodyBytes, err := encodeConverseBody(req, maxTokens, cap.SupportsReasoning)
	if err != nil {
		return llm.Response{}, fmt.Errorf("bedrock: encode converse request: %w", err)
	}

	escapedModel := url.PathEscape(req.Model)
	path := fmt.Sprintf("/model/%s/converse", escapedModel)

	client := a.newJSONClient(a.endpoint, "bedrock")
	resp, err := client.Post(ctx, path, json.RawMessage(bodyBytes))
	if err != nil {
		return llm.Response{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return llm.Response{}, fmt.Errorf("bedrock: read converse response: %w", err)
	}
	return decodeConverseResponse(raw, req.Model, req.ServiceTier, maxTokens)
}

func (a *Adapter) newJSONClient(baseURL, service string) *transport.Client {
	client := transport.New(Name, baseURL, func() (http.Header, error) {
		h := http.Header{}
		h.Set("Accept", "application/json")
		return h, nil
	})
	client.RequestIDHeader = "x-amzn-requestid"
	client.Retry = a.client.Retry
	if a.client.HTTP != nil {
		client.HTTP = a.client.HTTP
	}
	client.SignRequest = func(req *http.Request, payload []byte) error {
		return a.authorizeServiceRequest(req, payload, service)
	}
	return client
}

func (a *Adapter) authorizeRequest(req *http.Request, payload []byte) error {
	return a.authorizeServiceRequest(req, payload, "bedrock")
}

func (a *Adapter) authorizeServiceRequest(req *http.Request, payload []byte, service string) error {
	// 1. Bearer token auth (Bedrock API Keys via AWS_BEARER_TOKEN_BEDROCK or resolved secret).
	// S3 calls require SigV4 credentials rather than Bedrock bearer tokens.
	if service == "bedrock" {
		if a.resolve != nil {
			secret, err := a.resolve()
			if err != nil {
				return err
			}
			if secret.Present() && secret.Source() == "AWS_BEARER_TOKEN_BEDROCK" {
				token, err := secret.Reveal()
				if err != nil {
					return err
				}
				req.Header.Set("Authorization", "Bearer "+token)
				return nil
			}
		}
		if bearer := strings.TrimSpace(os.Getenv("AWS_BEARER_TOKEN_BEDROCK")); bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
			return nil
		}
	}

	// 2. AWS SigV4 credentials (Config overrides or environment).
	accessKey, secretKey, sessionToken, err := a.resolveSigV4Credentials()
	if err != nil {
		return err
	}
	signSigV4(req, payload, accessKey, secretKey, sessionToken, a.region, service, a.now())
	return nil
}

func (a *Adapter) resolveSigV4Credentials() (accessKey, secretKey, sessionToken string, err error) {
	accessKey = strings.TrimSpace(a.cfg.AccessKeyID)
	if accessKey == "" {
		accessKey = strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID"))
	}
	secretKey = strings.TrimSpace(a.cfg.SecretAccessKey)
	if secretKey == "" {
		secretKey = strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY"))
	}
	sessionToken = strings.TrimSpace(a.cfg.SessionToken)
	if sessionToken == "" {
		sessionToken = strings.TrimSpace(os.Getenv("AWS_SESSION_TOKEN"))
	}
	if accessKey == "" || secretKey == "" {
		return "", "", "", errors.New("bedrock: missing AWS credentials (set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or AWS_BEARER_TOKEN_BEDROCK)")
	}
	return accessKey, secretKey, sessionToken, nil
}

// signSigV4 signs req in place using AWS Signature Version 4.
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
	// AWS SigV4 requires double-encoding path segments for non-S3 services,
	// whereas S3 requires single-encoded canonical URI paths.
	if service != "s3" {
		canonicalURI = doubleEncodePath(canonicalURI)
	}

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQueryString(req.URL.RawQuery),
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

func doubleEncodePath(escapedPath string) string {
	// Percent signs in already-escaped path segments become %25 for SigV4.
	return strings.ReplaceAll(escapedPath, "%", "%25")
}

func canonicalQueryString(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return rawQuery
	}
	pairs := make([]string, 0, len(vals))
	for k, vs := range vals {
		ek := sigV4Encode(k)
		sort.Strings(vs)
		for _, v := range vs {
			pairs = append(pairs, ek+"="+sigV4Encode(v))
		}
	}
	sort.Strings(pairs)
	return strings.Join(pairs, "&")
}

func sigV4Encode(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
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

// --- Anthropic-on-Bedrock request encoding ---

type bedrockBody struct {
	AnthropicVersion string               `json:"anthropic_version"`
	MaxTokens        int                  `json:"max_tokens"`
	System           string               `json:"system,omitempty"`
	Messages         []bedrockMessage     `json:"messages"`
	Tools            []bedrockTool        `json:"tools,omitempty"`
	Thinking         *bedrockThinking     `json:"thinking,omitempty"`
	OutputConfig     *bedrockOutputConfig `json:"output_config,omitempty"`
	Temperature      *float64             `json:"temperature,omitempty"`
	TopP             *float64             `json:"top_p,omitempty"`
	TopK             *int                 `json:"top_k,omitempty"`
	StopSequences    []string             `json:"stop_sequences,omitempty"`
}

type bedrockThinking struct {
	Type string `json:"type"`
}

type bedrockOutputConfig struct {
	Effort string `json:"effort"`
}

type bedrockMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type bedrockTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func encodeAnthropicBedrockBody(req llm.Request, maxTokens int) ([]byte, error) {
	msgs := make([]bedrockMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		role := string(m.Role)
		if role == string(llm.RoleSystem) {
			continue
		}
		var blocks []any
		for _, blk := range m.Content {
			switch b := blk.(type) {
			case llm.TextBlock:
				blocks = append(blocks, map[string]any{"type": "text", "text": b.Text})
			case llm.ToolCallBlock:
				var input any = map[string]any{}
				if len(b.Arguments) > 0 {
					_ = json.Unmarshal(b.Arguments, &input)
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    string(b.ID),
					"name":  b.Name,
					"input": input,
				})
			case llm.ToolResultBlock:
				var textParts []string
				for _, tb := range b.Content {
					if t, ok := tb.(llm.TextBlock); ok {
						textParts = append(textParts, t.Text)
					}
				}
				blocks = append(blocks, map[string]any{
					"type":        "tool_result",
					"tool_use_id": string(b.ToolCallID),
					"content":     strings.Join(textParts, "\n"),
					"is_error":    b.IsError,
				})
			case llm.ImageBlock:
				blocks = append(blocks, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": b.MediaType,
						"data":       base64.StdEncoding.EncodeToString(b.Data),
					},
				})
			}
		}
		if len(blocks) == 0 {
			blocks = append(blocks, map[string]any{"type": "text", "text": ""})
		}
		msgs = append(msgs, bedrockMessage{Role: role, Content: blocks})
	}

	var tools []bedrockTool
	if !req.NoToolCalls {
		for _, t := range req.Tools {
			schema := t.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, bedrockTool{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: schema,
			})
		}
	}

	var thinking *bedrockThinking
	var outputConfig *bedrockOutputConfig
	if req.Effort != "" {
		if cap, ok := Capability(req.Model); !ok || cap.SupportsReasoning {
			thinking = &bedrockThinking{Type: "adaptive"}
			outputConfig = &bedrockOutputConfig{Effort: req.Effort}
		}
	}

	body := bedrockBody{
		AnthropicVersion: AnthropicBedrockVersion,
		MaxTokens:        maxTokens,
		System:           req.System,
		Messages:         msgs,
		Tools:            tools,
		Thinking:         thinking,
		OutputConfig:     outputConfig,
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		TopK:             req.TopK,
		StopSequences:    req.Stop,
	}
	return json.Marshal(body)
}

// --- Bedrock Converse & ConverseStream encoding / decoding ---

type converseBody struct {
	Messages                     []converseMessage     `json:"messages"`
	System                       []converseSystemBlock `json:"system,omitempty"`
	InferenceConfig              *converseInferenceCfg `json:"inferenceConfig,omitempty"`
	ToolConfig                   *converseToolConfig   `json:"toolConfig,omitempty"`
	ServiceTier                  *converseServiceTier  `json:"serviceTier,omitempty"`
	AdditionalModelRequestFields map[string]any        `json:"additionalModelRequestFields,omitempty"`
}

type converseMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type converseSystemBlock struct {
	Text string `json:"text"`
}

type converseInferenceCfg struct {
	MaxTokens     int      `json:"maxTokens,omitempty"`
	Temperature   *float64 `json:"temperature,omitempty"`
	TopP          *float64 `json:"topP,omitempty"`
	StopSequences []string `json:"stopSequences,omitempty"`
}

type converseToolConfig struct {
	Tools []converseTool `json:"tools"`
}

type converseTool struct {
	ToolSpec converseToolSpec `json:"toolSpec"`
}

type converseToolSpec struct {
	Name        string                `json:"name"`
	Description string                `json:"description,omitempty"`
	InputSchema converseToolInputSpec `json:"inputSchema"`
}

type converseToolInputSpec struct {
	JSON json.RawMessage `json:"json"`
}

type converseServiceTier struct {
	Type string `json:"type"`
}

func converseImageFormat(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/png", "png":
		return "png"
	case "image/jpeg", "image/jpg", "jpeg", "jpg":
		return "jpeg"
	case "image/gif", "gif":
		return "gif"
	case "image/webp", "webp":
		return "webp"
	default:
		return "png"
	}
}

func encodeConverseBody(req llm.Request, maxTokens int, supportsReasoning bool) ([]byte, error) {
	msgs := make([]converseMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		role := string(m.Role)
		if role == string(llm.RoleSystem) {
			continue
		}
		var blocks []any
		for _, blk := range m.Content {
			switch b := blk.(type) {
			case llm.TextBlock:
				blocks = append(blocks, map[string]any{"text": b.Text})
			case llm.ToolCallBlock:
				var input any = map[string]any{}
				if len(b.Arguments) > 0 {
					_ = json.Unmarshal(b.Arguments, &input)
				}
				blocks = append(blocks, map[string]any{
					"toolUse": map[string]any{
						"toolUseId": string(b.ID),
						"name":      b.Name,
						"input":     input,
					},
				})
			case llm.ToolResultBlock:
				var content []map[string]any
				for _, tb := range b.Content {
					if t, ok := tb.(llm.TextBlock); ok {
						content = append(content, map[string]any{"text": t.Text})
					}
				}
				if len(content) == 0 {
					content = append(content, map[string]any{"text": ""})
				}
				status := "success"
				if b.IsError {
					status = "error"
				}
				blocks = append(blocks, map[string]any{
					"toolResult": map[string]any{
						"toolUseId": string(b.ToolCallID),
						"content":   content,
						"status":    status,
					},
				})
			case llm.ImageBlock:
				blocks = append(blocks, map[string]any{
					"image": map[string]any{
						"format": converseImageFormat(b.MediaType),
						"source": map[string]any{
							"bytes": base64.StdEncoding.EncodeToString(b.Data),
						},
					},
				})
			}
		}
		if len(blocks) == 0 {
			blocks = append(blocks, map[string]any{"text": ""})
		}
		msgs = append(msgs, converseMessage{Role: role, Content: blocks})
	}

	var sys []converseSystemBlock
	if req.System != "" {
		sys = []converseSystemBlock{{Text: req.System}}
	}

	var toolCfg *converseToolConfig
	if !req.NoToolCalls && len(req.Tools) > 0 {
		tools := make([]converseTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, converseTool{
				ToolSpec: converseToolSpec{
					Name:        t.Name,
					Description: t.Description,
					InputSchema: converseToolInputSpec{JSON: schema},
				},
			})
		}
		toolCfg = &converseToolConfig{Tools: tools}
	}

	var svcTier *converseServiceTier
	if req.ServiceTier != llm.ServiceTierDefault {
		svcTier = &converseServiceTier{Type: string(req.ServiceTier)}
	}

	var extra map[string]any
	ensureExtra := func() map[string]any {
		if extra == nil {
			extra = make(map[string]any)
		}
		return extra
	}
	if req.Effort != "" && supportsReasoning {
		m := ensureExtra()
		m["thinking"] = map[string]any{"type": "adaptive"}
		m["output_config"] = map[string]any{"effort": req.Effort}
	}
	if req.TopK != nil {
		ensureExtra()["top_k"] = *req.TopK
	}

	body := converseBody{
		Messages: msgs,
		System:   sys,
		InferenceConfig: &converseInferenceCfg{
			MaxTokens:     maxTokens,
			Temperature:   req.Temperature,
			TopP:          req.TopP,
			StopSequences: req.Stop,
		},
		ToolConfig:                   toolCfg,
		ServiceTier:                  svcTier,
		AdditionalModelRequestFields: extra,
	}
	return json.Marshal(body)
}

func decodeConverseResponse(raw []byte, model string, tier llm.ServiceTier, maxTokensApplied int) (llm.Response, error) {
	var resp struct {
		Output struct {
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Text    string `json:"text"`
					ToolUse *struct {
						ToolUseID string          `json:"toolUseId"`
						Name      string          `json:"name"`
						Input     json.RawMessage `json:"input"`
					} `json:"toolUse"`
					ReasoningContent *struct {
						ReasoningText *struct {
							Text string `json:"text"`
						} `json:"reasoningText"`
					} `json:"reasoningContent"`
				} `json:"content"`
			} `json:"message"`
		} `json:"output"`
		StopReason string `json:"stopReason"`
		Usage      struct {
			InputTokens           int `json:"inputTokens"`
			OutputTokens          int `json:"outputTokens"`
			CacheReadInputTokens  int `json:"cacheReadInputTokens"`
			CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
		} `json:"usage"`
		ServiceTier *struct {
			Type string `json:"type"`
		} `json:"serviceTier"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return llm.Response{}, fmt.Errorf("bedrock: decode converse response: %w", err)
	}

	var content []llm.ContentBlock
	hasToolUse := false
	for _, blk := range resp.Output.Message.Content {
		if blk.ReasoningContent != nil && blk.ReasoningContent.ReasoningText != nil && blk.ReasoningContent.ReasoningText.Text != "" {
			content = append(content, llm.ReasoningBlock{Text: blk.ReasoningContent.ReasoningText.Text})
		}
		if blk.Text != "" {
			content = append(content, llm.TextBlock{Text: blk.Text})
		}
		if blk.ToolUse != nil {
			hasToolUse = true
			args := blk.ToolUse.Input
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			content = append(content, llm.ToolCallBlock{
				ID:        llm.CallID(blk.ToolUse.ToolUseID),
				Name:      blk.ToolUse.Name,
				Arguments: args,
			})
		}
	}

	reason := mapStopReason(resp.StopReason)
	if resp.StopReason == "" {
		if hasToolUse {
			reason = llm.StopToolUse
		} else {
			reason = llm.StopEndTurn
		}
	}
	appliedTier := tier
	if resp.ServiceTier != nil && resp.ServiceTier.Type != "" {
		appliedTier = llm.ServiceTier(resp.ServiceTier.Type)
	}
	usage := llm.Usage{
		InputTokens:      resp.Usage.InputTokens + resp.Usage.CacheReadInputTokens + resp.Usage.CacheWriteInputTokens,
		OutputTokens:     resp.Usage.OutputTokens,
		CacheReadTokens:  resp.Usage.CacheReadInputTokens,
		CacheWriteTokens: resp.Usage.CacheWriteInputTokens,
		ServiceTier:      appliedTier,
	}
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: content,
			Provenance: &llm.AssistantProvenance{
				Provider: Name,
				Model:    model,
			},
		},
		StopReason:       reason,
		Usage:            usage,
		MaxTokensApplied: maxTokensApplied,
	}, nil
}

// --- AWS EventStream binary decoder & Anthropic SSE event adapter ---

type pendingToolCall struct {
	id   string
	name string
	args strings.Builder
}

type eventStream struct {
	body             io.ReadCloser
	model            string
	serviceTier      llm.ServiceTier
	maxTokensApplied int

	textBuf      strings.Builder
	reasoningBuf strings.Builder
	toolCalls    map[int]*pendingToolCall
	toolOrder    []int
	usage        llm.Usage
	stopReason   llm.StopReason
	done         bool
	err          error
}

func (s *eventStream) Next() (llm.Chunk, error) {
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	for {
		frame, err := readEventStreamFrame(s.body)
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.done = true
				return llm.Chunk{}, io.EOF
			}
			s.err = err
			s.done = true
			return llm.Chunk{}, err
		}
		if frame.Headers[":message-type"] == "exception" {
			err := fmt.Errorf("bedrock: eventstream exception (%s): %s", frame.Headers[":exception-type"], strings.TrimSpace(string(frame.Payload)))
			s.err = err
			s.done = true
			return llm.Chunk{}, err
		}
		if len(frame.Payload) == 0 {
			continue
		}
		var env struct {
			Bytes string `json:"bytes"`
		}
		if err := json.Unmarshal(frame.Payload, &env); err != nil || env.Bytes == "" {
			continue
		}
		rawEvent, err := base64.StdEncoding.DecodeString(env.Bytes)
		if err != nil {
			continue
		}
		chunk, emit, stop := s.applyAnthropicEvent(rawEvent)
		if stop {
			s.done = true
			if emit {
				return chunk, nil
			}
			return llm.Chunk{}, io.EOF
		}
		if emit {
			return chunk, nil
		}
	}
}

func (s *eventStream) applyAnthropicEvent(raw []byte) (llm.Chunk, bool, bool) {
	var ev struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			Usage struct {
				InputTokens              int `json:"input_tokens"`
				OutputTokens             int `json:"output_tokens"`
				CacheReadInputTokens     int `json:"cache_read_input_tokens"`
				CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
		ContentBlock struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		return llm.Chunk{}, false, false
	}

	switch ev.Type {
	case "message_start":
		if ev.Message.Usage.InputTokens > 0 {
			s.usage.InputTokens = ev.Message.Usage.InputTokens
		}
		if ev.Message.Usage.OutputTokens > 0 {
			s.usage.OutputTokens = ev.Message.Usage.OutputTokens
		}
		if ev.Message.Usage.CacheReadInputTokens > 0 {
			s.usage.CacheReadTokens = ev.Message.Usage.CacheReadInputTokens
		}
		if ev.Message.Usage.CacheCreationInputTokens > 0 {
			s.usage.CacheWriteTokens = ev.Message.Usage.CacheCreationInputTokens
		}
	case "content_block_start":
		if ev.ContentBlock.Type == "tool_use" {
			tc := &pendingToolCall{id: ev.ContentBlock.ID, name: ev.ContentBlock.Name}
			s.toolCalls[ev.Index] = tc
			s.toolOrder = append(s.toolOrder, ev.Index)
			return llm.Chunk{
				Kind:       llm.ChunkToolCallStart,
				BlockIndex: ev.Index,
				ToolCallID: llm.CallID(ev.ContentBlock.ID),
				ToolName:   ev.ContentBlock.Name,
			}, true, false
		}
	case "content_block_delta":
		switch ev.Delta.Type {
		case "text_delta":
			s.textBuf.WriteString(ev.Delta.Text)
			return llm.Chunk{Kind: llm.ChunkText, BlockIndex: ev.Index, Text: ev.Delta.Text}, true, false
		case "thinking_delta":
			s.reasoningBuf.WriteString(ev.Delta.Thinking)
			return llm.Chunk{Kind: llm.ChunkReasoning, BlockIndex: ev.Index, Text: ev.Delta.Thinking}, true, false
		case "input_json_delta":
			if tc, ok := s.toolCalls[ev.Index]; ok {
				tc.args.WriteString(ev.Delta.PartialJSON)
				return llm.Chunk{
					Kind:         llm.ChunkToolCallDelta,
					BlockIndex:   ev.Index,
					ToolCallID:   llm.CallID(tc.id),
					ToolName:     tc.name,
					ArgumentsRaw: ev.Delta.PartialJSON,
				}, true, false
			}
		}
	case "message_delta":
		if ev.Usage.InputTokens > 0 {
			s.usage.InputTokens = ev.Usage.InputTokens
		}
		if ev.Usage.OutputTokens > 0 {
			s.usage.OutputTokens = ev.Usage.OutputTokens
		}
		if ev.Usage.CacheReadInputTokens > 0 {
			s.usage.CacheReadTokens = ev.Usage.CacheReadInputTokens
		}
		if ev.Usage.CacheCreationInputTokens > 0 {
			s.usage.CacheWriteTokens = ev.Usage.CacheCreationInputTokens
		}
		if ev.Delta.StopReason != "" {
			s.stopReason = mapStopReason(ev.Delta.StopReason)
		}
	case "message_stop":
		return llm.Chunk{Kind: llm.ChunkDone}, true, true
	}
	return llm.Chunk{}, false, false
}

func mapStopReason(raw string) llm.StopReason {
	switch raw {
	case "end_turn", "stop_sequence":
		return llm.StopEndTurn
	case "tool_use":
		return llm.StopToolUse
	case "max_tokens":
		return llm.StopMaxTokens
	case "refusal":
		return llm.StopRefusal
	default:
		return llm.StopOther
	}
}

func (s *eventStream) Response() (llm.Response, error) {
	if s.err != nil {
		return llm.Response{}, s.err
	}
	var content []llm.ContentBlock
	if s.reasoningBuf.Len() > 0 {
		content = append(content, llm.ReasoningBlock{Text: s.reasoningBuf.String()})
	}
	if s.textBuf.Len() > 0 {
		content = append(content, llm.TextBlock{Text: s.textBuf.String()})
	}
	for _, idx := range s.toolOrder {
		tc := s.toolCalls[idx]
		raw := strings.TrimSpace(tc.args.String())
		if raw == "" {
			raw = "{}"
		}
		content = append(content, llm.ToolCallBlock{
			ID:        llm.CallID(tc.id),
			Name:      tc.name,
			Arguments: json.RawMessage(raw),
		})
	}
	reason := s.stopReason
	if reason == "" {
		if len(s.toolOrder) > 0 {
			reason = llm.StopToolUse
		} else {
			reason = llm.StopEndTurn
		}
	}
	// Anthropic's wire input_tokens counts only uncached input tokens, while
	// llm.Usage.InputTokens is the whole prompt (matching anthropic.wholePrompt).
	usage := s.usage
	usage.InputTokens += usage.CacheReadTokens + usage.CacheWriteTokens
	if usage.ServiceTier == llm.ServiceTierDefault {
		usage.ServiceTier = s.serviceTier
	}
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: content,
			Provenance: &llm.AssistantProvenance{
				Provider: Name,
				Model:    s.model,
			},
		},
		StopReason:       reason,
		Usage:            usage,
		MaxTokensApplied: s.maxTokensApplied,
	}, nil
}

func (s *eventStream) Close() error {
	return s.body.Close()
}

// --- ConverseStream EventStream decoder ---

type converseEventStream struct {
	body             io.ReadCloser
	model            string
	serviceTier      llm.ServiceTier
	maxTokensApplied int

	textBuf      strings.Builder
	reasoningBuf strings.Builder
	toolCalls    map[int]*pendingToolCall
	toolOrder    []int
	usage        llm.Usage
	stopReason   llm.StopReason
	done         bool
	err          error
}

func (s *converseEventStream) Next() (llm.Chunk, error) {
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	for {
		frame, err := readEventStreamFrame(s.body)
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.done = true
				return llm.Chunk{}, io.EOF
			}
			s.err = err
			s.done = true
			return llm.Chunk{}, err
		}
		if frame.Headers[":message-type"] == "exception" {
			err := fmt.Errorf("bedrock: converse-stream exception (%s): %s", frame.Headers[":exception-type"], strings.TrimSpace(string(frame.Payload)))
			s.err = err
			s.done = true
			return llm.Chunk{}, err
		}
		eventType := frame.Headers[":event-type"]
		if eventType == "" || len(frame.Payload) == 0 {
			continue
		}
		chunk, emit, stop := s.applyConverseEvent(eventType, frame.Payload)
		if stop {
			s.done = true
			if emit {
				return chunk, nil
			}
			return llm.Chunk{}, io.EOF
		}
		if emit {
			return chunk, nil
		}
	}
}

func (s *converseEventStream) applyConverseEvent(eventType string, payload []byte) (llm.Chunk, bool, bool) {
	switch eventType {
	case "contentBlockStart":
		var ev struct {
			ContentBlockIndex int `json:"contentBlockIndex"`
			Start             struct {
				ToolUse *struct {
					ToolUseID string `json:"toolUseId"`
					Name      string `json:"name"`
				} `json:"toolUse"`
			} `json:"start"`
		}
		if err := json.Unmarshal(payload, &ev); err != nil || ev.Start.ToolUse == nil {
			return llm.Chunk{}, false, false
		}
		tc := &pendingToolCall{id: ev.Start.ToolUse.ToolUseID, name: ev.Start.ToolUse.Name}
		s.toolCalls[ev.ContentBlockIndex] = tc
		s.toolOrder = append(s.toolOrder, ev.ContentBlockIndex)
		return llm.Chunk{
			Kind:       llm.ChunkToolCallStart,
			BlockIndex: ev.ContentBlockIndex,
			ToolCallID: llm.CallID(tc.id),
			ToolName:   tc.name,
		}, true, false

	case "contentBlockDelta":
		var ev struct {
			ContentBlockIndex int `json:"contentBlockIndex"`
			Delta             struct {
				Text    string `json:"text"`
				ToolUse *struct {
					Input string `json:"input"`
				} `json:"toolUse"`
				ReasoningContent *struct {
					Text string `json:"text"`
				} `json:"reasoningContent"`
			} `json:"delta"`
		}
		if err := json.Unmarshal(payload, &ev); err != nil {
			return llm.Chunk{}, false, false
		}
		if ev.Delta.Text != "" {
			s.textBuf.WriteString(ev.Delta.Text)
			return llm.Chunk{Kind: llm.ChunkText, BlockIndex: ev.ContentBlockIndex, Text: ev.Delta.Text}, true, false
		}
		if ev.Delta.ReasoningContent != nil && ev.Delta.ReasoningContent.Text != "" {
			s.reasoningBuf.WriteString(ev.Delta.ReasoningContent.Text)
			return llm.Chunk{Kind: llm.ChunkReasoning, BlockIndex: ev.ContentBlockIndex, Text: ev.Delta.ReasoningContent.Text}, true, false
		}
		if ev.Delta.ToolUse != nil {
			if tc, ok := s.toolCalls[ev.ContentBlockIndex]; ok {
				tc.args.WriteString(ev.Delta.ToolUse.Input)
				return llm.Chunk{
					Kind:         llm.ChunkToolCallDelta,
					BlockIndex:   ev.ContentBlockIndex,
					ToolCallID:   llm.CallID(tc.id),
					ToolName:     tc.name,
					ArgumentsRaw: ev.Delta.ToolUse.Input,
				}, true, false
			}
		}

	case "messageStop":
		var ev struct {
			StopReason string `json:"stopReason"`
		}
		if err := json.Unmarshal(payload, &ev); err == nil && ev.StopReason != "" {
			s.stopReason = mapStopReason(ev.StopReason)
		}
		// Do not stop yet: ConverseStream delivers token usage in the trailing metadata frame.

	case "metadata":
		var ev struct {
			Usage struct {
				InputTokens           int `json:"inputTokens"`
				OutputTokens          int `json:"outputTokens"`
				CacheReadInputTokens  int `json:"cacheReadInputTokens"`
				CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
			} `json:"usage"`
			ServiceTier *struct {
				Type string `json:"type"`
			} `json:"serviceTier"`
		}
		if err := json.Unmarshal(payload, &ev); err == nil {
			if ev.Usage.InputTokens > 0 {
				s.usage.InputTokens = ev.Usage.InputTokens
			}
			if ev.Usage.OutputTokens > 0 {
				s.usage.OutputTokens = ev.Usage.OutputTokens
			}
			if ev.Usage.CacheReadInputTokens > 0 {
				s.usage.CacheReadTokens = ev.Usage.CacheReadInputTokens
			}
			if ev.Usage.CacheWriteInputTokens > 0 {
				s.usage.CacheWriteTokens = ev.Usage.CacheWriteInputTokens
			}
			if ev.ServiceTier != nil && ev.ServiceTier.Type != "" {
				s.usage.ServiceTier = llm.ServiceTier(ev.ServiceTier.Type)
			}
		}
		return llm.Chunk{Kind: llm.ChunkDone}, true, true
	}
	return llm.Chunk{}, false, false
}

func (s *converseEventStream) Response() (llm.Response, error) {
	if s.err != nil {
		return llm.Response{}, s.err
	}
	var content []llm.ContentBlock
	if s.reasoningBuf.Len() > 0 {
		content = append(content, llm.ReasoningBlock{Text: s.reasoningBuf.String()})
	}
	if s.textBuf.Len() > 0 {
		content = append(content, llm.TextBlock{Text: s.textBuf.String()})
	}
	for _, idx := range s.toolOrder {
		tc := s.toolCalls[idx]
		raw := strings.TrimSpace(tc.args.String())
		if raw == "" {
			raw = "{}"
		}
		content = append(content, llm.ToolCallBlock{
			ID:        llm.CallID(tc.id),
			Name:      tc.name,
			Arguments: json.RawMessage(raw),
		})
	}
	reason := s.stopReason
	if reason == "" {
		if len(s.toolOrder) > 0 {
			reason = llm.StopToolUse
		} else {
			reason = llm.StopEndTurn
		}
	}
	usage := s.usage
	usage.InputTokens += usage.CacheReadTokens + usage.CacheWriteTokens
	if usage.ServiceTier == llm.ServiceTierDefault {
		usage.ServiceTier = s.serviceTier
	}
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: content,
			Provenance: &llm.AssistantProvenance{
				Provider: Name,
				Model:    s.model,
			},
		},
		StopReason:       reason,
		Usage:            usage,
		MaxTokensApplied: s.maxTokensApplied,
	}, nil
}

func (s *converseEventStream) Close() error {
	return s.body.Close()
}

// eventStreamFrame holds decoded headers and payload from one AWS EventStream message.
type eventStreamFrame struct {
	Headers map[string]string
	Payload []byte
}

// readEventStreamFrame reads one AWS EventStream binary message and returns its
// parsed headers and payload bytes. Frame layout:
//
//	[total_len: 4][headers_len: 4][prelude_crc: 4][headers: headers_len][payload: ...][msg_crc: 4]
func readEventStreamFrame(r io.Reader) (eventStreamFrame, error) {
	var prelude [12]byte
	if _, err := io.ReadFull(r, prelude[:]); err != nil {
		return eventStreamFrame{}, err
	}
	totalLen := binary.BigEndian.Uint32(prelude[0:4])
	headersLen := binary.BigEndian.Uint32(prelude[4:8])
	preludeCRC := binary.BigEndian.Uint32(prelude[8:12])
	if crc32.ChecksumIEEE(prelude[0:8]) != preludeCRC {
		return eventStreamFrame{}, errors.New("bedrock: eventstream prelude CRC mismatch")
	}
	const minFrameLen = 16
	const maxFrameLen = 16 << 20
	if totalLen < minFrameLen || totalLen > maxFrameLen || 12+headersLen+4 > totalLen {
		return eventStreamFrame{}, fmt.Errorf("bedrock: invalid eventstream frame length %d (headers %d)", totalLen, headersLen)
	}
	rest := make([]byte, totalLen-12)
	if _, err := io.ReadFull(r, rest); err != nil {
		return eventStreamFrame{}, err
	}
	payloadEnd := len(rest) - 4
	msgCRC := binary.BigEndian.Uint32(rest[payloadEnd:])
	h := crc32.NewIEEE()
	_, _ = h.Write(prelude[:])
	_, _ = h.Write(rest[:payloadEnd])
	if h.Sum32() != msgCRC {
		return eventStreamFrame{}, errors.New("bedrock: eventstream message CRC mismatch")
	}
	headers, err := parseEventStreamHeaders(rest[:headersLen])
	if err != nil {
		return eventStreamFrame{}, err
	}
	return eventStreamFrame{
		Headers: headers,
		Payload: rest[headersLen:payloadEnd],
	}, nil
}

// parseEventStreamHeaders decodes AWS EventStream binary headers.
func parseEventStreamHeaders(raw []byte) (map[string]string, error) {
	headers := make(map[string]string)
	pos := 0
	for pos < len(raw) {
		nameLen := int(raw[pos])
		pos++
		if pos+nameLen+1 > len(raw) {
			return nil, errors.New("bedrock: truncated eventstream header name")
		}
		name := string(raw[pos : pos+nameLen])
		pos += nameLen
		valType := raw[pos]
		pos++
		switch valType {
		case 0: // bool true
			headers[name] = "true"
		case 1: // bool false
			headers[name] = "false"
		case 2: // byte
			if pos+1 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream byte header")
			}
			pos++
		case 3: // short
			if pos+2 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream short header")
			}
			pos += 2
		case 4: // int
			if pos+4 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream int header")
			}
			pos += 4
		case 5, 8: // long / timestamp
			if pos+8 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream long header")
			}
			pos += 8
		case 6: // byte array
			if pos+2 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream bytes header length")
			}
			n := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
			pos += 2
			if pos+n > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream bytes header value")
			}
			pos += n
		case 7: // string
			if pos+2 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream string header length")
			}
			n := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
			pos += 2
			if pos+n > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream string header value")
			}
			headers[name] = string(raw[pos : pos+n])
			pos += n
		case 9: // uuid
			if pos+16 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream uuid header")
			}
			pos += 16
		default:
			return nil, fmt.Errorf("bedrock: unknown eventstream header type %d", valType)
		}
	}
	return headers, nil
}

// encodeEventStreamFrame encodes a payload into a valid AWS EventStream binary
// frame with no headers (used by tests).
func encodeEventStreamFrame(payload []byte) []byte {
	return encodeEventStreamFrameWithHeaders(nil, payload)
}

// encodeEventStreamFrameWithHeaders encodes string headers and a payload into
// a valid AWS EventStream binary frame (used by tests).
func encodeEventStreamFrameWithHeaders(headers map[string]string, payload []byte) []byte {
	var hdrBuf []byte
	if len(headers) > 0 {
		keys := make([]string, 0, len(headers))
		for k := range headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := headers[k]
			kLen := len(k)
			vLen := len(v)
			if kLen < 0 || kLen > math.MaxUint8 || vLen < 0 || vLen > math.MaxUint16 {
				panic("bedrock: eventstream header exceeds protocol limits")
			}
			hdrBuf = append(hdrBuf, byte(kLen))
			hdrBuf = append(hdrBuf, k...)
			hdrBuf = append(hdrBuf, 7) // string header value type
			hdrBuf = binary.BigEndian.AppendUint16(hdrBuf, uint16(vLen))
			hdrBuf = append(hdrBuf, v...)
		}
	}
	hdrLenInt := len(hdrBuf)
	totalLenInt := 12 + hdrLenInt + len(payload) + 4
	if hdrLenInt < 0 || hdrLenInt > math.MaxUint32 || totalLenInt < 0 || totalLenInt > math.MaxUint32 {
		panic("bedrock: eventstream frame exceeds protocol limits")
	}
	headersLen := uint32(hdrLenInt)
	totalLen := uint32(totalLenInt)
	buf := make([]byte, totalLen)
	binary.BigEndian.PutUint32(buf[0:4], totalLen)
	binary.BigEndian.PutUint32(buf[4:8], headersLen)
	binary.BigEndian.PutUint32(buf[8:12], crc32.ChecksumIEEE(buf[0:8]))
	copy(buf[12:12+len(hdrBuf)], hdrBuf)
	copy(buf[12+len(hdrBuf):12+len(hdrBuf)+len(payload)], payload)
	binary.BigEndian.PutUint32(buf[12+len(hdrBuf)+len(payload):], crc32.ChecksumIEEE(buf[:12+len(hdrBuf)+len(payload)]))
	return buf
}
