package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/labs"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

//go:embed protocol_schema.json
var embeddedProtocolSchemaJSON []byte

// ProtocolSchema is the shape of protocol_schema.json, the one copy of the
// protocol contract: this package embeds it and bench/mh/pool.py reads the
// same file, so Go and Python derive their required protocol and provenance
// keys from one source.
type ProtocolSchema struct {
	ProtocolSchemaVersion int      `json:"protocol_schema_version"`
	ProtocolKeys          []string `json:"protocol_keys"`
	ProvenanceKeys        []string `json:"provenance_keys"`
}

var sharedProtocolSchema = mustLoadProtocolSchema()

func mustLoadProtocolSchema() ProtocolSchema {
	var s ProtocolSchema
	if err := json.Unmarshal(embeddedProtocolSchemaJSON, &s); err != nil {
		panic(fmt.Sprintf("manvibench: parse embedded protocol_schema.json: %v", err))
	}
	if s.ProtocolSchemaVersion < 1 {
		panic(fmt.Sprintf("manvibench: invalid protocol_schema_version %d", s.ProtocolSchemaVersion))
	}
	if len(s.ProtocolKeys) == 0 {
		panic("manvibench: embedded protocol_schema.json has no protocol_keys")
	}
	return s
}

// ValidateProtocol verifies that a protocol map satisfies the embedded shared
// protocol schema contract before any episode or summary JSON is written.
func ValidateProtocol(protocol map[string]any) error {
	if protocol == nil {
		return fmt.Errorf("protocol map is nil")
	}
	rawVer, hasVer := protocol["protocol_schema_version"]
	if !hasVer {
		return fmt.Errorf("protocol missing required key %q", "protocol_schema_version")
	}
	var gotVer int
	switch v := rawVer.(type) {
	case int:
		gotVer = v
	case float64:
		gotVer = int(v)
		if float64(gotVer) != v {
			return fmt.Errorf("protocol_schema_version must be integer %d, got %v", sharedProtocolSchema.ProtocolSchemaVersion, rawVer)
		}
	default:
		return fmt.Errorf("protocol_schema_version must be integer %d, got %T", sharedProtocolSchema.ProtocolSchemaVersion, rawVer)
	}
	if gotVer != sharedProtocolSchema.ProtocolSchemaVersion {
		return fmt.Errorf("protocol_schema_version = %d, want %d", gotVer, sharedProtocolSchema.ProtocolSchemaVersion)
	}

	var missing []string
	for _, k := range sharedProtocolSchema.ProtocolKeys {
		if _, ok := protocol[k]; !ok {
			missing = append(missing, k)
		}
	}
	for _, k := range sharedProtocolSchema.ProvenanceKeys {
		if _, ok := protocol[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("protocol missing required schema key(s): %s", strings.Join(missing, ", "))
	}
	for _, k := range []string{"strict_tool_decoding", "provider_credentials_forwarded"} {
		if _, ok := protocol[k].(bool); !ok {
			return fmt.Errorf("protocol key %q must be bool, got %T", k, protocol[k])
		}
	}
	if rawDigest := protocol["task_set_digest"]; rawDigest != nil {
		s, ok := rawDigest.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return fmt.Errorf("protocol key %q must be a non-empty string or nil, got %#v", "task_set_digest", rawDigest)
		}
	}
	if rawRep := protocol["repeat_count"]; rawRep != nil {
		var rep int
		switch v := rawRep.(type) {
		case int:
			rep = v
		case float64:
			rep = int(v)
			if float64(rep) != v {
				return fmt.Errorf("protocol key %q must be a positive integer or nil, got %v", "repeat_count", rawRep)
			}
		default:
			return fmt.Errorf("protocol key %q must be a positive integer or nil, got %T", "repeat_count", rawRep)
		}
		if rep < 1 {
			return fmt.Errorf("protocol key %q must be >= 1, got %d", "repeat_count", rep)
		}
	}
	if isLocalProtocol(protocol) {
		for _, k := range []string{"local_runtime", "local_base_url", "local_base_url_class", "local_server_version"} {
			v, ok := protocol[k].(string)
			if !ok || strings.TrimSpace(v) == "" {
				return fmt.Errorf("local-provider protocol key %q must be a non-empty string, got %#v", k, protocol[k])
			}
		}
	}
	return nil
}

// isLocalProtocol reports whether a protocol map represents a local-provider
// run (no hosted env_api_provider recorded).
func isLocalProtocol(protocol map[string]any) bool {
	if protocol == nil {
		return false
	}
	if apiProv, ok := protocol["env_api_provider"].(string); ok && strings.TrimSpace(apiProv) != "" {
		return false
	}
	return true
}

const (
	defaultAnthropicEndpoint = "https://api.anthropic.com"
	maxOllamaVersionBytes    = 64 * 1024
)

