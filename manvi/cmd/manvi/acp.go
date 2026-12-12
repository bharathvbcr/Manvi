package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

const acpProtocolVersion = 1

// acpUsageSchemaVersion versions the streaming session/update usage_update
// payload and the session/prompt result.usage metadata object.
const acpUsageSchemaVersion = 1

const maxACPLineBytes = 4 * 1024 * 1024

const acpUsage = `manvi acp — serve Manvi over the Open Agent Client Protocol (ACP v1)

Usage:
  manvi acp [--stdio] [--mode MODE] [--model ID]

Options:
  --stdio             Communicate using NDJSON JSON-RPC 2.0 over stdin/stdout (default)
  --mode MODE         Permission mode hint (plan, ask, auto, full-access)
  --model ID          Model ID override for this ACP server process
  -h, --help          Show this help
`

type acpOptions struct {
	stdio bool
	mode  string
	model string
}

func parseACPArgs(args []string) (acpOptions, bool, error) {
	if helpRequested(args) {
		return acpOptions{}, true, nil
	}
	fs := flag.NewFlagSet("acp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	stdio := fs.Bool("stdio", true, "serve ACP over stdio")
	mode := fs.String("mode", "", "permission mode hint")
	permMode := fs.String("permission-mode", "", "alias for --mode")
	model := fs.String("model", "", "model override")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return acpOptions{}, true, nil
		}
		return acpOptions{}, false, fmt.Errorf("manvi acp: %w\n\n%s", err, acpUsage)
	}
	if fs.NArg() > 0 {
		return acpOptions{}, false, fmt.Errorf("manvi acp: unexpected arguments %q\n\n%s", strings.Join(fs.Args(), " "), acpUsage)
	}
	chosenMode := strings.TrimSpace(*mode)
	if chosenMode == "" {
		chosenMode = strings.TrimSpace(*permMode)
	}
	return acpOptions{
		stdio: *stdio,
		mode:  chosenMode,
		model: strings.TrimSpace(*model),
	}, false, nil
}

func acpCommand(in io.Reader, out, notes io.Writer, reg *flags.Registry, args []string) error {
	opts, showHelp, err := parseACPArgs(args)
	if err != nil {
		return err
	}
	if showHelp {
		_, err := io.WriteString(out, acpUsage)
		return err
	}
	if !opts.stdio {
		return errors.New("manvi acp: only --stdio transport is supported")
	}
	srv := newACPServer(in, out, notes, reg, opts)
	return srv.Serve(context.Background())
}

// --- JSON-RPC 2.0 wire types ---

type acpIncoming struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *acpRPCError    `json:"error,omitempty"`
}

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type acpResponseFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *acpRPCError    `json:"error,omitempty"`
}

type acpRequestFrame struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type acpNotificationFrame struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type acpInitializeParams struct {
	ProtocolVersion uint32 `json:"protocolVersion"`
}

type acpNewSessionParams struct {
	CWD string `json:"cwd"`
}

type acpContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type acpPromptParams struct {
	SessionID string            `json:"sessionId"`
	Prompt    []acpContentBlock `json:"prompt"`
}

type acpCancelParams struct {
	SessionID string `json:"sessionId"`
}

type acpPermReply struct {
	result json.RawMessage
	err    *acpRPCError
}

type acpTurnResult struct {
	StopReason   string
	Usage        map[string]any
	TotalCostUSD *float64
}

type acpTurnRunner func(ctx context.Context, sess *acpSession, prompt string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error)

type acpSession struct {
	id   string
	cwd  string
	log  *session.Log
	turn turnState

	mu         sync.Mutex
	busy       bool
	cancelTurn context.CancelFunc
}

type acpServer struct {
	in    io.Reader
	out   io.Writer
	notes io.Writer
	reg   *flags.Registry
	opts  acpOptions

	runTurn acpTurnRunner

	writeMu  sync.Mutex
	mu       sync.Mutex
	sessions map[string]*acpSession

	permMu       sync.Mutex
	pendingPerms map[string]chan acpPermReply
	nextReqID    atomic.Uint64

	wg sync.WaitGroup
}

func newACPServer(in io.Reader, out, notes io.Writer, reg *flags.Registry, opts acpOptions) *acpServer {
	s := &acpServer{
		in:           in,
		out:          out,
		notes:        notes,
		reg:          reg,
		opts:         opts,
		sessions:     map[string]*acpSession{},
		pendingPerms: map[string]chan acpPermReply{},
	}
	s.runTurn = s.executeTurn
	return s
}

