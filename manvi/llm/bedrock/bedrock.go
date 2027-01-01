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
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock/awsprofile"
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
	// HeaderTimeout bounds the wait for response headers: zero keeps the
	// hosted default (transport.DefaultHostedHeaderTimeout), and negative
	// disables the bound, leaving the request's context as the only limit.
	// It is a time-to-first-byte limit and never cuts off a stream that is
	// already flowing. A flex request can sit in Bedrock's queue for longer
	// than the default before its first header.
	HeaderTimeout time.Duration
	// Resolver resolves AWS credentials (AWS_BEARER_TOKEN_BEDROCK,
	// AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_SESSION_TOKEN) when
	// explicit Config overrides are not provided. When nil, New uses a
	// default credentials.NewResolver().
	Resolver *credentials.Resolver
	// Profile turns a named AWS profile into SigV4 keys when no keys or
	// bearer token were supplied otherwise. When nil, New uses the
	// process-wide source for AWS_PROFILE, if it is set.
	Profile *awsprofile.Source
}

// catalogue lists well-known Bedrock model IDs with their capabilities.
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

	// Limits below are each model's Amazon Bedrock model card, Claude included:
	// Bedrock enforces its own card, and it can differ from Anthropic's table
	// (Sonnet 4.6 is 64K on Bedrock, 128K on the Claude API). A card's "K" is
	// read as a thousand, the smaller reading, so a request never asks for
	// more than the card allows. Kimi K3's card publishes a context window
	// but no output ceiling; its 128,000 is the limit Bedrock itself states
	// when Converse is asked for more (ValidationException, 2026-12-13), and
	// a request for exactly 128,000 is accepted.
	//
	// SupportsReasoning says whether this adapter can drive the model's
	// reasoning through Request.Effort. The Claude 5.5 and 5.6 models reason
	// adaptively and refuse the budget_tokens setting Effort is encoded as,
	// and the other providers' models take no Effort here at all; claiming it
	// would turn an Effort request into a 400 from Bedrock instead of a
	// refusal before the call.
	// Bedrock serves the 5.6 models through us. and global. profiles only, and
	// Opus 5.6 only to an account with 30-day data retention turned on
	// (platform.claude.com, Claude on Amazon Bedrock, read 2026-12-21).
	//
	// withPromptCache is set only where Bedrock's prompt-caching page gives the
	// model a minimum for explicit cache points through Converse (read
	// 2026-12-25). An entry without it is either named there as taking none or
	// not named at all, and its requests carry none.
	"anthropic.claude-opus-5-6":                withPromptCache(withoutSampling(bedrockModel("anthropic.claude-opus-5-6", 1_000_000, 128_000, true, false)), 512, true),
	"anthropic.claude-sonnet-5-6":              withPromptCache(withoutSampling(bedrockModel("anthropic.claude-sonnet-5-6", 1_000_000, 128_000, true, false)), 512, true),
	"anthropic.claude-opus-5-5":                withPromptCache(withoutSampling(bedrockModel("anthropic.claude-opus-5-5", 1_000_000, 128_000, true, false)), 512, true),
	"anthropic.claude-sonnet-5-5":              withPromptCache(withoutSampling(bedrockModel("anthropic.claude-sonnet-5-5", 1_000_000, 128_000, true, false)), 512, true),
	"anthropic.claude-haiku-5-5":               withPromptCache(withoutSampling(bedrockModel("anthropic.claude-haiku-5-5", 1_000_000, 128_000, true, false)), 512, true),
	"anthropic.claude-opus-4-6-v1":             withPromptCache(bedrockModel("anthropic.claude-opus-4-6-v1", 1_000_000, 128_000, true, true), 4096, true),
	"anthropic.claude-sonnet-4-6":              withPromptCache(bedrockModel("anthropic.claude-sonnet-4-6", 1_000_000, 64_000, true, true), 1024, true),
	"anthropic.claude-haiku-4-5-20251001-v1:0": withPromptCache(bedrockModel("anthropic.claude-haiku-4-5-20251001-v1:0", 200_000, 64_000, true, true), 4096, true),
	"amazon.ergo-1.0":                          withPromptCache(bedrockModel("amazon.ergo-1.0", 1_000_000, 131_072, false, false), 1024, false),
	"deepseek.v3.2":                            bedrockModel("deepseek.v3.2", 164_000, 8_000, false, false),
	"qwen.qwen3-coder-next":                    bedrockModel("qwen.qwen3-coder-next", 256_000, 16_000, false, false),
	"moonshotai.kimi-k3":                       bedrockModel("moonshotai.kimi-k3", 1_000_000, 128_000, true, false),
	"openai.gpt-6.2-sol":                       bedrockModel("openai.gpt-6.2-sol", 1_050_000, 128_000, true, false),
	"openai.gpt-6-luna":                        bedrockModel("openai.gpt-6-luna", 1_050_000, 128_000, true, false),
	"openai.gpt-6.3-astra":                     bedrockModel("openai.gpt-6.3-astra", 1_050_000, 130_000, true, false),
	// Grok 4.7's card gives one 524,288-token window shared by prompt and
	// output, so the output limit here is an upper bound the prompt eats into.
	// Bedrock does not refuse an allowance that overruns the window with the
	// prompt: max_tokens 524,288 with a 66,967-token prompt ended end_turn
	// (2026-12-13). The budget therefore reserves more output than Grok can
	// produce once the prompt is large, which only over-reserves.
	"xai.grok-4.7": bedrockModel("xai.grok-4.7", 524_288, 524_288, true, false),
}

