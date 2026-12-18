package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

const (
	maxLocalProbeBytes       = 256 * 1024
	shareGPUMaxPeers         = 1
	unversionedServerVersion = "unversioned"
)

// errLocalServerVersionRequired reports that a local server did not report a
// version and neither --local-server-version nor --allow-unversioned-server
// was supplied.
var errLocalServerVersionRequired = errors.New("local server version attestation required")

// resolveLocalServerVersion enforces fail-closed version attestation for local
// server runs: an explicit --local-server-version flag or probed version is
// recorded as-is, --allow-unversioned-server stamps "unversioned", and absent
// both the run is refused before any episodes execute.
func resolveLocalServerVersion(
	rt local.Runtime,
	baseURL string,
	probedVersion string,
	flagVersion string,
	allowUnversioned bool,
) (string, error) {
	flagVersion = strings.TrimSpace(flagVersion)
	probedVersion = strings.TrimSpace(probedVersion)
	if flagVersion != "" && allowUnversioned {
		return "", fmt.Errorf("cannot specify both --local-server-version (%q) and --allow-unversioned-server", flagVersion)
	}
	if flagVersion != "" {
		// The flag is for a server that reports no version. Where the server
		// does report one, a different flag value would overwrite a measured
		// version with a typed one, which is what attestation exists to stop.
		if probedVersion != "" && probedVersion != flagVersion {
			return "", fmt.Errorf("--local-server-version %q contradicts the version the %s server at %s reports (%q); drop the flag to record the reported version",
				flagVersion, string(rt), baseURL, probedVersion)
		}
		return flagVersion, nil
	}
	if probedVersion != "" {
		return probedVersion, nil
	}
	if allowUnversioned {
		return unversionedServerVersion, nil
	}
	rtLabel := string(rt)
	if rtLabel == "" {
		rtLabel = "local"
	}
	return "", fmt.Errorf(
		"%w: %s server at %s did not report a server version; pass --local-server-version <ver> to record it or --allow-unversioned-server to opt out (stamps %q)",
		errLocalServerVersionRequired, rtLabel, baseURL, unversionedServerVersion,
	)
}

// RunnerLease matches the lease files written by bench/mh/runtime.py so
// concurrent Python and Go benchmark runners coordinate local GPU residency.
type RunnerLease struct {
	PID     int    `json:"pid"`
	Model   string `json:"model"`
	Runner  string `json:"runner"`
	Started string `json:"started"`
}

func normalizeLocalRuntime(raw string) (local.Runtime, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "", nil
	case string(local.RuntimeOllama):
		return local.RuntimeOllama, nil
	case string(local.RuntimeVLLM):
		return local.RuntimeVLLM, nil
	case string(local.RuntimeLMStudio):
		return local.RuntimeLMStudio, nil
	default:
		return "", fmt.Errorf("unsupported --runtime %q (expected auto, ollama, vllm, or lm-studio)", raw)
	}
}

// Base-URL classes stamped as protocol.local_base_url_class, so cells served
// from this machine never pool with cells served from another one.
const (
	baseURLClassLoopback = "loopback"
	baseURLClassRemote   = "remote"
)

// errRemoteBaseURLRefused reports a local-provider base URL whose host is not
// loopback while --allow-remote-base-url is off.
var errRemoteBaseURLRefused = errors.New("refusing a non-loopback local server base URL")

// localBaseURLClass returns "loopback" for a URL whose host is localhost or an
// address in 127.0.0.0/8 or ::1, and "remote" for anything else, including a
// URL with no parseable host (it cannot be shown to be local).
func localBaseURLClass(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return baseURLClassRemote
	}
	host := u.Hostname()
	if host == "" {
		return baseURLClassRemote
	}
	if strings.EqualFold(host, "localhost") {
		return baseURLClassLoopback
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return baseURLClassLoopback
	}
	return baseURLClassRemote
}