func (s *acpServer) Serve(ctx context.Context) error {
	scanner := bufio.NewScanner(s.in)
	scanner.Buffer(make([]byte, 64*1024), maxACPLineBytes)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg acpIncoming
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			_ = s.sendError(json.RawMessage("null"), -32700, "parse error: "+err.Error())
			continue
		}

		// Response to a server->client request (session/request_permission).
		if msg.Method == "" && len(msg.ID) > 0 {
			s.deliverPermReply(msg.ID, acpPermReply{result: msg.Result, err: msg.Error})
			continue
		}

		switch msg.Method {
		case "initialize":
			s.handleInitialize(msg.ID, msg.Params)
		case "session/new":
			s.handleSessionNew(msg.ID, msg.Params)
		case "session/prompt":
			s.handleSessionPrompt(ctx, msg.ID, msg.Params)
		case "session/cancel":
			s.handleSessionCancel(msg.Params)
		default:
			if len(msg.ID) > 0 {
				_ = s.sendError(msg.ID, -32601, fmt.Sprintf("method not found: %s", msg.Method))
			}
		}
	}

	// Cancel any in-flight turns and fail-closed any pending permissions on EOF.
	s.cancelAll()
	s.wg.Wait()
	return scanner.Err()
}

func (s *acpServer) cancelAll() {
	s.mu.Lock()
	for _, sess := range s.sessions {
		sess.mu.Lock()
		if sess.cancelTurn != nil {
			sess.cancelTurn()
		}
		sess.mu.Unlock()
	}
	s.mu.Unlock()

	s.permMu.Lock()
	for k, ch := range s.pendingPerms {
		close(ch)
		delete(s.pendingPerms, k)
	}
	s.permMu.Unlock()
}

func (s *acpServer) writeFrame(frame any) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.out.Write(data)
	return err
}

func (s *acpServer) sendResult(id json.RawMessage, result any) error {
	return s.writeFrame(acpResponseFrame{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func (s *acpServer) sendError(id json.RawMessage, code int, message string) error {
	return s.writeFrame(acpResponseFrame{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &acpRPCError{Code: code, Message: message},
	})
}

func (s *acpServer) sendNotification(method string, params any) error {
	return s.writeFrame(acpNotificationFrame{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

func (s *acpServer) handleInitialize(id json.RawMessage, raw json.RawMessage) {
	var params acpInitializeParams
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &params)
	}
	_ = s.sendResult(id, map[string]any{
		"protocolVersion": acpProtocolVersion,
		"agentInfo": map[string]any{
			"name":    "manvi",
			"version": buildVersion(),
		},
		"agentCapabilities": map[string]any{
			"loadSession": false,
			"promptCapabilities": map[string]any{
				"image":           false,
				"audio":           false,
				"embeddedContext": true,
			},
		},
		"authMethods": []any{},
	})
}

func (s *acpServer) handleSessionNew(id json.RawMessage, raw json.RawMessage) {
	var params acpNewSessionParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			_ = s.sendError(id, -32602, "invalid session/new params: "+err.Error())
			return
		}
	}
	cwd := strings.TrimSpace(params.CWD)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	sessID, err := session.NewID()
	if err != nil {
		_ = s.sendError(id, -32603, "failed to allocate session id: "+err.Error())
		return
	}
	sess := &acpSession{
		id:  sessID,
		cwd: cwd,
		log: newSessionLog(),
	}
	s.mu.Lock()
	s.sessions[sessID] = sess
	s.mu.Unlock()

	_ = s.sendResult(id, map[string]any{
		"sessionId": sessID,
	})
}

func (s *acpServer) handleSessionCancel(raw json.RawMessage) {
	var params acpCancelParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return
	}
	s.mu.Lock()
	sess := s.sessions[params.SessionID]
	s.mu.Unlock()
	if sess == nil {
		return
	}
	sess.mu.Lock()
	if sess.cancelTurn != nil {
		sess.cancelTurn()
	}
	sess.mu.Unlock()
}

func (s *acpServer) handleSessionPrompt(parentCtx context.Context, id json.RawMessage, raw json.RawMessage) {
	var params acpPromptParams
	if err := json.Unmarshal(raw, &params); err != nil {
		_ = s.sendError(id, -32602, "invalid session/prompt params: "+err.Error())
		return
	}
	s.mu.Lock()
	sess := s.sessions[params.SessionID]
	s.mu.Unlock()
	if sess == nil {
		_ = s.sendError(id, -32602, fmt.Sprintf("unknown sessionId %q", params.SessionID))
		return
	}

	var parts []string
	for _, block := range params.Prompt {
		if block.Type == "text" && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	promptText := strings.TrimSpace(strings.Join(parts, "\n"))
	if promptText == "" {
		_ = s.sendError(id, -32602, "session/prompt requires at least one non-empty text block")
		return
	}

	sess.mu.Lock()
	if sess.busy {
		sess.mu.Unlock()
		_ = s.sendError(id, -32000, "a prompt is already running on this session")
		return
	}
	turnCtx, cancel := context.WithCancel(parentCtx)
	sess.busy = true
	sess.cancelTurn = cancel
	sess.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			cancel()
			sess.mu.Lock()
			sess.busy = false
			sess.cancelTurn = nil
			sess.mu.Unlock()
		}()

		sink := &acpSink{server: s, sessionID: sess.id}
		approver := &acpApprover{server: s, sessionID: sess.id}

		res, err := s.runTurn(turnCtx, sess, promptText, sink, approver)
		if err != nil {
			if errors.Is(err, context.Canceled) || turnCtx.Err() != nil {
				_ = s.sendResult(id, map[string]any{
					"stopReason": "cancelled",
				})
				return
			}
			_ = s.sendError(id, -32000, err.Error())
			return
		}
		stopReason := res.StopReason
		if stopReason == "" {
			stopReason = "end_turn"
		}
		payload := map[string]any{
			"stopReason": stopReason,
		}
		if res.Usage != nil {
			payload["usage"] = res.Usage
		}
		if res.TotalCostUSD != nil {
			payload["totalCostUsd"] = *res.TotalCostUSD
		}
		_ = s.sendResult(id, payload)
	}()
}

