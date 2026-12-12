// Package bedrock implements the AWS Bedrock Runtime and Batch provider for Manvi
// using official pure-Go AWS SDK v2 clients (bedrockruntime, bedrock, and s3).
//
// Streaming inference uses bedrockruntime.Client.ConverseStream with support
// for Flex/Priority/Standard service tiers, global/regional inference profile
// normalization, Effort/thinking serialization via AdditionalModelRequestFields,
// IAM/SSO default credential chains, and AWS_BEARER_TOKEN_BEDROCK fallback.
// Every outbound SDK HTTP attempt (including retries) passes through an
// http.RoundTripper bridge that enforces transport.AttemptGate budget admission.
package bedrock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrock"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"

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
// Anthropic Claude models invoked through Bedrock Batch JSONL payloads.
const AnthropicBedrockVersion = "bedrock-2023-05-31"

const defaultMaxTokens = 8192

// Config configures the Bedrock Runtime and Batch adapter.
type Config struct {
	Region          string
	Endpoint        string
	BedrockEndpoint string
	S3Endpoint      string
	BatchRoleARN    string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	HTTPClient      *http.Client
	Now             func() time.Time
	// MaxAttempts bounds SDK v2 HTTP retries (including the initial attempt).
	// Zero defaults to transport.DefaultRetryPolicy().MaxAttempts (4).
	MaxAttempts int
	// MaxDelay caps SDK v2 retry backoff. Zero defaults to
	// transport.DefaultRetryPolicy().MaxDelay (8s).
	MaxDelay time.Duration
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
	"anthropic.claude-sonnet-4-20250514-v1:0": {
		Provider:          Name,
		Model:             "anthropic.claude-sonnet-4-20250514-v1:0",
		ContextWindow:     200000,
		MaxOutputTokens:   64000,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: true,
		EffortLevels:      []string{"low", "medium", "high"},
	},
	"anthropic.claude-opus-4-20250514-v1:0": {
		Provider:          Name,
		Model:             "anthropic.claude-opus-4-20250514-v1:0",
		ContextWindow:     200000,
		MaxOutputTokens:   32000,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: true,
		EffortLevels:      []string{"low", "medium", "high"},
	},
	"anthropic.claude-haiku-4-5-20251001-v1:0": {
		Provider:          Name,
		Model:             "anthropic.claude-haiku-4-5-20251001-v1:0",
		ContextWindow:     200000,
		MaxOutputTokens:   8192,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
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
// entries return their exact capability; cross-region and global inference
// profiles (us., eu., apac., global.) inherit their normalized model's
// capability when present in the catalogue.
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
// model or cross-region / global inference profile ID.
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

// Adapter implements llm.Provider and llm.BatchProvider for AWS Bedrock.
type Adapter struct {
	region          string
	endpoint        string
	bedrockEndpoint string
	s3Endpoint      string
	resolve         func() (credentials.Secret, error)
	cfg             Config
	now             func() time.Time

	gateTransport *attemptGateRoundTripper
	httpClient    *http.Client
	maxAttempts   int
	maxDelay      time.Duration

	clientsMu     sync.Mutex
	runtimeClient *bedrockruntime.Client
	bedrockClient *bedrock.Client
	s3Client      *s3.Client
	bearerActive  bool
}

// New constructs a Bedrock adapter for region using AWS SDK v2.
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
	bedrockEndpoint := strings.TrimRight(strings.TrimSpace(cfg.BedrockEndpoint), "/")
	s3Endpoint := strings.TrimRight(strings.TrimSpace(cfg.S3Endpoint), "/")
	now := cfg.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}

	defRetry := transport.DefaultRetryPolicy()
	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defRetry.MaxAttempts
	}
	maxDelay := cfg.MaxDelay
	if maxDelay <= 0 {
		maxDelay = defRetry.MaxDelay
	}

	var baseRT http.RoundTripper = http.DefaultTransport
	if cfg.HTTPClient != nil && cfg.HTTPClient.Transport != nil {
		baseRT = cfg.HTTPClient.Transport
	}

	a := &Adapter{
		region:          region,
		endpoint:        endpoint,
		bedrockEndpoint: bedrockEndpoint,
		s3Endpoint:      s3Endpoint,
		resolve:         resolve,
		cfg:             cfg,
		now:             now,
		maxAttempts:     maxAttempts,
		maxDelay:        maxDelay,
	}
	a.gateTransport = &attemptGateRoundTripper{
		base:        baseRT,
		bearerToken: a.resolveBearerToken,
	}
	a.httpClient = &http.Client{
		Transport: a.gateTransport,
	}
	if cfg.HTTPClient != nil {
		a.httpClient.CheckRedirect = cfg.HTTPClient.CheckRedirect
		a.httpClient.Jar = cfg.HTTPClient.Jar
		a.httpClient.Timeout = cfg.HTTPClient.Timeout
	}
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