// checkLocalBaseURL refuses a non-loopback local server unless allowRemote.
// The residency and sole-tenant checks query the server about what this
// machine has loaded; against another host they would vouch for the wrong one.
func checkLocalBaseURL(baseURL string, allowRemote bool) error {
	if localBaseURLClass(baseURL) == baseURLClassLoopback || allowRemote {
		return nil
	}
	return fmt.Errorf("%w %q: the residency and sole-tenant checks assume a server on this machine (127.0.0.0/8, ::1, localhost); pass --allow-remote-base-url to run against it anyway", errRemoteBaseURLRefused, baseURL)
}

// stampLocalEndpoint records the resolved local runtime, base URL and its
// loopback/remote class in the protocol block, so cells served by different
// runtimes or from different hosts are never pooled.
func stampLocalEndpoint(protocol map[string]any, resolved resolvedLocalEndpoint) {
	if resolved.BaseURL == "" {
		return
	}
	protocol["local_runtime"] = string(resolved.Runtime)
	protocol["local_base_url"] = resolved.BaseURL
	protocol["local_base_url_class"] = localBaseURLClass(resolved.BaseURL)
	if resolved.Version != "" {
		protocol["local_server_version"] = resolved.Version
	}
}

func defaultBaseURLForRuntime(rt local.Runtime) string {
	switch rt {
	case local.RuntimeOllama:
		return "http://127.0.0.1:11434/v1"
	case local.RuntimeVLLM:
		return local.DefaultBaseURL
	case local.RuntimeLMStudio:
		return "http://127.0.0.1:1234/v1"
	default:
		return local.DefaultBaseURL
	}
}

// CheckLocalResidency verifies that starting a local model run will not clash
// with another live benchmark runner holding a different local model and that
// the target local server is reachable and ready to serve model.
func CheckLocalResidency(ctx context.Context, resultsRoot, baseURL, model string, shareGPU bool) error {
	_, _, err := CheckLocalResidencyForRuntime(ctx, resultsRoot, baseURL, "", model, shareGPU)
	return err
}

// CheckLocalResidencyForRuntime performs cross-runner lease checks and
// runtime-specific reachability/residency verification, returning the resolved
// runtime and server version (when reported, e.g. Ollama).
func CheckLocalResidencyForRuntime(
	ctx context.Context,
	resultsRoot string,
	baseURL string,
	requestedRuntime local.Runtime,
	model string,
	shareGPU bool,
) (local.Runtime, string, error) {
	if resultsRoot != "" {
		if err := checkConflictingLeases(resultsRoot, model, os.Getpid()); err != nil {
			return "", "", err
		}
	}
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return "", "", fmt.Errorf("local server base URL is empty")
	}

	rt := requestedRuntime
	var version string
	if rt == "" {
		var err error
		rt, version, err = detectLocalRuntime(ctx, baseURL)
		if err != nil {
			return "", "", err
		}
	}

	switch rt {
	case local.RuntimeOllama:
		resident, err := queryOllamaResidentModels(ctx, baseURL)
		if err != nil {
			return "", "", fmt.Errorf("ollama server at %s is not reachable (/api/ps): %w", baseURL, err)
		}
		if version == "" {
			if v, ok := probeOllamaVersion(ctx, baseURL); ok {
				version = v
			}
		}
		var others []string
		for _, m := range resident {
			if m != "" && m != model {
				others = append(others, m)
			}
		}
		limit := 0
		if shareGPU {
			limit = shareGPUMaxPeers
		}
		if len(others) > limit {
			return "", "", fmt.Errorf("refusing to start local model %q: another local model is already resident (%s); unload it or pass --share-gpu",
				model, strings.Join(others, ", "))
		}
		return local.RuntimeOllama, version, nil

	case local.RuntimeVLLM:
		models, err := queryOpenAIModels(ctx, baseURL)
		if err != nil {
			return "", "", fmt.Errorf("vLLM server at %s is not reachable (/v1/models): %w", baseURL, err)
		}
		if model != "" && !slices.Contains(models, model) {
			return "", "", fmt.Errorf("vLLM server at %s does not serve model %q (available: %s)",
				baseURL, model, formatModelList(models))
		}
		if version == "" {
			if v, ok := probeVLLMVersion(ctx, baseURL); ok {
				version = v
			}
		}
		return local.RuntimeVLLM, version, nil

	case local.RuntimeLMStudio:
		lmsModels, err := queryLMStudioModels(ctx, baseURL)
		if err != nil {
			return "", "", fmt.Errorf("LM Studio server at %s is not reachable (/api/v1/models): %w", baseURL, err)
		}
		var loaded []string
		var others []string
		found := false
		isLoaded := false
		for _, m := range lmsModels {
			if m.Loaded {
				loaded = append(loaded, m.ID)
				if m.ID != "" && m.ID != model {
					others = append(others, m.ID)
				}
			}
			if m.ID == model {
				found = true
				if m.Loaded {
					isLoaded = true
				}
			}
		}
		if model != "" {
			if !found {
				return "", "", fmt.Errorf("LM Studio server at %s does not list model %q (loaded: %s)",
					baseURL, model, formatModelList(loaded))
			}
			if !isLoaded {
				return "", "", fmt.Errorf("LM Studio server at %s has model %q not loaded (loaded: %s)",
					baseURL, model, formatModelList(loaded))
			}
		}
		limit := 0
		if shareGPU {
			limit = shareGPUMaxPeers
		}
		if len(others) > limit {
			return "", "", fmt.Errorf("refusing to start local model %q: another local model is already resident (%s); unload it or pass --share-gpu",
				model, strings.Join(others, ", "))
		}
		return local.RuntimeLMStudio, version, nil

	default:
		models, err := queryOpenAIModels(ctx, baseURL)
		if err != nil {
			return "", "", fmt.Errorf("local server at %s is not reachable (/v1/models): %w", baseURL, err)
		}
		if model != "" && !slices.Contains(models, model) {
			return "", "", fmt.Errorf("local server at %s does not serve model %q (available: %s)",
				baseURL, model, formatModelList(models))
		}
		return rt, version, nil
	}
}