// --- ui.Sink -> ACP session/update bridge ---

type acpSink struct {
	server            *acpServer
	sessionID         string
	mu                sync.Mutex
	toolSeq           uint64
	activeID          string
	provider          string
	model             string
	sessionEnvelopeID string
	spendConfigDir    string
}

func (k *acpSink) setTelemetryContext(provider, model, sessionEnvelopeID, spendConfigDir string) {
	k.mu.Lock()
	k.provider = provider
	k.model = model
	k.sessionEnvelopeID = sessionEnvelopeID
	k.spendConfigDir = spendConfigDir
	k.mu.Unlock()
}

func (k *acpSink) telemetryContext() (provider, model, sessionEnvelopeID, spendConfigDir string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.provider, k.model, k.sessionEnvelopeID, k.spendConfigDir
}

func acpSessionBudgetPayload(spendConfigDir, sessionEnvelopeID string) map[string]any {
	status, err := agent.InspectSpendBreaker(spendConfigDir, sessionEnvelopeID)
	if err != nil || !status.Armed {
		return nil
	}
	budget := map[string]any{
		"armed":           true,
		"sessionId":       status.SessionID,
		"dailySpentUsd":   status.DailySpentUSD,
		"sessionSpentUsd": status.SessionSpentUSD,
	}
	if status.DailyCapUSD != nil {
		budget["dailyCapUsd"] = *status.DailyCapUSD
	}
	if status.DailyRemainingUSD != nil {
		budget["dailyRemainingUsd"] = *status.DailyRemainingUSD
	}
	if status.SessionCapUSD != nil {
		budget["sessionCapUsd"] = *status.SessionCapUSD
	}
	if status.SessionRemainingUSD != nil {
		budget["sessionRemainingUsd"] = *status.SessionRemainingUSD
	}
	return budget
}