// AttemptGateSupported declares that every outbound Bedrock SDK v2 HTTP
// attempt, including retries, passes through attemptGateRoundTripper.
func (a *Adapter) AttemptGateSupported() bool { return a != nil && a.gateTransport != nil }

// RejectionUnbilled answers budget.UnbilledRejector for Bedrock HTTP errors
// guaranteed to have been rejected before inference billing.
func (*Adapter) RejectionUnbilled(status int) bool {
	switch status {
	case http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusTooManyRequests,
		http.StatusServiceUnavailable:
		return true
	default:
		return false
	}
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

func (a *Adapter) resolveBearerToken() (string, bool, error) {
	if a.resolve != nil {
		secret, err := a.resolve()
		if err != nil {
			return "", false, err
		}
		if secret.Present() && secret.Source() == "AWS_BEARER_TOKEN_BEDROCK" {
			token, err := secret.Reveal()
			if err != nil {
				return "", false, err
			}
			if strings.TrimSpace(token) != "" {
				return strings.TrimSpace(token), true, nil
			}
		}
	}
	if bearer := strings.TrimSpace(os.Getenv("AWS_BEARER_TOKEN_BEDROCK")); bearer != "" {
		return bearer, true, nil
	}
	return "", false, nil
}

func (a *Adapter) ensureClients(ctx context.Context) (*bedrockruntime.Client, *bedrock.Client, *s3.Client, error) {
	_, hasBearer, err := a.resolveBearerToken()
	if err != nil {
		return nil, nil, nil, err
	}

	a.clientsMu.Lock()
	defer a.clientsMu.Unlock()

	if a.runtimeClient != nil && a.bedrockClient != nil && a.s3Client != nil && a.bearerActive == hasBearer {
		return a.runtimeClient, a.bedrockClient, a.s3Client, nil
	}

	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(a.region),
		awsconfig.WithHTTPClient(a.httpClient),
		awsconfig.WithRetryer(func() aws.Retryer {
			return a.newRetryer()
		}),
	}
	if hasBearer {
		opts = append(opts, awsconfig.WithCredentialsProvider(aws.AnonymousCredentials{}))
	} else if strings.TrimSpace(a.cfg.AccessKeyID) != "" && strings.TrimSpace(a.cfg.SecretAccessKey) != "" {
		opts = append(opts, awsconfig.WithCredentialsProvider(
			awscreds.NewStaticCredentialsProvider(
				strings.TrimSpace(a.cfg.AccessKeyID),
				strings.TrimSpace(a.cfg.SecretAccessKey),
				strings.TrimSpace(a.cfg.SessionToken),
			),
		))
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("bedrock: load AWS SDK v2 config: %w", err)
	}

	var rtOpts []func(*bedrockruntime.Options)
	if a.endpoint != "" {
		rtOpts = append(rtOpts, func(o *bedrockruntime.Options) {
			o.BaseEndpoint = aws.String(a.endpoint)
		})
	}
	var brOpts []func(*bedrock.Options)
	if a.bedrockEndpoint != "" {
		brOpts = append(brOpts, func(o *bedrock.Options) {
			o.BaseEndpoint = aws.String(a.bedrockEndpoint)
		})
	}
	var s3Opts []func(*s3.Options)
	if a.s3Endpoint != "" {
		s3Opts = append(s3Opts, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(a.s3Endpoint)
			o.UsePathStyle = true
		})
	}

	a.runtimeClient = bedrockruntime.NewFromConfig(awsCfg, rtOpts...)
	a.bedrockClient = bedrock.NewFromConfig(awsCfg, brOpts...)
	a.s3Client = s3.NewFromConfig(awsCfg, s3Opts...)
	a.bearerActive = hasBearer
	return a.runtimeClient, a.bedrockClient, a.s3Client, nil
}

