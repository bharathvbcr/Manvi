package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// maxProxyReqBodyBytes caps outbound LLM JSON request bodies inspected by
	// the accounting proxy.
	maxProxyReqBodyBytes = 32 << 20 // 32 MiB
	// maxProxyNonStreamRespBytes caps non-streaming JSON responses buffered
	// for telemetry extraction; streaming SSE responses are inspected line by
	// line without buffering full bodies.
	maxProxyNonStreamRespBytes = 16 << 20 // 16 MiB
	// maxProxySSELineBytes caps a single SSE data line inspected in memory.
	maxProxySSELineBytes = 4 << 20 // 4 MiB
	proxyShutdownTimeout = 2 * time.Second
)

type llmEndpointKind int

const (
	llmEndpointNone llmEndpointKind = iota
	llmEndpointOpenAIChat
	llmEndpointOpenAIResponses
	llmEndpointAnthropicMessages
)

type accountingProxyConfig struct {
	UpstreamBaseURL string
	MaxSteps        int
	Temperature     *float64
	Seed            *int
	TopP            *float64
}

type accountingSnapshot struct {
	Steps              int
	ToolCalls          int
	ToolErrors         int
	PromptTokens       int
	OutputTokens       int
	SawPromptTokens    bool
	SawOutputTokens    bool
	SawToolDefinitions bool
	MaxStepsHit        bool
	cappedAfter        time.Duration
	sawAnthropic       bool
}

// accountingProxy is an ephemeral loopback HTTP reverse proxy bound strictly to
// 127.0.0.1:0 for a single benchmark episode. It observes OpenAI-compatible and
// Anthropic-compatible LLM traffic to record exact wire-level token, step,
// tool-call, and tool-error counts, normalizes sampling parameters, and
// enforces a hard MaxSteps request cap.
type accountingProxy struct {
	cfg       accountingProxyConfig
	upstream  *url.URL
	listenURL string
	ln        net.Listener
	srv       *http.Server
	transport *http.Transport

	watchCancel context.CancelFunc
	serveDone   chan struct{}
	watchDone   chan struct{}
	shutdownErr error
	closeOnce   sync.Once
	closeErr    error

	mu                 sync.Mutex
	steps              int
	toolCalls          int
	toolErrors         int
	promptTokens       int
	outputTokens       int
	sawPromptTokens    bool
	sawOutputTokens    bool
	sawToolDefinitions bool
	maxStepsHit        bool
	startedAt          time.Time
	cappedAfter        time.Duration
	sawAnthropic       bool
	seenToolResults    map[string]struct{}
	open               map[*openRequest]struct{}
	// abandoned holds when each request ended without its client having the
	// whole answer.
	abandoned []time.Time
}

func startAccountingProxy(ctx context.Context, cfg accountingProxyConfig) (*accountingProxy, error) {
	rawUpstream := strings.TrimSpace(cfg.UpstreamBaseURL)
	if rawUpstream == "" {
		return nil, errors.New("accounting proxy: upstream base URL is empty")
	}
	u, err := url.Parse(rawUpstream)
	if err != nil {
		return nil, fmt.Errorf("accounting proxy: parse upstream URL %q: %w", rawUpstream, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("accounting proxy: invalid upstream URL %q", rawUpstream)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("accounting proxy: listen 127.0.0.1:0: %w", err)
	}

	// Preserve the upstream path prefix (e.g. "/v1") so peer CLIs appending
	// "/chat/completions", "/responses", or "/messages" produce identical
	// upstream request paths.
	listenBase := &url.URL{
		Scheme: "http",
		Host:   ln.Addr().String(),
		Path:   u.Path,
	}

	transport := &http.Transport{
		Proxy:                 nil, // direct local loopback/upstream forwarding; never read proxy env
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DisableCompression:    false,
	}

	watchCtx, watchCancel := context.WithCancel(ctx)
	p := &accountingProxy{
		cfg:             cfg,
		startedAt:       time.Now(),
		upstream:        u,
		listenURL:       listenBase.String(),
		ln:              ln,
		transport:       transport,
		watchCancel:     watchCancel,
		serveDone:       make(chan struct{}),
		watchDone:       make(chan struct{}),
		seenToolResults: make(map[string]struct{}),
	}
	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 30 * time.Second,
	}

	go func() {
		defer close(p.serveDone)
		_ = p.srv.Serve(ln)
	}()

	go func() {
		defer close(p.watchDone)
		<-watchCtx.Done()
		// Tear down the listener when the episode's context is cancelled or Close
		// is called.
		p.shutdownErr = p.shutdownServer(watchCtx)
	}()

	return p, nil
}

func (p *accountingProxy) URL() string {
	return p.listenURL
}