func (k *acpSink) Emit(ev ui.Event) {
	switch ev.Kind {
	case ui.KindText:
		if ev.Text == "" {
			return
		}
		_ = k.server.sendNotification("session/update", map[string]any{
			"sessionId": k.sessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content": map[string]any{
					"type": "text",
					"text": ev.Text,
				},
			},
		})
	case ui.KindReasoning:
		if ev.Text == "" {
			return
		}
		_ = k.server.sendNotification("session/update", map[string]any{
			"sessionId": k.sessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_thought_chunk",
				"content": map[string]any{
					"type": "text",
					"text": ev.Text,
				},
			},
		})
	case ui.KindToolStart:
		k.mu.Lock()
		k.toolSeq++
		tcID := fmt.Sprintf("tc-%d", k.toolSeq)
		k.activeID = tcID
		k.mu.Unlock()

		update := map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    tcID,
			"title":         ev.Tool,
			"status":        "in_progress",
		}
		if len(ev.Arguments) > 0 {
			var parsed any
			if json.Unmarshal(ev.Arguments, &parsed) == nil {
				update["rawInput"] = parsed
			}
		}
		_ = k.server.sendNotification("session/update", map[string]any{
			"sessionId": k.sessionID,
			"update":    update,
		})
	case ui.KindToolResult:
		k.mu.Lock()
		tcID := k.activeID
		if tcID == "" {
			k.toolSeq++
			tcID = fmt.Sprintf("tc-%d", k.toolSeq)
		}
		k.mu.Unlock()

		status := "completed"
		if ev.IsError {
			status = "failed"
		}
		update := map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    tcID,
			"status":        status,
		}
		if ev.Text != "" {
			update["rawOutput"] = ev.Text
		}
		_ = k.server.sendNotification("session/update", map[string]any{
			"sessionId": k.sessionID,
			"update":    update,
		})
	case ui.KindStepUsage, ui.KindUsage:
		if ev.NoResponse {
			return
		}
		provider, model, envelopeID, spendDir := k.telemetryContext()
		if ev.Model != "" {
			model = ev.Model
		}
		if envelopeID == "" {
			envelopeID = resolveSessionEnvelope(k.sessionID)
		}
		scope := "step"
		if ev.Kind == ui.KindUsage {
			scope = "turn"
		}
		cacheRead := ev.CacheReadTokens
		cacheWrite := ev.CacheWriteTokens
		if ev.Kind == ui.KindUsage && cacheRead == 0 && cacheWrite == 0 && len(ev.ByModel) > 0 {
			for _, m := range ev.ByModel {
				cacheRead += m.CacheReadTokens
				cacheWrite += m.CacheWriteTokens
			}
		}
		settledNano := ev.SettledCostNanoUSD
		if settledNano == 0 && ev.CostNanoUSD > 0 {
			settledNano = ev.CostNanoUSD
		}
		update := map[string]any{
			"sessionUpdate":      "usage_update",
			"schemaVersion":      acpUsageSchemaVersion,
			"scope":              scope,
			"provider":           provider,
			"model":              model,
			"sessionId":          envelopeID,
			"inputTokens":        ev.InputTokens,
			"outputTokens":       ev.OutputTokens,
			"reasoningTokens":    ev.ReasoningTokens,
			"cacheReadTokens":    cacheRead,
			"cacheWriteTokens":   cacheWrite,
			"webSearchRequests":  ev.WebSearchRequests,
			"costNanoUsd":        ev.CostNanoUSD,
			"settledCostNanoUsd": settledNano,
			"unpricedSteps":      ev.UnpricedSteps,
		}
		if ev.PricingSource != "" {
			update["pricingSource"] = ev.PricingSource
		}
		if ev.Agent != "" {
			update["agent"] = ev.Agent
		}
		if len(ev.ByModel) > 0 {
			update["byModel"] = ev.ByModel
		}
		if budget := acpSessionBudgetPayload(spendDir, envelopeID); budget != nil {
			update["sessionBudget"] = budget
		}
		_ = k.server.sendNotification("session/update", map[string]any{
			"sessionId": k.sessionID,
			"update":    update,
		})
	}
}

// --- ui.Approver -> ACP session/request_permission bridge (fail-closed) ---

type acpApprover struct {
	server    *acpServer
	sessionID string
}