func (a *Adapter) newRetryer() aws.Retryer {
	std := retry.NewStandard(func(o *retry.StandardOptions) {
		o.MaxAttempts = a.maxAttempts
		o.MaxBackoff = a.maxDelay
		o.Retryables = append([]retry.IsErrorRetryable{nonRetryableAttemptGate{}}, o.Retryables...)
	})
	return std
}

// --- AttemptGate RoundTripper bridge ---

type attemptCounterKey struct{}

func withAttemptCounter(ctx context.Context) context.Context {
	return context.WithValue(ctx, attemptCounterKey{}, &atomic.Int32{})
}

func nextAttemptNumber(ctx context.Context) int {
	if c, ok := ctx.Value(attemptCounterKey{}).(*atomic.Int32); ok && c != nil {
		return int(c.Add(1))
	}
	return 1
}

type attemptGateError struct {
	err error
}

func (e *attemptGateError) Error() string { return e.err.Error() }
func (e *attemptGateError) Unwrap() error { return e.err }

type nonRetryableAttemptGate struct{}

func (nonRetryableAttemptGate) IsErrorRetryable(err error) aws.Ternary {
	var gateErr *attemptGateError
	if errors.As(err, &gateErr) {
		return aws.FalseTernary
	}
	return aws.UnknownTernary
}

type attemptGateRoundTripper struct {
	base        http.RoundTripper
	bearerToken func() (string, bool, error)
}

func (rt *attemptGateRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if rt.bearerToken != nil {
		token, ok, err := rt.bearerToken()
		if err != nil {
			return nil, &attemptGateError{err: err}
		}
		if ok {
			req = req.Clone(ctx)
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}

	gate := transport.AttemptGateFromContext(ctx)
	var finish func(transport.AttemptResult) error
	if gate != nil {
		reqBytes := 0
		if req.ContentLength > 0 {
			reqBytes = int(req.ContentLength)
		}
		info := transport.AttemptInfo{
			Provider:     Name,
			Method:       req.Method,
			Path:         req.URL.Path,
			Number:       nextAttemptNumber(ctx),
			RequestBytes: reqBytes,
		}
		var err error
		finish, err = gate(ctx, info)
		if err != nil {
			return nil, &attemptGateError{err: fmt.Errorf("bedrock: attempt admission: %w", err)}
		}
	}

	resp, err := rt.base.RoundTrip(req)

	if finish != nil {
		res := transport.AttemptResult{State: transport.AttemptUnknown}
		if err == nil && resp != nil {
			res.Status = resp.StatusCode
			res.RequestID = resp.Header.Get("x-amzn-requestid")
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				res.State = transport.AttemptAccepted
			} else {
				res.State = transport.AttemptRejected
			}
		}
		if finErr := finish(res); finErr != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, &attemptGateError{err: fmt.Errorf("bedrock: attempt accounting: %w", finErr)}
		}
	}
	return resp, err
}

// --- ConverseStream request mapping & streaming ---

// Stream begins a streaming Bedrock Runtime ConverseStream invocation for req.
func (a *Adapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	cap, ok := a.Capability(req.Model)
	if !ok {
		return nil, fmt.Errorf("bedrock: unknown or invalid model %q (built-in: %v)", req.Model, Models())
	}
	if err := cap.Validate(req); err != nil {
		return nil, err
	}

	rtClient, _, _, err := a.ensureClients(ctx)
	if err != nil {
		return nil, err
	}

	maxTokens := a.AppliedMaxTokens(req)
	input, err := buildConverseStreamInput(req, maxTokens)
	if err != nil {
		return nil, fmt.Errorf("bedrock: encode request: %w", err)
	}

	out, err := rtClient.ConverseStream(withAttemptCounter(ctx), input)
	if err != nil {
		return nil, err
	}

	return &converseStream{
		stream:           out.GetStream(),
		model:            req.Model,
		serviceTier:      req.ServiceTier,
		maxTokensApplied: maxTokens,
		toolCalls:        map[int]*pendingToolCall{},
	}, nil
}