// buildProtocol constructs the episode/summary protocol map with all
// PROTOCOL_KEYS and PROVENANCE_KEYS defined in the shared protocol_schema.json
// contract, plus protocol_schema_version and manvibench metadata.
//
// Local vs hosted serving semantics match bench/mh/runtime.py:serving_env:
//   - For local models, env_node / env_gpu / env_platform / env_ollama_version
//     identify the serving hardware and env_api_provider / env_api_endpoint are nil.
//   - For hosted/API models, env_api_provider / env_api_endpoint identify the
//     serving side and env_node / env_gpu / env_platform / env_ollama_version are
//     nil so identical remote runs launched from different client hosts pool cleanly.
//   - env_client_node is always recorded as provenance and is NOT a pooling key.
//
// TaskSetDigest returns the canonical SHA-256 hex digest of the sorted, unique,
// non-empty task IDs joined by "\n". Returns "" when taskIDs contains no
// non-empty entries. Matches bench/mh/pool.py:task_set_digest byte-for-byte.
func TaskSetDigest(taskIDs []string) string {
	seen := make(map[string]struct{}, len(taskIDs))
	uniq := make([]string, 0, len(taskIDs))
	for _, raw := range taskIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			uniq = append(uniq, id)
		}
	}
	if len(uniq) == 0 {
		return ""
	}
	sort.Strings(uniq)
	sum := sha256.Sum256([]byte(strings.Join(uniq, "\n")))
	return hex.EncodeToString(sum[:])
}

func buildProtocol(
	ctx context.Context,
	cfg RunnerConfig,
	reg *flags.Registry,
	providerName string,
	maxSteps int,
	allowUncontained bool,
	strictToolDecoding bool,
	extProv ExternalSuiteProvenance,
	resolvedLocal resolvedLocalEndpoint,
	taskIDs []string,
) map[string]any {
	hostNode, _ := os.Hostname()
	var clientNode any
	if strings.TrimSpace(hostNode) != "" {
		clientNode = hostNode
	}

	var (
		numCtx      any
		numPredict  any
		temperature any
		topP        any
	)

	if cfg.NumCtx > 0 {
		numCtx = cfg.NumCtx
	}
	if cfg.NumPredict > 0 {
		numPredict = cfg.NumPredict
	}
	if cfg.Temperature != nil {
		temperature = *cfg.Temperature
	}
	if cfg.TopP != nil {
		topP = *cfg.TopP
	}

	if providerName == local.Name && reg != nil {
		if localCfg, err := harnessrun.DefaultLocalConfig(reg); err == nil {
			if numCtx == nil {
				if localCfg.ContextWindow > 0 {
					numCtx = localCfg.ContextWindow
				} else {
					numCtx = local.DefaultContextWindow
				}
			}
			if numPredict == nil {
				if localCfg.MaxOutputTokens > 0 {
					numPredict = localCfg.MaxOutputTokens
				} else {
					numPredict = local.DefaultMaxOutputTokens
				}
			}
			if temperature == nil && localCfg.Temperature != nil {
				temperature = *localCfg.Temperature
			}
			if topP == nil && localCfg.TopP != nil {
				topP = *localCfg.TopP
			}
		}
	}

	var (
		envNode          any
		envGPU           any
		envPlatform      any
		envOllamaVersion any
		envAPIProvider   any
		envAPIEndpoint   any
	)

	if providerName == local.Name {
		envNode = clientNode
		if override := strings.TrimSpace(cfg.EnvNode); override != "" {
			envNode = override
		}
		envPlatform = runtime.GOOS + "/" + runtime.GOARCH
		if gpu := detectLocalGPU(ctx); gpu != "" {
			envGPU = gpu
		}
		baseURL := strings.TrimSpace(resolvedLocal.BaseURL)
		if baseURL == "" {
			baseURL = strings.TrimSpace(cfg.BaseURL)
		}
		if baseURL == "" && reg != nil {
			baseURL, _, _ = reg.String(flags.LLMLocalBaseURL)
		}
		switch resolvedLocal.Runtime {
		case local.RuntimeOllama:
			if v := strings.TrimSpace(resolvedLocal.Version); v != "" && v != unversionedServerVersion {
				envOllamaVersion = v
			} else if ver := queryOllamaVersion(ctx, baseURL); ver != "" {
				envOllamaVersion = ver
			}
		case "":
			if ver := queryOllamaVersion(ctx, baseURL); ver != "" {
				envOllamaVersion = ver
			}
		}
	} else {
		if providerName != "" {
			envAPIProvider = providerName
		}
		if ep := resolveAPIEndpoint(providerName, cfg.BaseURL, reg); ep != "" {
			envAPIEndpoint = ep
		}
	}

	var reasoningEffort any
	if strings.TrimSpace(cfg.Effort) != "" {
		reasoningEffort = cfg.Effort
	}

	var (
		externalSuite        any
		externalSuiteVersion any
		externalSplitID      any
	)
	if extProv.Suite != "" {
		externalSuite = extProv.Suite
	}
	if extProv.SuiteVersion != "" {
		externalSuiteVersion = extProv.SuiteVersion
	}
	if extProv.SplitID != "" {
		externalSplitID = extProv.SplitID
	}

	var taskSetDigest any
	effectiveTasks := taskIDs
	if len(effectiveTasks) == 0 {
		effectiveTasks = cfg.Tasks
	}
	if d := TaskSetDigest(effectiveTasks); d != "" {
		taskSetDigest = d
	}

	var repeatCount any
	if cfg.Repeat > 0 {
		repeatCount = cfg.Repeat
	}

	protocol := map[string]any{
		"protocol_schema_version": sharedProtocolSchema.ProtocolSchemaVersion,
		"runner":                  "manvibench",
		"max_steps":               maxSteps,
		"max_wall":                int(cfg.Timeout.Seconds()),
		"num_ctx":                 numCtx,
		"num_predict":             numPredict,
		"temperature":             temperature,
		"top_p":                   topP,
		"think":                   cfg.Think,
		"reasoning_effort":        reasoningEffort,
		"share_gpu":               cfg.ShareGPU,
		"concurrency":             1,
		"shell_env":               "scrubbed",
		"strict_tool_decoding":    strictToolDecoding,
		// The manvi-cli arm overwrites both under --forward-provider-credentials
		// (stampCredentialForwarding); everywhere else nothing is forwarded.
		"provider_credentials_forwarded": false,
		"forwarded_env_names":            nil,
		"local_runtime":                  nil,
		"local_base_url":                 nil,
		"local_base_url_class":           nil,
		"local_server_version":           nil,
		"env_node":                       envNode,
		"env_gpu":                        envGPU,
		"env_platform":                   envPlatform,
		"env_ollama_version":             envOllamaVersion,
		"env_api_provider":               envAPIProvider,
		"env_api_endpoint":               envAPIEndpoint,
		"external_suite":                 externalSuite,
		"external_suite_version":         externalSuiteVersion,
		"external_split_id":              externalSplitID,
		"task_set_digest":                taskSetDigest,
		"repeat_count":                   repeatCount,
		"env_client_node":                clientNode,
		"containment":                    !allowUncontained,
	}
	// Stamped only when used, so earlier cells keep comparing equal.
	if cfg.AllowUncontainedPeers && !allowUncontained {
		protocol["uncontained_peers"] = true
	}
	return protocol
}