func detectLocalRuntime(ctx context.Context, baseURL string) (local.Runtime, string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	adapter := local.New(local.Config{
		BaseURL:          baseURL,
		SupportsTools:    true,
		DiscoveryTimeout: 5 * time.Second,
	}, nil)
	adapter.Client().Retry = transport.RetryPolicy{MaxAttempts: 1}

	srv, err := adapter.Survey(probeCtx, false)
	if err == nil {
		return srv.Runtime, srv.Version, nil
	}

	// If /v1/models returned an empty list or 404 (e.g. Ollama with no models
	// pulled, LM Studio native-only, or an Ollama /api/ps-only mock), probe the
	// runtime-native endpoints before failing.
	if v, ok := probeOllamaVersion(probeCtx, baseURL); ok {
		return local.RuntimeOllama, v, nil
	}
	if _, psErr := queryOllamaResidentModels(probeCtx, baseURL); psErr == nil {
		return local.RuntimeOllama, "", nil
	}
	if _, lmsErr := queryLMStudioModels(probeCtx, baseURL); lmsErr == nil {
		return local.RuntimeLMStudio, "", nil
	}
	if errors.Is(err, local.ErrNoModelsListed) {
		return local.RuntimeUnidentified, "", nil
	}
	return "", "", fmt.Errorf("local server at %s is not reachable: %w", baseURL, err)
}

func formatModelList(models []string) string {
	if len(models) == 0 {
		return "none"
	}
	return strings.Join(models, ", ")
}