func buildConverseStreamInput(req llm.Request, maxTokens int) (*bedrockruntime.ConverseStreamInput, error) {
	msgs := make([]types.Message, 0, len(req.Messages))
	for _, m := range req.Messages {
		if m.Role == llm.RoleSystem {
			continue
		}
		role := types.ConversationRoleUser
		if m.Role == llm.RoleAssistant {
			role = types.ConversationRoleAssistant
		}
		var blocks []types.ContentBlock
		for _, blk := range m.Content {
			switch b := blk.(type) {
			case llm.TextBlock:
				blocks = append(blocks, &types.ContentBlockMemberText{Value: b.Text})
			case llm.ReasoningBlock:
				blocks = append(blocks, &types.ContentBlockMemberReasoningContent{
					Value: &types.ReasoningContentBlockMemberReasoningText{
						Value: types.ReasoningTextBlock{
							Text:      aws.String(b.Text),
							Signature: optionalString(b.Signature),
						},
					},
				})
			case llm.ToolCallBlock:
				var inputMap any = map[string]any{}
				if len(b.Arguments) > 0 {
					_ = json.Unmarshal(b.Arguments, &inputMap)
				}
				blocks = append(blocks, &types.ContentBlockMemberToolUse{
					Value: types.ToolUseBlock{
						ToolUseId: aws.String(string(b.ID)),
						Name:      aws.String(b.Name),
						Input:     document.NewLazyDocument(inputMap),
					},
				})
			case llm.ToolResultBlock:
				var content []types.ToolResultContentBlock
				for _, tb := range b.Content {
					switch t := tb.(type) {
					case llm.TextBlock:
						content = append(content, &types.ToolResultContentBlockMemberText{Value: t.Text})
					case llm.ImageBlock:
						if fmtImg, ok := mapImageFormat(t.MediaType); ok {
							content = append(content, &types.ToolResultContentBlockMemberImage{
								Value: types.ImageBlock{
									Format: fmtImg,
									Source: &types.ImageSourceMemberBytes{Value: t.Data},
								},
							})
						}
					}
				}
				status := types.ToolResultStatusSuccess
				if b.IsError {
					status = types.ToolResultStatusError
				}
				blocks = append(blocks, &types.ContentBlockMemberToolResult{
					Value: types.ToolResultBlock{
						ToolUseId: aws.String(string(b.ToolCallID)),
						Content:   content,
						Status:    status,
					},
				})
			case llm.ImageBlock:
				fmtImg, ok := mapImageFormat(b.MediaType)
				if !ok {
					return nil, fmt.Errorf("unsupported image media type %q", b.MediaType)
				}
				blocks = append(blocks, &types.ContentBlockMemberImage{
					Value: types.ImageBlock{
						Format: fmtImg,
						Source: &types.ImageSourceMemberBytes{Value: b.Data},
					},
				})
			}
		}
		if len(blocks) == 0 {
			blocks = append(blocks, &types.ContentBlockMemberText{Value: ""})
		}
		msgs = append(msgs, types.Message{
			Role:    role,
			Content: blocks,
		})
	}

	infCfg := &types.InferenceConfiguration{
		MaxTokens: aws.Int32(int32(maxTokens)),
	}
	if req.Temperature != nil {
		infCfg.Temperature = aws.Float32(float32(*req.Temperature))
	}
	if req.TopP != nil {
		infCfg.TopP = aws.Float32(float32(*req.TopP))
	}
	if len(req.Stop) > 0 {
		infCfg.StopSequences = req.Stop
	}

	in := &bedrockruntime.ConverseStreamInput{
		ModelId:         aws.String(req.Model),
		Messages:        msgs,
		InferenceConfig: infCfg,
	}

	if req.System != "" {
		in.System = []types.SystemContentBlock{
			&types.SystemContentBlockMemberText{Value: req.System},
		}
	}

	if len(req.Tools) > 0 && !req.NoToolCalls {
		tools := make([]types.Tool, 0, len(req.Tools))
		for _, t := range req.Tools {
			var schemaObj any = map[string]any{"type": "object", "properties": map[string]any{}}
			if len(t.InputSchema) > 0 {
				if err := json.Unmarshal(t.InputSchema, &schemaObj); err != nil {
					return nil, fmt.Errorf("invalid tool schema for %q: %w", t.Name, err)
				}
			}
			tools = append(tools, &types.ToolMemberToolSpec{
				Value: types.ToolSpecification{
					Name:        aws.String(t.Name),
					Description: optionalString(t.Description),
					InputSchema: &types.ToolInputSchemaMemberJson{
						Value: document.NewLazyDocument(schemaObj),
					},
				},
			})
		}
		in.ToolConfig = &types.ToolConfiguration{Tools: tools}
	}

	if tier, ok, err := mapServiceTier(req.ServiceTier); err != nil {
		return nil, err
	} else if ok {
		in.ServiceTier = &types.ServiceTier{Type: tier}
	}

	additional := buildAdditionalModelRequestFields(req, maxTokens)
	if len(additional) > 0 {
		in.AdditionalModelRequestFields = document.NewLazyDocument(additional)
	}

	return in, nil
}