func resolveAPIEndpoint(providerName, baseURLOverride string, reg *flags.Registry) string {
	if s := strings.TrimSpace(baseURLOverride); s != "" {
		return s
	}
	switch providerName {
	case anthropic.Name:
		if s := strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL")); s != "" {
			return s
		}
		return defaultAnthropicEndpoint
	case xai.Name:
		if reg != nil {
			if s, _, err := reg.String(flags.LLMXAIBaseURL); err == nil && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return "https://api.x.ai/v1"
	case gemini.Name:
		if reg != nil {
			if s, _, err := reg.String(flags.LLMGeminiBaseURL); err == nil && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return "https://generativelanguage.googleapis.com"
	case bedrock.Name:
		region := bedrock.DefaultRegion
		if reg != nil {
			if r, _, err := reg.String(harnessrun.BedrockRegionKey); err == nil && strings.TrimSpace(r) != "" {
				region = strings.TrimSpace(r)
			}
		}
		return "bedrock://" + region
	case labs.Name:
		if s := strings.TrimSpace(os.Getenv(labs.SocketEnvVar)); s != "" {
			return s
		}
		return labs.DefaultSocketPath
	default:
		return providerName
	}
}

func detectLocalGPU(ctx context.Context) string {
	cmdCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "nvidia-smi", "--query-gpu=name", "--format=csv,noheader")
	// The probe is a child like any other: it gets this process's environment
	// minus the provider credentials, never the keys the harness holds for
	// its own adapter.
	cmd.Env = childenv.Inherit()
	out, err := cmd.Output()
	if err == nil {
		var names []string
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if s := strings.TrimSpace(line); s != "" {
				names = append(names, s)
			}
		}
		if len(names) > 0 {
			return strings.Join(names, ", ")
		}
	}
	if runtime.GOOS == "darwin" {
		return "apple-metal/" + runtime.GOARCH
	}
	return ""
}

func queryOllamaVersion(ctx context.Context, baseURL string) string {
	u := strings.TrimSpace(baseURL)
	if u == "" {
		return ""
	}
	u = strings.TrimRight(u, "/")
	u = strings.TrimSuffix(u, "/v1")
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u+"/api/version", nil)
	if err != nil {
		return ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOllamaVersionBytes))
	if err != nil {
		return ""
	}
	var body struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return ""
	}
	return strings.TrimSpace(body.Version)
}