func (a *acpApprover) Approve(ctx context.Context, req ui.Request) (ui.Decision, error) {
	// Hard deny rules can NEVER be bypassed by any ACP client response.
	if !req.Grantable {
		return ui.Decision{
			Allow:  false,
			Reason: "blocked by hard rule",
		}, nil
	}

	rpcID := a.server.nextReqID.Add(1)
	idKey := fmt.Sprintf("%d", rpcID)
	replyCh := make(chan acpPermReply, 1)

	a.server.permMu.Lock()
	a.server.pendingPerms[idKey] = replyCh
	a.server.permMu.Unlock()

	defer func() {
		a.server.permMu.Lock()
		delete(a.server.pendingPerms, idKey)
		a.server.permMu.Unlock()
	}()

	title := req.Rule
	if req.Path != "" {
		if title != "" {
			title = title + ": " + req.Path
		} else {
			title = req.Path
		}
	}
	if title == "" {
		title = "Approval required"
	}

	toolCall := map[string]any{
		"toolCallId": req.ID,
		"title":      title,
		"kind":       req.SubjectLabel(),
		"rawInput": map[string]any{
			"rule":    req.Rule,
			"path":    req.Path,
			"subject": req.Subject,
			"reason":  req.Reason,
		},
	}
	if req.Path != "" && req.Subject != "command" {
		toolCall["locations"] = []map[string]any{{"path": req.Path}}
	}

	err := a.server.writeFrame(acpRequestFrame{
		JSONRPC: "2.0",
		ID:      rpcID,
		Method:  "session/request_permission",
		Params: map[string]any{
			"sessionId": a.sessionID,
			"toolCall":  toolCall,
			"options": []map[string]any{
				{"optionId": "allow-once", "name": "Allow once", "kind": "allow_once"},
				{"optionId": "reject-once", "name": "Reject", "kind": "reject_once"},
			},
		},
	})
	if err != nil {
		return ui.Decision{Allow: false, Reason: "failed to send permission request"}, nil
	}

	select {
	case <-ctx.Done():
		return ui.Decision{Allow: false, Reason: "cancelled"}, nil
	case reply, ok := <-replyCh:
		if !ok || reply.err != nil {
			return ui.Decision{Allow: false, Reason: "denied or disconnected"}, nil
		}
		if parseACPPermissionAllowed(reply.result) {
			return ui.Decision{
				Allow:  true,
				Reason: "approved via ACP session/request_permission",
				By:     "acp-client",
			}, nil
		}
		return ui.Decision{Allow: false, Reason: "rejected by ACP client"}, nil
	}
}

func (s *acpServer) deliverPermReply(rawID json.RawMessage, reply acpPermReply) {
	idKey := normalizeJSONRPCID(rawID)
	s.permMu.Lock()
	ch := s.pendingPerms[idKey]
	s.permMu.Unlock()
	if ch != nil {
		select {
		case ch <- reply:
		default:
		}
	}
}

func normalizeJSONRPCID(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var unquoted string
		if json.Unmarshal(raw, &unquoted) == nil {
			return unquoted
		}
	}
	return s
}

func parseACPPermissionAllowed(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var wrapped struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil {
		if wrapped.Outcome.Outcome == "selected" && wrapped.Outcome.OptionID == "allow-once" {
			return true
		}
	}
	var flat struct {
		Outcome  string `json:"outcome"`
		OptionID string `json:"optionId"`
	}
	if err := json.Unmarshal(raw, &flat); err == nil {
		if flat.Outcome == "selected" && flat.OptionID == "allow-once" {
			return true
		}
	}
	return false
}

// --- Real Manvi turn execution ---