func mapServiceTier(tier string) (types.ServiceTierType, bool, error) {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "", llm.ServiceTierStandard, "default":
		return "", false, nil
	case llm.ServiceTierFlex:
		return types.ServiceTierTypeFlex, true, nil
	case llm.ServiceTierPriority:
		return types.ServiceTierTypePriority, true, nil
	default:
		return "", false, fmt.Errorf("unsupported ConverseStream service tier %q", tier)
	}
}

func mapImageFormat(mediaType string) (types.ImageFormat, bool) {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/png":
		return types.ImageFormatPng, true
	case "image/jpeg", "image/jpg":
		return types.ImageFormatJpeg, true
	case "image/gif":
		return types.ImageFormatGif, true
	case "image/webp":
		return types.ImageFormatWebp, true
	default:
		return "", false
	}
}

func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}

func thinkingBudgetForEffort(effort string, maxTokens int) int {
	var target int
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low":
		target = 1024
	case "medium":
		target = 4096
	case "high":
		target = 16384
	case "xhigh", "max":
		target = 32768
	default:
		target = 4096
	}
	if maxTokens > 1024 && target >= maxTokens {
		target = maxTokens - 1
	}
	return target
}

func buildAdditionalModelRequestFields(req llm.Request, maxTokens int) map[string]any {
	fields := make(map[string]any)
	if req.TopK != nil {
		fields["top_k"] = *req.TopK
	}
	if req.Effort != "" {
		fields["output_config"] = map[string]any{"effort": req.Effort}
		fields["thinking"] = map[string]any{
			"type":          "enabled",
			"budget_tokens": thinkingBudgetForEffort(req.Effort, maxTokens),
		}
	}
	return fields
}

// --- ConverseStream response decoder ---

type pendingToolCall struct {
	id   string
	name string
	args strings.Builder
}

type converseStream struct {
	stream           *bedrockruntime.ConverseStreamEventStream
	model            string
	serviceTier      string
	maxTokensApplied int

	textBuf      strings.Builder
	reasoningBuf strings.Builder
	reasoningSig string
	toolCalls    map[int]*pendingToolCall
	toolOrder    []int
	usage        llm.Usage
	hasUsage     bool
	stopReason   llm.StopReason
	emittedDone  bool
	done         bool
	err          error
}