// bedrockModel is one catalogue entry for a streaming, tool-calling model.
// A model that takes Effort accepts the levels the adapter encodes.
// withoutSampling marks a model that refuses a pinned temperature, top_p or
// top_k, so a caller that would pin one for a repeatable answer sends none.
// Claude Opus 5.6, Sonnet 5.6, Opus 5.5 and Haiku 5.5 return 400 for
// non-default sampling; Sonnet 5.5 is marked with them, because sending no
// temperature to a model that would take one only gives up the pin, while
// sending one to a model that refuses it fails every request.
func withoutSampling(c llm.Capability) llm.Capability {
	c.RejectsSampling = true
	return c
}

func bedrockModel(id string, window, maxOutput int, images, effort bool) llm.Capability {
	c := llm.Capability{
		Provider:          Name,
		Model:             id,
		ContextWindow:     window,
		MaxOutputTokens:   maxOutput,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    images,
		SupportsReasoning: effort,
	}
	if effort {
		c.EffortLevels = []string{"low", "medium", "high"}
	}
	return c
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
	if !IsValidModelID(model) {
		return llm.Capability{}, false
	}
	if norm := normalizeModelID(model); norm != model {
		if cap, ok := catalogue.Lookup(norm); ok {
			cap.Model = model
			return cap, true
		}
	}
	reasoning := strings.Contains(model, "3-7") || strings.Contains(model, "sonnet-4") || strings.Contains(model, "opus-4")
	maxOut := 8192
	var effortLevels []string
	if reasoning {
		maxOut = 64000
		effortLevels = []string{"low", "medium", "high"}
	}
	return llm.Capability{
		Provider:          Name,
		Model:             model,
		ContextWindow:     200000,
		MaxOutputTokens:   maxOut,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: reasoning,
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

// bedrockPrices are loaded on first lookup from the shared versioned JSON
// pricing catalog embedded in package budget
// (manvi/llm/budget/pricing_catalog.json).
var bedrockPrices = sync.OnceValue(loadBedrockPrices)

func loadBedrockPrices() map[string]budget.Prices {
	cat, err := budget.DefaultCatalog()
	if err != nil {
		panic(fmt.Sprintf("bedrock: load shared pricing catalog: %v", err))
	}
	return cat.PricesForProvider(Name, nil)
}

// speaksAnthropicMessages reports whether InvokeModel takes the Anthropic
// Messages body for model. InvokeModel's body is the model provider's own
// schema, and a Bedrock model ID names its provider in its first segment
// once any inference-profile prefix is removed. Converse is the one schema
// every Bedrock model accepts.
func speaksAnthropicMessages(model string) bool {
	return strings.HasPrefix(normalizeModelID(model), "anthropic.")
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
	pMap := bedrockPrices()
	if p, ok := pMap[m]; ok {
		return p, true
	}
	norm := normalizeModelID(m)
	if norm != m {
		if p, ok := pMap[norm]; ok {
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
	resolver *credentials.Resolver
	profile  *awsprofile.Source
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
	switch {
	case cfg.HeaderTimeout > 0:
		client.ResponseHeaderTimeout = cfg.HeaderTimeout
	case cfg.HeaderTimeout < 0:
		client.ResponseHeaderTimeout = 0
	}
	if cfg.HTTPClient != nil {
		client.HTTP = cfg.HTTPClient
	}
	resolver := cfg.Resolver
	if resolver == nil {
		resolver = credentials.NewResolver()
	}
	profile := cfg.Profile
	if profile == nil {
		profile = awsprofile.FromEnv()
	}
	a := &Adapter{
		region:   region,
		endpoint: endpoint,
		resolve:  resolve,
		resolver: resolver,
		profile:  profile,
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

// BaseURL returns the resolved Bedrock Runtime endpoint URL this adapter sends requests to.
func (a *Adapter) BaseURL() string { return a.endpoint }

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

// RejectionUnbilled answers budget.UnbilledRejector: whether an HTTP status
// proves the request was refused before the model processed it. 500 and 504
// are excluded because they can fail after processing began.
func (*Adapter) RejectionUnbilled(status int) bool {
	switch status {
	case 400, 401, 402, 403, 404, 413, 429, 503:
		return true
	}
	return false
}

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
// Requests with ServiceTier "flex" use the Bedrock ConverseStream API with
// serviceTier: {"type": "flex"}; standard/default requests to an anthropic.*
// model use InvokeModelWithResponseStream, and to any other provider's model
// ConverseStream with no tier. Asynchronous "batch" requests are refused
// here and must use package batch/bedrock instead.
func (a *Adapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	cap, ok := a.Capability(req.Model)
	if !ok {
		return nil, fmt.Errorf("bedrock: unknown or invalid model %q (built-in: %v)", req.Model, Models())
	}
	if err := cap.Validate(req); err != nil {
		return nil, err
	}

	tier := strings.ToLower(strings.TrimSpace(req.ServiceTier))
	switch tier {
	case "", llm.ServiceTierDefault:
		// Standard on-demand streaming via InvokeModelWithResponseStream,
		// whose body is the Anthropic Messages schema; every other provider's
		// model goes through Converse.
		if !speaksAnthropicMessages(req.Model) {
			return a.streamConverse(ctx, req, "")
		}
	case llm.ServiceTierFlex:
		return a.streamConverse(ctx, req, tier)
	case llm.ServiceTierBatch:
		return nil, errors.New("bedrock: batch service tier is asynchronous; use package batch/bedrock instead of synchronous Stream")
	default:
		return nil, fmt.Errorf("bedrock: unsupported service tier %q", req.ServiceTier)
	}

	maxTokens := a.AppliedMaxTokens(req)

	bodyBytes, err := EncodeAnthropicBedrockBody(req, maxTokens)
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
		serviceTier:      tier,
		maxTokensApplied: maxTokens,
		toolCalls:        map[int]*pendingToolCall{},
	}, nil
}

func (a *Adapter) authorizeRequest(req *http.Request, payload []byte) error {
	accessKey := strings.TrimSpace(a.cfg.AccessKeyID)
	secretKey := strings.TrimSpace(a.cfg.SecretAccessKey)
	sessionToken := strings.TrimSpace(a.cfg.SessionToken)
	hasExplicitSigV4 := accessKey != "" || secretKey != ""

	// 1. Explicit bearer token resolver func (unless explicit SigV4 config overrides are set).
	if !hasExplicitSigV4 && a.resolve != nil {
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

	// 2. Resolve multi-secret credential bundle through credentials.Resolver.
	var bundle credentials.Bundle
	needBundle := !hasExplicitSigV4 || accessKey == "" || secretKey == "" || sessionToken == ""
	if needBundle {
		var err error
		bundle, err = a.resolver.ResolveBundle(Name)
		if err != nil {
			return err
		}
	}

	// Bearer token from Resolver (e.g. AWS_BEARER_TOKEN_BEDROCK, SetVar/SetBundle, or MANVI_CREDENTIAL_FD).
	if !hasExplicitSigV4 {
		if bearerSec, ok := bundle.Get("AWS_BEARER_TOKEN_BEDROCK"); ok {
			token, err := bearerSec.Reveal()
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+token)
			return nil
		}
	}

	// 3. AWS SigV4 credentials (explicit Config overrides take precedence over Resolver).
	if accessKey == "" {
		if akSec, ok := bundle.Get("AWS_ACCESS_KEY_ID"); ok {
			v, err := akSec.Reveal()
			if err != nil {
				return err
			}
			accessKey = v
		}
	}
	if secretKey == "" {
		if skSec, ok := bundle.Get("AWS_SECRET_ACCESS_KEY"); ok {
			v, err := skSec.Reveal()
			if err != nil {
				return err
			}
			secretKey = v
		}
	}
	if sessionToken == "" {
		if stSec, ok := bundle.Get("AWS_SESSION_TOKEN"); ok {
			v, err := stSec.Reveal()
			if err != nil {
				return err
			}
			sessionToken = v
		}
	}

	// 4. A named profile (AWS_PROFILE), last, as the AWS CLI orders it: keys in
	// the environment win over a profile.
	if (accessKey == "" || secretKey == "") && !hasExplicitSigV4 && a.profile != nil {
		k, err := a.profile.Keys(req.Context())
		if err != nil {
			return fmt.Errorf("bedrock: %w", err)
		}
		accessKey, secretKey, sessionToken = k.AccessKeyID, k.SecretAccessKey, k.SessionToken
	}

	if accessKey == "" || secretKey == "" {
		return errors.New("bedrock: missing AWS credentials (set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, AWS_BEARER_TOKEN_BEDROCK, or AWS_PROFILE)")
	}
	signSigV4(req, payload, accessKey, secretKey, sessionToken, a.region, "bedrock", a.now())
	return nil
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
	// AWS SigV4 requires double-encoding path segments for non-S3 services.
	canonicalURI = doubleEncodePath(canonicalURI)

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		req.URL.RawQuery,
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

// doubleEncodePath returns the SigV4 canonical URI for a non-S3 service: the
// request's escaped path URI-encoded once more, leaving only unreserved
// characters (A-Z a-z 0-9 - _ . ~) and '/' as they are. Re-encoding only '%'
// is not enough: url.PathEscape leaves ':' raw, AWS encodes it to %3A, and
// every versioned model ID ("-v1:0") then fails with a signature mismatch.
func doubleEncodePath(escapedPath string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(escapedPath) + 16)
	for i := 0; i < len(escapedPath); i++ {
		c := escapedPath[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9',
			c == '-', c == '_', c == '.', c == '~', c == '/':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0F])
		}
	}
	return b.String()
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

type bedrockThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type bedrockBody struct {
	AnthropicVersion string           `json:"anthropic_version"`
	MaxTokens        int              `json:"max_tokens"`
	System           string           `json:"system,omitempty"`
	Messages         []bedrockMessage `json:"messages"`
	Tools            []bedrockTool    `json:"tools,omitempty"`
	Thinking         *bedrockThinking `json:"thinking,omitempty"`
	Temperature      *float64         `json:"temperature,omitempty"`
	TopP             *float64         `json:"top_p,omitempty"`
	TopK             *int             `json:"top_k,omitempty"`
	StopSequences    []string         `json:"stop_sequences,omitempty"`
}

func thinkingConfigForEffort(effort string, maxTokens int) *bedrockThinking {
	var budget int
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "":
		return nil
	case "low":
		budget = 1024
	case "medium":
		budget = 4096
	case "high":
		budget = 16384
	case "max":
		budget = 32768
	default:
		budget = 4096
	}
	if maxTokens > 1024 && budget >= maxTokens {
		budget = maxTokens - 1
	} else if maxTokens > 1 && maxTokens <= 1024 && budget >= maxTokens {
		budget = maxTokens / 2
	}
	return &bedrockThinking{
		Type:         "enabled",
		BudgetTokens: budget,
	}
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

// EncodeAnthropicBedrockBody encodes req into the Anthropic-on-Bedrock JSON
// request body used by InvokeModelWithResponseStream and Bedrock Batch jobs.
func EncodeAnthropicBedrockBody(req llm.Request, maxTokens int) ([]byte, error) {
	return encodeAnthropicBedrockBody(req, maxTokens)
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

	body := bedrockBody{
		AnthropicVersion: AnthropicBedrockVersion,
		MaxTokens:        maxTokens,
		System:           req.System,
		Messages:         msgs,
		Tools:            tools,
		Thinking:         thinkingConfigForEffort(req.Effort, maxTokens),
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		TopK:             req.TopK,
		StopSequences:    req.Stop,
	}
	return json.Marshal(body)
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
	serviceTier      string
	maxTokensApplied int

	textBuf      strings.Builder
	reasoningBuf strings.Builder
	toolCalls    map[int]*pendingToolCall
	toolOrder    []int
	usage        llm.Usage
	promptSeen   bool
	stopReason   llm.StopReason
	done         bool
	err          error
}

func (s *eventStream) Next() (llm.Chunk, error) {
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	for {
		msg, err := readEventStreamMessage(s.body)
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.done = true
				return llm.Chunk{}, io.EOF
			}
			s.err = err
			s.done = true
			return llm.Chunk{}, err
		}
		if msg.Headers[":message-type"] == "exception" {
			s.err = streamException("eventstream", msg.Headers, msg.Payload)
			s.done = true
			return llm.Chunk{}, s.err
		}
		payload := msg.Payload
		if len(payload) == 0 {
			continue
		}
		var env struct {
			Bytes string `json:"bytes"`
		}
		if err := json.Unmarshal(payload, &env); err != nil || env.Bytes == "" {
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
		s.promptSeen = s.usage.InputTokens+s.usage.CacheReadTokens+s.usage.CacheWriteTokens > 0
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
	usage := wholePrompt(s.usage)
	if usage.ServiceTier == "" && s.serviceTier != "" {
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

// UsageSoFar reports the usage seen so far, answering budget.UsageReporter.
// The prompt counts are final once message_start has arrived; the output
// count is whatever the stream reached, and a caller bounding a cut-short
// attempt must not treat it as final.
func (s *eventStream) UsageSoFar() (llm.Usage, bool) {
	return wholePrompt(s.usage), s.promptSeen
}

// wholePrompt restates usage in llm.Usage's terms. Anthropic's wire
// input_tokens counts only uncached input tokens, while llm.Usage.InputTokens
// is the whole prompt (matching anthropic.wholePrompt).
func wholePrompt(u llm.Usage) llm.Usage {
	u.InputTokens += u.CacheReadTokens + u.CacheWriteTokens
	return u
}

func (s *eventStream) Close() error {
	return s.body.Close()
}

type eventStreamMessage struct {
	Headers map[string]string
	Payload []byte
}

// readEventStreamFrame reads one AWS EventStream binary message and returns its
// payload bytes.
func readEventStreamFrame(r io.Reader) ([]byte, error) {
	msg, err := readEventStreamMessage(r)
	if err != nil {
		return nil, err
	}
	return msg.Payload, nil
}

// readEventStreamMessage reads one AWS EventStream binary message and returns
// both its parsed headers and payload bytes. Frame layout:
//
//	[total_len: 4][headers_len: 4][prelude_crc: 4][headers: headers_len][payload: ...][msg_crc: 4]
func readEventStreamMessage(r io.Reader) (eventStreamMessage, error) {
	var prelude [12]byte
	if _, err := io.ReadFull(r, prelude[:]); err != nil {
		return eventStreamMessage{}, err
	}
	totalLen := binary.BigEndian.Uint32(prelude[0:4])
	headersLen := binary.BigEndian.Uint32(prelude[4:8])
	preludeCRC := binary.BigEndian.Uint32(prelude[8:12])
	if crc32.ChecksumIEEE(prelude[0:8]) != preludeCRC {
		return eventStreamMessage{}, errors.New("bedrock: eventstream prelude CRC mismatch")
	}
	const minFrameLen = 16
	const maxFrameLen = 16 << 20
	if totalLen < minFrameLen || totalLen > maxFrameLen || 12+headersLen+4 > totalLen {
		return eventStreamMessage{}, fmt.Errorf("bedrock: invalid eventstream frame length %d (headers %d)", totalLen, headersLen)
	}
	rest := make([]byte, totalLen-12)
	if _, err := io.ReadFull(r, rest); err != nil {
		return eventStreamMessage{}, err
	}
	payloadEnd := len(rest) - 4
	msgCRC := binary.BigEndian.Uint32(rest[payloadEnd:])
	h := crc32.NewIEEE()
	_, _ = h.Write(prelude[:])
	_, _ = h.Write(rest[:payloadEnd])
	if h.Sum32() != msgCRC {
		return eventStreamMessage{}, errors.New("bedrock: eventstream message CRC mismatch")
	}
	headers, err := parseEventStreamHeaders(rest[:headersLen])
	if err != nil {
		return eventStreamMessage{}, err
	}
	return eventStreamMessage{
		Headers: headers,
		Payload: rest[headersLen:payloadEnd],
	}, nil
}

// parseEventStreamHeaders decodes AWS EventStream binary header blocks.
// String-valued headers (type 7) are returned in the map; other typed headers
// are validated and skipped according to the AWS EventStream specification.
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
		case 0, 1: // bool true / false (0 bytes)
		case 2: // byte (1 byte)
			if pos+1 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream byte header")
			}
			pos++
		case 3: // short (2 bytes)
			if pos+2 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream short header")
			}
			pos += 2
		case 4: // int (4 bytes)
			if pos+4 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream int header")
			}
			pos += 4
		case 5, 8: // long / timestamp (8 bytes)
			if pos+8 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream long header")
			}
			pos += 8
		case 6: // bytes (2-byte length + data)
			if pos+2 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream bytes header length")
			}
			vlen := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
			pos += 2
			if pos+vlen > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream bytes header value")
			}
			pos += vlen
		case 7: // string (2-byte length + UTF-8 string)
			if pos+2 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream string header length")
			}
			vlen := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
			pos += 2
			if pos+vlen > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream string header value")
			}
			headers[name] = string(raw[pos : pos+vlen])
			pos += vlen
		case 9: // uuid (16 bytes)
			if pos+16 > len(raw) {
				return nil, errors.New("bedrock: truncated eventstream uuid header")
			}
			pos += 16
		default:
			return nil, fmt.Errorf("bedrock: unknown eventstream header value type %d", valType)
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
			hdrBuf = append(hdrBuf, byte(len(k)))
			hdrBuf = append(hdrBuf, k...)
			hdrBuf = append(hdrBuf, 7) // string type
			var vlen [2]byte
			binary.BigEndian.PutUint16(vlen[:], uint16(len(v)))
			hdrBuf = append(hdrBuf, vlen[:]...)
			hdrBuf = append(hdrBuf, v...)
		}
	}
	totalLen := uint32(12 + len(hdrBuf) + len(payload) + 4)
	buf := make([]byte, totalLen)
	binary.BigEndian.PutUint32(buf[0:4], totalLen)
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(hdrBuf)))
	binary.BigEndian.PutUint32(buf[8:12], crc32.ChecksumIEEE(buf[0:8]))
	copy(buf[12:12+len(hdrBuf)], hdrBuf)
	copy(buf[12+len(hdrBuf):12+len(hdrBuf)+len(payload)], payload)
	binary.BigEndian.PutUint32(buf[12+len(hdrBuf)+len(payload):], crc32.ChecksumIEEE(buf[:12+len(hdrBuf)+len(payload)]))
	return buf
}