// shutdownServer stops the server, giving requests in flight proxyShutdownTimeout
// although ctx is already cancelled.
func (p *accountingProxy) shutdownServer(ctx context.Context) error {
	shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), proxyShutdownTimeout)
	defer cancel()
	err := p.srv.Shutdown(shutCtx)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		_ = p.srv.Close()
		return err
	}
	return nil
}

func (p *accountingProxy) Close() error {
	p.closeOnce.Do(func() {
		p.watchCancel()
		<-p.serveDone
		<-p.watchDone
		p.closeErr = p.shutdownErr
		p.transport.CloseIdleConnections()
	})
	return p.closeErr
}

// openRequest is one model request the proxy has not finished with. answered is
// set, under the proxy's lock, once its client has the whole answer.
type openRequest struct{ answered bool }

// finish drops req from the open requests, noting when it ended unanswered.
func (p *accountingProxy) finish(req *openRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.open, req)
	if !req.answered {
		p.abandoned = append(p.abandoned, time.Now())
	}
}

func (p *accountingProxy) markAnswered(req *openRequest) {
	if req == nil {
		return
	}
	p.mu.Lock()
	req.answered = true
	p.mu.Unlock()
}

// CutOffRequests is how many model requests a program that exited at exited left
// without a complete answer. An agent can exit on the last event of its answer,
// while the proxy is still closing that request, so an open one is given a moment
// to end before it counts.
func (p *accountingProxy) CutOffRequests(exited time.Time) int {
	if p == nil {
		return 0
	}
	deadline := time.Now().Add(time.Second)
	for {
		p.mu.Lock()
		n := len(p.open)
		cut := n
		for _, at := range p.abandoned {
			// A clock too coarse to tell the two apart must not hide the request.
			if !at.Before(exited) {
				cut++
			}
		}
		p.mu.Unlock()
		if n == 0 || time.Now().After(deadline) {
			return cut
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// InFlight is the number of model requests that have no complete answer yet.
func (p *accountingProxy) InFlight() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.open)
}

func (p *accountingProxy) Snapshot() accountingSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return accountingSnapshot{
		Steps:              p.steps,
		ToolCalls:          p.toolCalls,
		ToolErrors:         p.toolErrors,
		PromptTokens:       p.promptTokens,
		OutputTokens:       p.outputTokens,
		SawPromptTokens:    p.sawPromptTokens,
		SawOutputTokens:    p.sawOutputTokens,
		SawToolDefinitions: p.sawToolDefinitions,
		MaxStepsHit:        p.maxStepsHit,
		cappedAfter:        p.cappedAfter,
		sawAnthropic:       p.sawAnthropic,
	}
}

// MergeInto applies observed proxy metrics onto out. When the proxy observed at
// least one LLM request, wire-level step, tool-call, tool-error, and usage
// counters populate out; usage fields remain *Missing if upstream omitted them.
func (p *accountingProxy) MergeInto(out *DriverOutcome) {
	if p == nil || out == nil {
		return
	}
	snap := p.Snapshot()
	if snap.Steps > 0 {
		out.Steps = snap.Steps
		out.StepsMissing = false
		out.ToolCalls = snap.ToolCalls
		out.ToolCallsMissing = false
		// The proxy sees an error only when the tool result is marked as one on the
		// wire. A peer that reports more itself is the better witness. Only the
		// Anthropic format always marks them, so elsewhere no mark is no count.
		if snap.ToolErrors > out.ToolErrors || (out.ToolErrorsMissing && (snap.ToolErrors > 0 || snap.ToolCalls == 0 || snap.sawAnthropic)) {
			out.ToolErrors = snap.ToolErrors
			out.ToolErrorsMissing = false
		}
		if snap.SawPromptTokens {
			out.PromptTokens = snap.PromptTokens
			out.PromptTokensMissing = false
		}
		if snap.SawOutputTokens {
			out.OutputTokens = snap.OutputTokens
			out.OutputTokensMissing = false
		}
	}
	if snap.MaxStepsHit {
		out.Finished = false
		out.StopReason = "max_steps"
		// What an agent does after the limit is not part of the episode.
		out.WallS = min(out.WallS, round1(snap.cappedAfter.Seconds()))
		if out.ExitCode == 124 {
			out.ExitCode = 2 // it reached the step limit before the time limit
			out.Errors = slices.DeleteFunc(out.Errors, func(e string) bool { return strings.HasPrefix(e, "episode timed out") })
		}
	}
	if parity := out.ParameterParity; parity != nil {
		p.markEnforced(parity)
	}
}

// markEnforced moves the settings this proxy applied itself out of Unsupported.
func (p *accountingProxy) markEnforced(parity *ParameterParity) {
	enforced := map[string]bool{
		"max_steps":   p.cfg.MaxSteps > 0,
		"temperature": p.cfg.Temperature != nil,
		"top_p":       p.cfg.TopP != nil,
		"seed":        p.cfg.Seed != nil,
	}
	parity.Unsupported = slices.DeleteFunc(parity.Unsupported, func(name string) bool {
		if !enforced[name] {
			return false
		}
		parity.EnforcedByProxy = append(parity.EnforcedByProxy, name)
		return true
	})
}