// AcquireRunnerLease writes a runner-<pid>.lease.json file under resultsRoot
// and returns a release function.
func AcquireRunnerLease(resultsRoot, model string) (func(), error) {
	if resultsRoot == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(resultsRoot, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(resultsRoot, fmt.Sprintf("runner-%d.lease.json", os.Getpid()))
	lease := RunnerLease{
		PID:     os.Getpid(),
		Model:   model,
		Runner:  "manvibench",
		Started: time.Now().UTC().Format(time.RFC3339),
	}
	if err := WriteJSONAtomic(path, lease); err != nil {
		return nil, err
	}
	return func() {
		_ = os.Remove(path)
	}, nil
}

func checkConflictingLeases(resultsRoot, model string, selfPID int) error {
	entries, err := os.ReadDir(resultsRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var conflicts []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "runner-") || !strings.HasSuffix(name, ".lease.json") {
			continue
		}
		p := filepath.Join(resultsRoot, name)
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var lease RunnerLease
		if err := json.Unmarshal(raw, &lease); err != nil {
			continue
		}
		if lease.PID == 0 || lease.PID == selfPID {
			continue
		}
		if !pidAlive(lease.PID) {
			_ = os.Remove(p)
			continue
		}
		if lease.Model != "" && lease.Model != model {
			conflicts = append(conflicts, fmt.Sprintf("%s (pid %d)", lease.Model, lease.PID))
		}
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("refusing to start local model %q: another benchmark runner holds %s",
			model, strings.Join(conflicts, ", "))
	}
	return nil
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

func nativeRootURL(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	u = strings.TrimSuffix(u, "/v1")
	return strings.TrimRight(u, "/")
}

func openAIModelsURL(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(u, "/v1") {
		return u + "/models"
	}
	return u + "/v1/models"
}

func httpGetBounded(ctx context.Context, rawURL string) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, rawURL)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxLocalProbeBytes))
}

func probeOllamaVersion(ctx context.Context, baseURL string) (string, bool) {
	raw, err := httpGetBounded(ctx, nativeRootURL(baseURL)+"/api/version")
	if err != nil {
		return "", false
	}
	var body struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", false
	}
	v := strings.TrimSpace(body.Version)
	return v, v != ""
}

func probeVLLMVersion(ctx context.Context, baseURL string) (string, bool) {
	raw, err := httpGetBounded(ctx, nativeRootURL(baseURL)+"/version")
	if err != nil {
		return "", false
	}
	var body struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", false
	}
	v := strings.TrimSpace(body.Version)
	return v, v != ""
}

func queryOllamaResidentModels(ctx context.Context, baseURL string) ([]string, error) {
	raw, err := httpGetBounded(ctx, nativeRootURL(baseURL)+"/api/ps")
	if err != nil {
		return nil, err
	}
	var body struct {
		Models []struct {
			Name  string `json:"name"`
			Model string `json:"model"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("invalid /api/ps JSON: %w", err)
	}
	var out []string
	for _, m := range body.Models {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = strings.TrimSpace(m.Model)
		}
		if name != "" {
			out = append(out, name)
		}
	}
	return out, nil
}

func queryOpenAIModels(ctx context.Context, baseURL string) ([]string, error) {
	raw, err := httpGetBounded(ctx, openAIModelsURL(baseURL))
	if err != nil {
		return nil, err
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("invalid /v1/models JSON: %w", err)
	}
	out := make([]string, 0, len(body.Data))
	for _, m := range body.Data {
		if id := strings.TrimSpace(m.ID); id != "" {
			out = append(out, id)
		}
	}
	return out, nil
}

type lmStudioModel struct {
	ID     string
	Loaded bool
}

func queryLMStudioModels(ctx context.Context, baseURL string) ([]lmStudioModel, error) {
	raw, err := httpGetBounded(ctx, nativeRootURL(baseURL)+"/api/v1/models")
	if err != nil {
		return nil, err
	}
	var body struct {
		Models []struct {
			Key             string            `json:"key"`
			ID              string            `json:"id"`
			State           string            `json:"state"`
			LoadedInstances []json.RawMessage `json:"loaded_instances"`
		} `json:"models"`
		Data []struct {
			Key             string            `json:"key"`
			ID              string            `json:"id"`
			State           string            `json:"state"`
			LoadedInstances []json.RawMessage `json:"loaded_instances"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("invalid /api/v1/models JSON: %w", err)
	}
	items := body.Models
	if len(items) == 0 {
		items = body.Data
	}
	out := make([]lmStudioModel, 0, len(items))
	for _, item := range items {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			id = strings.TrimSpace(item.Key)
		}
		if id == "" {
			continue
		}
		loaded := true
		if st := strings.TrimSpace(item.State); st != "" {
			loaded = strings.EqualFold(st, "loaded")
		} else if item.LoadedInstances != nil {
			loaded = len(item.LoadedInstances) > 0
		}
		out = append(out, lmStudioModel{ID: id, Loaded: loaded})
	}
	return out, nil
}