func (s *converseStream) Next() (llm.Chunk, error) {
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	events := s.stream.Events()
	for {
		ev, ok := <-events
		if !ok {
			if err := s.stream.Err(); err != nil {
				s.err = err
				s.done = true
				return llm.Chunk{}, err
			}
			if !s.emittedDone {
				s.emittedDone = true
				s.done = true
				return llm.Chunk{Kind: llm.ChunkDone}, nil
			}
			s.done = true
			return llm.Chunk{}, io.EOF
		}

		switch v := ev.(type) {
		case *types.ConverseStreamOutputMemberContentBlockStart:
			idx := int(aws.ToInt32(v.Value.ContentBlockIndex))
			if start, ok := v.Value.Start.(*types.ContentBlockStartMemberToolUse); ok {
				id := aws.ToString(start.Value.ToolUseId)
				name := aws.ToString(start.Value.Name)
				tc := &pendingToolCall{id: id, name: name}
				s.toolCalls[idx] = tc
				s.toolOrder = append(s.toolOrder, idx)
				return llm.Chunk{
					Kind:       llm.ChunkToolCallStart,
					BlockIndex: idx,
					ToolCallID: llm.CallID(id),
					ToolName:   name,
				}, nil
			}
		case *types.ConverseStreamOutputMemberContentBlockDelta:
			idx := int(aws.ToInt32(v.Value.ContentBlockIndex))
			switch d := v.Value.Delta.(type) {
			case *types.ContentBlockDeltaMemberText:
				s.textBuf.WriteString(d.Value)
				return llm.Chunk{Kind: llm.ChunkText, BlockIndex: idx, Text: d.Value}, nil
			case *types.ContentBlockDeltaMemberReasoningContent:
				switch rd := d.Value.(type) {
				case *types.ReasoningContentBlockDeltaMemberText:
					s.reasoningBuf.WriteString(rd.Value)
					return llm.Chunk{Kind: llm.ChunkReasoning, BlockIndex: idx, Text: rd.Value}, nil
				case *types.ReasoningContentBlockDeltaMemberSignature:
					s.reasoningSig += rd.Value
				}
			case *types.ContentBlockDeltaMemberToolUse:
				if tc, ok := s.toolCalls[idx]; ok {
					partial := aws.ToString(d.Value.Input)
					tc.args.WriteString(partial)
					return llm.Chunk{
						Kind:         llm.ChunkToolCallDelta,
						BlockIndex:   idx,
						ToolCallID:   llm.CallID(tc.id),
						ToolName:     tc.name,
						ArgumentsRaw: partial,
					}, nil
				}
			}
		case *types.ConverseStreamOutputMemberMessageStop:
			s.stopReason = mapConverseStopReason(v.Value.StopReason)
		case *types.ConverseStreamOutputMemberMetadata:
			if v.Value.Usage != nil {
				s.usage.InputTokens = int(aws.ToInt32(v.Value.Usage.InputTokens))
				s.usage.OutputTokens = int(aws.ToInt32(v.Value.Usage.OutputTokens))
				s.usage.CacheReadTokens = int(aws.ToInt32(v.Value.Usage.CacheReadInputTokens))
				s.usage.CacheWriteTokens = int(aws.ToInt32(v.Value.Usage.CacheWriteInputTokens))
				s.hasUsage = true
			}
		}
	}
}

// UsageSoFar implements llm.UsageReporter so budget.Provider can tighten
// retained reservations when a stream terminates early.
func (s *converseStream) UsageSoFar() (llm.Usage, bool) {
	if !s.hasUsage {
		return llm.Usage{}, false
	}
	u := s.usage
	u.InputTokens += u.CacheReadTokens + u.CacheWriteTokens
	u.ServiceTier = s.serviceTier
	return u, true
}

func mapConverseStopReason(r types.StopReason) llm.StopReason {
	switch r {
	case types.StopReasonEndTurn, types.StopReasonStopSequence:
		return llm.StopEndTurn
	case types.StopReasonToolUse:
		return llm.StopToolUse
	case types.StopReasonMaxTokens:
		return llm.StopMaxTokens
	case types.StopReasonGuardrailIntervened, types.StopReasonContentFiltered:
		return llm.StopRefusal
	default:
		return llm.StopOther
	}
}

func (s *converseStream) Response() (llm.Response, error) {
	if s.err != nil {
		return llm.Response{}, s.err
	}
	var content []llm.ContentBlock
	if s.reasoningBuf.Len() > 0 {
		content = append(content, llm.ReasoningBlock{
			Text:      s.reasoningBuf.String(),
			Signature: s.reasoningSig,
		})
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
	// Bedrock Converse inputTokens counts uncached input tokens; llm.Usage.InputTokens
	// is the whole prompt (uncached + cache read + cache write).
	usage := s.usage
	usage.InputTokens += usage.CacheReadTokens + usage.CacheWriteTokens
	usage.ServiceTier = s.serviceTier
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

func (s *converseStream) Close() error {
	if s.stream == nil {
		return nil
	}
	return s.stream.Close()
}