// mergeFallbackOutcome fills only still-missing telemetry fields in dst from
// src (used so stdout scraping in parseGenericCLIMetrics never overwrites exact
// wire-level counters captured by the accounting proxy). Tool errors are the
// exception: the higher count wins, see MergeInto.
func mergeFallbackOutcome(dst *DriverOutcome, src DriverOutcome) {
	if dst.StepsMissing && !src.StepsMissing {
		dst.Steps = src.Steps
		dst.StepsMissing = false
	}
	if dst.ToolCallsMissing && !src.ToolCallsMissing {
		dst.ToolCalls = src.ToolCalls
		dst.ToolCallsMissing = false
	}
	if !src.ToolErrorsMissing && (dst.ToolErrorsMissing || src.ToolErrors > dst.ToolErrors) {
		dst.ToolErrors = src.ToolErrors
		dst.ToolErrorsMissing = false
	}
	if dst.PromptTokensMissing && !src.PromptTokensMissing {
		dst.PromptTokens = src.PromptTokens
		dst.PromptTokensMissing = false
	}
	if dst.OutputTokensMissing && !src.OutputTokensMissing {
		dst.OutputTokens = src.OutputTokens
		dst.OutputTokensMissing = false
	}
	if dst.CostUSDMissing && !src.CostUSDMissing {
		dst.CostUSD = src.CostUSD
		dst.CostUSDMissing = false
	}
}

func classifyLLMEndpoint(method, urlPath string) llmEndpointKind {
	if !strings.EqualFold(method, http.MethodPost) {
		return llmEndpointNone
	}
	clean := strings.TrimRight(strings.TrimSpace(urlPath), "/")
	switch {
	case strings.HasSuffix(clean, "/chat/completions"):
		return llmEndpointOpenAIChat
	case strings.HasSuffix(clean, "/responses"):
		return llmEndpointOpenAIResponses
	case strings.HasSuffix(clean, "/messages"):
		return llmEndpointAnthropicMessages
	default:
		return llmEndpointNone
	}
}