func (s *acpServer) executeTurn(ctx context.Context, sess *acpSession, promptText string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error) {
	if s.opts.model != "" {
		_ = os.Setenv("MANVI_MODEL", s.opts.model)
	}
	native, pipeline, err := agentTools(s.reg, approver, sess.id)
	if err != nil {
		return acpTurnResult{}, err
	}
	env, err := buildRunEnv(ctx, s.notes, s.reg, pipeline)
	if err != nil {
		return acpTurnResult{}, err
	}
	defer func() {
		if native.Session().TaskID == "" {
			return
		}
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer releaseCancel()
		_ = pipeline.Run(releaseCtx, tools.Call{
			ID: "shutdown", Name: "devcouncil_release_task", Arguments: []byte(`{}`),
		})
	}()

	envelopeSessionID := resolveSessionEnvelope(sess.id)
	if acpS, ok := sink.(*acpSink); ok {
		acpS.setTelemetryContext(env.provider.Name(), env.model, envelopeSessionID, "")
	}
	sess.log.Observe(ui.ProjectSink(sink))

	coreOnly := coreToolsOnly(s.reg, env.provider.Name())
	dynamic := dynamicToolsEnabled(s.reg, env.provider.Name())
	if dynamic {
		pipeline.EnableDynamic()
	}
	subRunner, caps := harnessFor(pipeline)
	promptOpts := PromptOptions{
		Provider:           env.provider.Name(),
		TaskToolsOffered:   taskToolsOffered(pipeline, coreOnly),
		BatchOffered:       batchToolOffered(pipeline, coreOnly),
		DynamicTools:       dynamic,
		ActiveGroups:       pipeline.ActiveGroups(),
		CodeMapAvailable:   codeMapAvailable(caps, pipeline, dynamic, coreOnly),
		DocLookupAvailable: caps.DocLookup,
		Areas:              caps.Areas,
	}
	spec := resolveTurnInputs(ctx, s.reg, turnInputs{
		skills: native, repoRead: native.RepoReader, root: native.Root(), roles: native.Roles(), pipeline: pipeline,
	}, &sess.turn, &promptOpts)
	systemPrompt, promptReport, _ := assemblePromptReported(s.reg, promptOpts)
	_ = recordPromptAssembly(sess.log, promptReport, systemPrompt, promptTokenBudget(s.reg, env.provider.Name()), spec)

	meter := &subAgentMeter{}
	if subRunner != nil {
		cfg := env.subAgentConfig(s.reg, pipeline, native, meter, coreOnly)
		cfg.systemPrompt = systemPrompt
		cfg.sessionID = envelopeSessionID
		cfg.sink = sink
		subRunner.attach(cfg)
	}

	maxSteps := 500
	if n, _, err := s.reg.Int(flags.MaxSteps); err == nil && n > 0 {
		maxSteps = n
	}

	loop, err := newTurnLoop(turnFace{
		maxSteps: maxSteps,
		check: &sensor{
			native: native, log: sess.log, flags: s.reg,
			command: operatorVerifyCommand(),
		},
	}, turnDeps{
		provider: env.provider, models: env.models, model: env.model,
		effort: env.effort, effortCeiling: env.effortCeiling,
		systemPrompt:    systemPrompt,
		sessionID:       envelopeSessionID,
		coreToolsOnly:   coreOnly,
		assertInvariant: assertInvariant(s.reg),
		log:             sess.log, tools: pipeline,
	})
	if err != nil {
		return acpTurnResult{}, err
	}

	outcome, err := loop.Run(ctx, llm.Message{
		Role:    llm.RoleUser,
		Content: userContent(promptText, nil),
	})
	if err != nil {
		return acpTurnResult{}, fmt.Errorf("%s", env.scrubber.Clean(err.Error()))
	}

	own := turnUsage(env.provider, env.model, outcome)
	sink.Emit(usageEvent(own, meter.ByModel()))
	total := own
	total.Add(meter.Total())

	usagePayload := buildACPTurnUsage(env.provider.Name(), env.model, total)
	usagePayload["schemaVersion"] = acpUsageSchemaVersion
	usagePayload["sessionId"] = envelopeSessionID
	usagePayload["reasoningTokens"] = outcome.Usage.ReasoningTokens
	usagePayload["webSearchRequests"] = outcome.Usage.WebSearchRequests
	if settledNano, ok := usagePayload["settledCostNanoUsd"].(int64); ok && settledNano == 0 && total.CostNanoUSD > 0 {
		usagePayload["settledCostNanoUsd"] = total.CostNanoUSD
	}
	if budget := acpSessionBudgetPayload("", envelopeSessionID); budget != nil {
		usagePayload["sessionBudget"] = budget
	}
	var totalCostUSD *float64
	if total.CostNanoUSD > 0 || (total.UnpricedSteps == 0 && outcome.Steps > 0) {
		v := float64(total.CostNanoUSD) / 1_000_000_000.0
		totalCostUSD = &v
	}
	return acpTurnResult{
		StopReason:   acpStopReason(outcome),
		Usage:        usagePayload,
		TotalCostUSD: totalCostUSD,
	}, nil
}

func buildACPTurnUsage(provider, model string, total devcouncil.SubAgentUsage) map[string]any {
	return map[string]any{
		"inputTokens":        total.InputTokens,
		"outputTokens":       total.OutputTokens,
		"cacheReadTokens":    total.CacheReadTokens,
		"cacheWriteTokens":   total.CacheWriteTokens,
		"costNanoUsd":        total.CostNanoUSD,
		"settledCostNanoUsd": total.SettledCostNanoUSD,
		"unpricedSteps":      total.UnpricedSteps,
		"model":              model,
		"provider":           provider,
	}
}

func acpStopReason(outcome agent.Outcome) string {
	switch {
	case outcome.FinalTruncated:
		return "max_tokens"
	case outcome.TruncatedBySteps:
		return "max_turn_requests"
	case outcome.StopReason == llm.StopRefusal:
		return "refusal"
	default:
		return "end_turn"
	}
}

func buildVersion() string {
	if v := strings.TrimSpace(stampedVersion); v != "" {
		return v
	}
	return "dev"
}