func (p *accountingProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	kind := classifyLLMEndpoint(r.Method, r.URL.Path)

	var (
		outBody       io.Reader = r.Body
		outBodyLen              = r.ContentLength
		declaredTools map[string]struct{}
		open          *openRequest
	)

	if kind != llmEndpointNone {
		// Enforce MaxSteps atomically before forwarding to upstream.
		p.mu.Lock()
		if p.cfg.MaxSteps > 0 && p.steps >= p.cfg.MaxSteps {
			if !p.maxStepsHit {
				p.cappedAfter = time.Since(p.startedAt)
			}
			p.maxStepsHit = true
			p.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			// Clients wait and retry on 429, some for a quarter of an hour.
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"manvibench proxy: max_steps limit reached","type":"max_steps_exceeded","code":"max_steps_exceeded"}}`))
			return
		}
		p.steps++
		turnIdx := p.steps - 1
		open = &openRequest{}
		if p.open == nil {
			p.open = make(map[*openRequest]struct{})
		}
		p.open[open] = struct{}{}
		p.sawAnthropic = p.sawAnthropic || kind == llmEndpointAnthropicMessages
		p.mu.Unlock()
		defer p.finish(open)

		rawReq, err := io.ReadAll(io.LimitReader(r.Body, maxProxyReqBodyBytes))
		if err != nil {
			http.Error(w, "accounting proxy: read request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		_ = r.Body.Close()

		var modified []byte
		modified, declaredTools = p.inspectAndNormalizeRequestTurn(kind, rawReq, turnIdx)
		outBody = bytes.NewReader(modified)
		outBodyLen = int64(len(modified))
	}

	targetURL := &url.URL{
		Scheme:   p.upstream.Scheme,
		Host:     p.upstream.Host,
		Path:     r.URL.Path,
		RawPath:  r.URL.RawPath,
		RawQuery: r.URL.RawQuery,
	}

	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL.String(), outBody)
	if err != nil {
		http.Error(w, "accounting proxy: build upstream request: "+err.Error(), http.StatusBadGateway)
		return
	}
	copyHeaders(outReq.Header, r.Header)
	outReq.Host = p.upstream.Host
	if kind != llmEndpointNone {
		outReq.ContentLength = outBodyLen
		outReq.Header.Del("Transfer-Encoding")
		outReq.Header.Del("Content-Length")
		// Let Go's Transport handle transparent decompression (or request
		// uncompressed payloads) so our inspector always reads plain JSON/SSE.
		outReq.Header.Del("Accept-Encoding")
	}

	resp, err := p.transport.RoundTrip(outReq)
	if err != nil {
		if r.Context().Err() == nil {
			p.markAnswered(open) // with the error below; the client is still there
		}
		http.Error(w, "accounting proxy: upstream error: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	copyHeaders(w.Header(), resp.Header)
	if resp.Uncompressed {
		w.Header().Del("Content-Encoding")
		w.Header().Del("Content-Length")
	}
	metered := kind != llmEndpointNone && resp.StatusCode >= 200 && resp.StatusCode < 300
	if metered {
		// With a length, a client sees the end of the body at its last byte,
		// before the counts below are recorded. Without one, the body ends when
		// this handler returns.
		w.Header().Del("Content-Length")
	}
	w.WriteHeader(resp.StatusCode)

	if !metered {
		if kind != llmEndpointNone && resp.StatusCode >= 400 && resp.StatusCode < 500 {
			var errBuf bytes.Buffer
			limit := &limitedBufferWriter{buf: &errBuf, limit: 64 << 10}
			if streamCopyWithInspector(w, resp.Body, limit, true) {
				p.markAnswered(open)
			}
			if isToolProtocolRejection(errBuf.Bytes()) {
				p.mu.Lock()
				p.toolErrors++
				p.mu.Unlock()
			}
			return
		}
		if streamCopyWithInspector(w, resp.Body, nil, true) {
			p.markAnswered(open)
		}
		return
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		inspector := newSSEInspector(kind, declaredTools)
		if streamCopyWithInspector(w, resp.Body, inspector, true) {
			p.markAnswered(open)
		}
		p.recordResponseMetrics(inspector.result())
		return
	}

	// Non-streaming JSON response: copy to client while teeing a bounded
	// buffer for usage/tool-call extraction.
	var capture bytes.Buffer
	limit := &limitedBufferWriter{buf: &capture, limit: maxProxyNonStreamRespBytes}
	if streamCopyWithInspector(w, resp.Body, limit, false) {
		p.markAnswered(open)
	}
	if capture.Len() > 0 {
		res := parseNonStreamingResponse(kind, capture.Bytes(), declaredTools)
		p.recordResponseMetrics(res)
	}
}

func (p *accountingProxy) inspectAndNormalizeRequest(kind llmEndpointKind, raw []byte) []byte {
	modified, _ := p.inspectAndNormalizeRequestTurn(kind, raw, 0)
	return modified
}

// inspectAndNormalizeRequestTurn returns the request to send for the turnIdx-th
// model request, counted from 0, and the names of the tools it declares.
func (p *accountingProxy) inspectAndNormalizeRequestTurn(kind llmEndpointKind, raw []byte, turnIdx int) ([]byte, map[string]struct{}) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return raw, nil
	}
	var payload map[string]any
	if err := json.Unmarshal(trimmed, &payload); err != nil || payload == nil {
		return raw, nil
	}

	// 1. Inspect outbound conversation history for deduplicated tool errors
	// and declared tool schemas.
	declaredTools := extractDeclaredToolNames(payload)
	if len(declaredTools) > 0 {
		p.mu.Lock()
		p.sawToolDefinitions = true
		p.mu.Unlock()
	}
	p.countToolErrorsFromRequest(kind, payload)

	// 2. Inject sampling parameters and stream_options.include_usage.
	changed := false
	if p.cfg.Temperature != nil {
		payload["temperature"] = *p.cfg.Temperature
		changed = true
	}
	if p.cfg.TopP != nil {
		payload["top_p"] = *p.cfg.TopP
		changed = true
	}
	if p.cfg.Seed != nil {
		// Advance seed by turnIdx (0-based) so each turn gets a distinct deterministic
		// seed instead of repeating one fixed seed that encourages repetition loops.
		turnSeed := *p.cfg.Seed + turnIdx
		if kind == llmEndpointAnthropicMessages {
			// The format has no seed. llama.cpp takes its other options from here and
			// drops a top-level one.
			ep, _ := payload["extra_params"].(map[string]any)
			if ep == nil {
				ep = map[string]any{}
			}
			ep["seed"] = turnSeed
			payload["extra_params"] = ep
		} else {
			payload["seed"] = turnSeed
		}
		changed = true
	}
	if kind == llmEndpointOpenAIChat {
		if stream, ok := payload["stream"].(bool); ok && stream {
			so, _ := payload["stream_options"].(map[string]any)
			if so == nil {
				so = map[string]any{}
			}
			if inc, ok := so["include_usage"].(bool); !ok || !inc {
				so["include_usage"] = true
				payload["stream_options"] = so
				changed = true
			}
		}
	}

	if !changed {
		return raw, declaredTools
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return raw, declaredTools
	}
	return encoded, declaredTools
}

func extractDeclaredToolNames(payload map[string]any) map[string]struct{} {
	var names map[string]struct{}
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if names == nil {
			names = make(map[string]struct{})
		}
		names[name] = struct{}{}
	}
	if tools, ok := payload["tools"].([]any); ok {
		for _, item := range tools {
			tm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if fn, ok := tm["function"].(map[string]any); ok {
				if name, ok := fn["name"].(string); ok {
					add(name)
				}
			}
			if name, ok := tm["name"].(string); ok {
				add(name)
			}
		}
	}
	if funcs, ok := payload["functions"].([]any); ok {
		for _, item := range funcs {
			fm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if name, ok := fm["name"].(string); ok {
				add(name)
			}
		}
	}
	return names
}

func (p *accountingProxy) countToolErrorsFromRequest(kind llmEndpointKind, payload map[string]any) {
	newErrors := 0
	mark := func(key string, isErr bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if _, seen := p.seenToolResults[key]; seen {
			return
		}
		p.seenToolResults[key] = struct{}{}
		if isErr {
			newErrors++
		}
	}

	switch kind {
	case llmEndpointOpenAIChat:
		msgs, _ := payload["messages"].([]any)
		for i, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			if !strings.EqualFold(role, "tool") {
				continue
			}
			id, _ := m["tool_call_id"].(string)
			key := toolResultKey("oai-chat", id, i, m["content"])
			mark(key, isToolResultError(m, m["content"]))
		}
	case llmEndpointOpenAIResponses:
		inputs, _ := payload["input"].([]any)
		for i, item := range inputs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			if typ != "function_call_output" && typ != "tool_result" {
				continue
			}
			id, _ := m["call_id"].(string)
			if id == "" {
				id, _ = m["id"].(string)
			}
			key := toolResultKey("oai-resp", id, i, m["output"])
			mark(key, isToolResultError(m, m["output"]))
		}
	case llmEndpointAnthropicMessages:
		msgs, _ := payload["messages"].([]any)
		for i, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			blocks, ok := m["content"].([]any)
			if !ok {
				continue
			}
			for j, b := range blocks {
				bm, ok := b.(map[string]any)
				if !ok {
					continue
				}
				typ, _ := bm["type"].(string)
				if typ != "tool_result" {
					continue
				}
				id, _ := bm["tool_use_id"].(string)
				key := toolResultKey("ant", id, i*1000+j, bm["content"])
				mark(key, isToolResultError(bm, bm["content"]))
			}
		}
	}

	if newErrors > 0 {
		p.mu.Lock()
		p.toolErrors += newErrors
		p.mu.Unlock()
	}
}

func toolResultKey(prefix, id string, idx int, content any) string {
	if strings.TrimSpace(id) != "" {
		return prefix + ":" + id
	}
	raw, _ := json.Marshal(content)
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%s:%d:%s", prefix, idx, hex.EncodeToString(sum[:8]))
}

var (
	explicitToolErrorTextRe = regexp.MustCompile(`(?i)^(?:error|tool[_ ]error|invalid[_ ]tool|unknown[_ ]tool|permission denied|rejected|invalid arguments?|json parse error|failed to parse)\s*[:!]|<tool_use_error>|(?i)^exit[_ ]code\s*[:=]\s*[1-9]\d*\b`)
	toolProtocolRejectRe    = regexp.MustCompile(`(?i)\b(tool_calls?|tool_use|tool_result|function_call|tool name|unknown tool|invalid tool|arguments?.*json|json.*arguments?|tool schema)\b`)
)

func isToolProtocolRejection(body []byte) bool {
	if len(bytes.TrimSpace(body)) == 0 {
		return false
	}
	return toolProtocolRejectRe.Match(body)
}

func hasExplicitToolErrorText(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	return explicitToolErrorTextRe.MatchString(trimmed)
}

func isToolResultError(container map[string]any, content any) bool {
	if hasErrorMarker(container) {
		return true
	}
	switch v := content.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
			var obj map[string]any
			if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj != nil {
				if hasErrorMarker(obj) {
					return true
				}
			}
		}
		if hasExplicitToolErrorText(trimmed) {
			return true
		}
	case map[string]any:
		if hasErrorMarker(v) {
			return true
		}
	case []any:
		for _, elem := range v {
			if em, ok := elem.(map[string]any); ok {
				if isToolResultError(em, em["text"]) {
					return true
				}
			}
		}
	}
	return false
}

func hasErrorMarker(m map[string]any) bool {
	if m == nil {
		return false
	}
	if b, ok := m["is_error"].(bool); ok && b {
		return true
	}
	if okVal, ok := m["ok"].(bool); ok && !okVal {
		return true
	}
	if st, ok := m["status"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(st)) {
		case "error", "failed", "denied", "rejected":
			return true
		}
	}
	if ec, ok := intFromMap(m, "exit_code"); ok && ec != 0 {
		return true
	}
	if errVal, exists := m["error"]; exists && errVal != nil {
		switch ev := errVal.(type) {
		case bool:
			if ev {
				return true
			}
		case string:
			if strings.TrimSpace(ev) != "" {
				return true
			}
		case map[string]any:
			if len(ev) > 0 {
				return true
			}
		}
	}
	return false
}

type responseMetrics struct {
	promptTokens    int
	outputTokens    int
	sawPromptTokens bool
	sawOutputTokens bool
	toolCalls       int
	toolErrors      int
}

func (p *accountingProxy) recordResponseMetrics(m responseMetrics) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if m.sawPromptTokens {
		p.promptTokens += m.promptTokens
		p.sawPromptTokens = true
	}
	if m.sawOutputTokens {
		p.outputTokens += m.outputTokens
		p.sawOutputTokens = true
	}
	p.toolCalls += m.toolCalls
	p.toolErrors += m.toolErrors
}

// isInvalidWireToolCall applies one uniform wire-level validity rubric across
// OpenAI Chat, OpenAI Responses, and Anthropic Messages: a tool call is invalid
// if its name is empty, if it names a tool absent from the request's declared
// tool list, or if its serialized JSON arguments are malformed.
func isInvalidWireToolCall(name string, argsJSON string, hasArgsJSON bool, declaredTools map[string]struct{}) bool {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return true
	}
	if len(declaredTools) > 0 {
		if _, ok := declaredTools[trimmedName]; !ok {
			return true
		}
	}
	if hasArgsJSON {
		trimmedArgs := strings.TrimSpace(argsJSON)
		if trimmedArgs != "" && !json.Valid([]byte(trimmedArgs)) {
			return true
		}
	}
	return false
}

func parseNonStreamingResponse(kind llmEndpointKind, raw []byte, declaredTools map[string]struct{}) responseMetrics {
	var obj map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(raw), &obj); err != nil || obj == nil {
		return responseMetrics{}
	}
	var res responseMetrics

	if usage, ok := obj["usage"].(map[string]any); ok {
		extractUsageMap(usage, &res)
	}

	switch kind {
	case llmEndpointOpenAIChat:
		choices, _ := obj["choices"].([]any)
		for _, ch := range choices {
			cm, ok := ch.(map[string]any)
			if !ok {
				continue
			}
			msg, ok := cm["message"].(map[string]any)
			if !ok {
				continue
			}
			if tcs, ok := msg["tool_calls"].([]any); ok {
				for _, tc := range tcs {
					res.toolCalls++
					tcm, _ := tc.(map[string]any)
					fn, _ := tcm["function"].(map[string]any)
					name, _ := fn["name"].(string)
					args, hasArgs := fn["arguments"].(string)
					if isInvalidWireToolCall(name, args, hasArgs, declaredTools) {
						res.toolErrors++
					}
				}
			}
			if fc, ok := msg["function_call"].(map[string]any); ok && len(fc) > 0 {
				res.toolCalls++
				name, _ := fc["name"].(string)
				args, hasArgs := fc["arguments"].(string)
				if isInvalidWireToolCall(name, args, hasArgs, declaredTools) {
					res.toolErrors++
				}
			}
		}
	case llmEndpointOpenAIResponses:
		outputs, _ := obj["output"].([]any)
		for _, item := range outputs {
			im, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := im["type"].(string)
			if typ == "function_call" || typ == "tool_call" || typ == "custom_tool_call" {
				res.toolCalls++
				name, _ := im["name"].(string)
				args, hasArgs := im["arguments"].(string)
				if isInvalidWireToolCall(name, args, hasArgs, declaredTools) {
					res.toolErrors++
				}
			}
		}
	case llmEndpointAnthropicMessages:
		blocks, _ := obj["content"].([]any)
		for _, b := range blocks {
			bm, ok := b.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := bm["type"].(string)
			if typ == "tool_use" || typ == "server_tool_use" {
				res.toolCalls++
				name, _ := bm["name"].(string)
				argsStr, hasArgsStr := bm["input"].(string)
				if isInvalidWireToolCall(name, argsStr, hasArgsStr, declaredTools) {
					res.toolErrors++
				}
			}
		}
	}

	return res
}

func extractUsageMap(usage map[string]any, res *responseMetrics) {
	if v, ok := intFromMap(usage, "prompt_tokens"); ok {
		if !res.sawPromptTokens || v > res.promptTokens {
			res.promptTokens = v
		}
		res.sawPromptTokens = true
	} else if v, ok := intFromMap(usage, "input_tokens"); ok {
		// Anthropic's format counts cached prompt tokens apart.
		for _, key := range []string{"cache_read_input_tokens", "cache_creation_input_tokens"} {
			if cached, ok := intFromMap(usage, key); ok {
				v += cached
			}
		}
		if !res.sawPromptTokens || v > res.promptTokens {
			res.promptTokens = v
		}
		res.sawPromptTokens = true
	}

	if v, ok := intFromMap(usage, "completion_tokens"); ok {
		if !res.sawOutputTokens || v > res.outputTokens {
			res.outputTokens = v
		}
		res.sawOutputTokens = true
	} else if v, ok := intFromMap(usage, "output_tokens"); ok {
		if !res.sawOutputTokens || v > res.outputTokens {
			res.outputTokens = v
		}
		res.sawOutputTokens = true
	}
}

func intFromMap(m map[string]any, key string) (int, bool) {
	v, exists := m[key]
	if !exists || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		if n >= 0 {
			return int(n), true
		}
	case int:
		if n >= 0 {
			return n, true
		}
	case int64:
		if n >= 0 {
			return int(n), true
		}
	case json.Number:
		if i, err := n.Int64(); err == nil && i >= 0 {
			return int(i), true
		}
	}
	return 0, false
}

type sseToolCallState struct {
	name    string
	argsBuf strings.Builder
	hasArgs bool
}

// sseInspector incrementally parses SSE "data:" lines as chunks stream through
// without buffering the full response body in memory.
type sseInspector struct {
	kind          llmEndpointKind
	declaredTools map[string]struct{}
	lineBuf       bytes.Buffer
	lineOverflow  bool
	metrics       responseMetrics
	seenToolCalls map[string]*sseToolCallState
	antBlockKeys  map[int]string
}

func newSSEInspector(kind llmEndpointKind, declaredTools map[string]struct{}) *sseInspector {
	return &sseInspector{
		kind:          kind,
		declaredTools: declaredTools,
		seenToolCalls: make(map[string]*sseToolCallState),
		antBlockKeys:  make(map[int]string),
	}
}

func (s *sseInspector) Write(p []byte) (int, error) {
	remaining := p
	for len(remaining) > 0 {
		nl := bytes.IndexByte(remaining, '\n')
		if nl < 0 {
			s.appendLineBytes(remaining)
			break
		}
		s.appendLineBytes(remaining[:nl])
		s.flushLine()
		remaining = remaining[nl+1:]
	}
	return len(p), nil
}

func (s *sseInspector) appendLineBytes(b []byte) {
	if s.lineOverflow {
		return
	}
	if s.lineBuf.Len()+len(b) > maxProxySSELineBytes {
		s.lineOverflow = true
		s.lineBuf.Reset()
		return
	}
	_, _ = s.lineBuf.Write(b)
}

func (s *sseInspector) flushLine() {
	if s.lineOverflow {
		s.lineOverflow = false
		s.lineBuf.Reset()
		return
	}
	line := strings.TrimSpace(strings.TrimSuffix(s.lineBuf.String(), "\r"))
	s.lineBuf.Reset()
	if !strings.HasPrefix(line, "data:") {
		return
	}
	data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if data == "" || data == "[DONE]" || !strings.HasPrefix(data, "{") {
		return
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(data), &obj); err != nil || obj == nil {
		return
	}
	s.inspectEvent(obj)
}

func (s *sseInspector) inspectEvent(obj map[string]any) {
	if usage, ok := obj["usage"].(map[string]any); ok {
		extractUsageMap(usage, &s.metrics)
	}
	switch s.kind {
	case llmEndpointOpenAIChat:
		choices, _ := obj["choices"].([]any)
		for ci, ch := range choices {
			cm, ok := ch.(map[string]any)
			if !ok {
				continue
			}
			choiceIdx := ci
			if idx, ok := intFromMap(cm, "index"); ok {
				choiceIdx = idx
			}
			delta, ok := cm["delta"].(map[string]any)
			if !ok {
				continue
			}
			if tcs, ok := delta["tool_calls"].([]any); ok {
				for ti, tc := range tcs {
					tcm, ok := tc.(map[string]any)
					if !ok {
						continue
					}
					tcIdx := ti
					if idx, ok := intFromMap(tcm, "index"); ok {
						tcIdx = idx
					}
					key := fmt.Sprintf("oai:%d:%d", choiceIdx, tcIdx)
					st := s.recordToolCall(key)
					if fn, ok := tcm["function"].(map[string]any); ok {
						if name, ok := fn["name"].(string); ok && name != "" {
							st.name += name
						}
						if args, ok := fn["arguments"].(string); ok {
							st.argsBuf.WriteString(args)
							st.hasArgs = true
						}
					}
				}
			}
			if fc, ok := delta["function_call"].(map[string]any); ok && len(fc) > 0 {
				st := s.recordToolCall(fmt.Sprintf("oai-fc:%d", choiceIdx))
				if name, ok := fc["name"].(string); ok && name != "" {
					st.name += name
				}
				if args, ok := fc["arguments"].(string); ok {
					st.argsBuf.WriteString(args)
					st.hasArgs = true
				}
			}
		}
	case llmEndpointOpenAIResponses:
		if respObj, ok := obj["response"].(map[string]any); ok {
			if usage, ok := respObj["usage"].(map[string]any); ok {
				extractUsageMap(usage, &s.metrics)
			}
		}
		if item, ok := obj["item"].(map[string]any); ok {
			typ, _ := item["type"].(string)
			if typ == "function_call" || typ == "tool_call" || typ == "custom_tool_call" {
				id, _ := item["id"].(string)
				if id == "" {
					if idx, ok := intFromMap(obj, "output_index"); ok {
						id = fmt.Sprintf("idx-%d", idx)
					}
				}
				if id != "" {
					st := s.recordToolCall("resp:" + id)
					if name, ok := item["name"].(string); ok && name != "" {
						st.name = name
					}
					if args, ok := item["arguments"].(string); ok && args != "" {
						st.argsBuf.Reset()
						st.argsBuf.WriteString(args)
						st.hasArgs = true
					}
				}
			}
		}
		if evType, _ := obj["type"].(string); evType == "response.function_call_arguments.delta" {
			id, _ := obj["item_id"].(string)
			if id == "" {
				if idx, ok := intFromMap(obj, "output_index"); ok {
					id = fmt.Sprintf("idx-%d", idx)
				}
			}
			if id != "" {
				if st, exists := s.seenToolCalls["resp:"+id]; exists {
					if delta, ok := obj["delta"].(string); ok {
						st.argsBuf.WriteString(delta)
						st.hasArgs = true
					}
				}
			}
		}
	case llmEndpointAnthropicMessages:
		evType, _ := obj["type"].(string)
		switch evType {
		case "message_start":
			if msg, ok := obj["message"].(map[string]any); ok {
				if usage, ok := msg["usage"].(map[string]any); ok {
					extractUsageMap(usage, &s.metrics)
				}
			}
		case "content_block_start":
			if cb, ok := obj["content_block"].(map[string]any); ok {
				typ, _ := cb["type"].(string)
				if typ == "tool_use" || typ == "server_tool_use" {
					id, _ := cb["id"].(string)
					idx, hasIdx := intFromMap(obj, "index")
					if id == "" && hasIdx {
						id = fmt.Sprintf("idx-%d", idx)
					}
					if id != "" {
						key := "ant:" + id
						st := s.recordToolCall(key)
						if name, ok := cb["name"].(string); ok && name != "" {
							st.name = name
						}
						if hasIdx {
							s.antBlockKeys[idx] = key
						}
					}
				}
			}
		case "content_block_delta":
			if idx, ok := intFromMap(obj, "index"); ok {
				if key, exists := s.antBlockKeys[idx]; exists {
					if st := s.seenToolCalls[key]; st != nil {
						if delta, ok := obj["delta"].(map[string]any); ok {
							if dtyp, _ := delta["type"].(string); dtyp == "input_json_delta" {
								if partial, ok := delta["partial_json"].(string); ok {
									st.argsBuf.WriteString(partial)
									st.hasArgs = true
								}
							}
						}
					}
				}
			}
		}
	}
}

func (s *sseInspector) recordToolCall(key string) *sseToolCallState {
	if st, exists := s.seenToolCalls[key]; exists {
		return st
	}
	st := &sseToolCallState{}
	s.seenToolCalls[key] = st
	s.metrics.toolCalls++
	return st
}

func (s *sseInspector) result() responseMetrics {
	if s.lineBuf.Len() > 0 {
		s.flushLine()
	}
	for _, st := range s.seenToolCalls {
		if isInvalidWireToolCall(st.name, st.argsBuf.String(), st.hasArgs, s.declaredTools) {
			s.metrics.toolErrors++
		}
	}
	return s.metrics
}

type limitedBufferWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (l *limitedBufferWriter) Write(p []byte) (int, error) {
	rem := l.limit - l.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = l.buf.Write(p[:rem])
		} else {
			_, _ = l.buf.Write(p)
		}
	}
	return len(p), nil
}

// streamCopyWithInspector copies src to the client and reports whether the
// client was sent all of it.
func streamCopyWithInspector(w http.ResponseWriter, src io.Reader, inspector io.Writer, flush bool) bool {
	var flusher http.Flusher
	if flush {
		flusher, _ = w.(http.Flusher)
	}
	buf := make([]byte, 32*1024)
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if inspector != nil {
				_, _ = inspector.Write(chunk)
			}
			_, writeErr := w.Write(chunk)
			if flusher != nil {
				flusher.Flush()
			}
			if writeErr != nil {
				return false
			}
		}
		if readErr != nil {
			return errors.Is(readErr, io.EOF)
		}
	}
}

func copyHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}
