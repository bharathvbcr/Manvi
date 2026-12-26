package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

const acpProtocolVersion = 1

const maxACPLineBytes = 4 * 1024 * 1024

// maxACPPromptBytes caps the total assembled prompt size (text + embedded
// context) accepted by session/prompt, matching manvi run's 1 MiB prompt cap.
const maxACPPromptBytes = 1 << 20

var acpUsage = "manvi acp — serve Manvi over the Open Agent Client Protocol (ACP v1)\n\n" +
	"Usage:\n" +
	"  manvi acp " + clidocs.FormatFlagsSyntax(clidocs.ACPFlags, false) + "\n\n" +
	"Options:\n" +
	clidocs.FormatOptionLines(clidocs.ACPFlags, 30) +
	"  -h, --help                    Show this help\n"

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
	stdio := fs.Bool(clidocs.ACPFlagStdio.Name, true, clidocs.ACPFlagStdio.Description)
	mode := fs.String(clidocs.ACPFlagMode.Name, "", clidocs.ACPFlagMode.Description)
	permMode := fs.String(clidocs.ACPFlagMode.Aliases[0], "", "alias for "+clidocs.ACPFlagMode.Flag())
	model := fs.String(clidocs.ACPFlagModel.Name, "", clidocs.ACPFlagModel.Description)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return acpOptions{}, true, nil
		}
		return acpOptions{}, false, fmt.Errorf("manvi acp: %w\n\n%s", err, acpUsage)
	}
	if fs.NArg() > 0 {
		return acpOptions{}, false, fmt.Errorf("manvi acp: unexpected arguments %q\n\n%s", strings.Join(fs.Args(), " "), acpUsage)
	}
	chosenMode, err := resolvePermissionModeFlags(*permMode, *mode)
	if err != nil {
		return acpOptions{}, false, fmt.Errorf("manvi acp: %w\n\n%s", err, acpUsage)
	}
	return acpOptions{
		stdio: *stdio,
		mode:  chosenMode,
		model: strings.TrimSpace(*model),
	}, false, nil
}

func acpCommandOpts(in io.Reader, out, notes io.Writer, reg *flags.Registry, opts acpOptions) error {
	if err := applyPermissionMode(reg, opts.mode); err != nil {
		return fmt.Errorf("manvi acp: %w", err)
	}
	srv := newACPServer(in, out, notes, reg, opts)
	return srv.Serve(context.Background()) //nolint:gocritic // CLI entry point originates the ACP server root context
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
	return acpCommandOpts(in, out, notes, reg, opts)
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
	ProtocolVersion    uint32                `json:"protocolVersion"`
	ClientCapabilities acpClientCapabilities `json:"clientCapabilities"`
}

// acpClientCapabilities is the part of the client's initialize capabilities
// this agent reads. Per the ACP schema (schema-v1.39.0, ClientCapabilities.
// session → ClientSessionCapabilities.notices), an omitted or null
// session.notices means the client does not take "notice" session updates and
// {} means it does.
type acpClientCapabilities struct {
	Session *struct {
		Notices json.RawMessage `json:"notices"`
	} `json:"session"`
}

// takesNotices reports whether the client advertised session.notices as an
// object. Anything else — omitted, null, or a value of the wrong type, which
// the schema deserialises to the default — is not an advertisement.
func (c acpClientCapabilities) takesNotices() bool {
	if c.Session == nil {
		return false
	}
	raw := bytes.TrimSpace(c.Session.Notices)
	return len(raw) > 0 && raw[0] == '{'
}

type acpNewSessionParams struct {
	CWD string `json:"cwd"`
}

type acpEmbeddedResource struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

type acpContentBlock struct {
	Type        string               `json:"type"`
	Text        string               `json:"text,omitempty"`
	Resource    *acpEmbeddedResource `json:"resource,omitempty"`
	URI         string               `json:"uri,omitempty"`
	Name        string               `json:"name,omitempty"`
	Title       string               `json:"title,omitempty"`
	Description string               `json:"description,omitempty"`
	MIMEType    string               `json:"mimeType,omitempty"`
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
	StopReason string
	Usage      map[string]any
}

type acpTurnRunner func(ctx context.Context, sess *acpSession, prompt string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error)

type acpSession struct {
	id   string
	cwd  string
	root string
	log  *session.Log
	sink *acpSink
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

	// clientTakesNotices records that the client advertised the
	// session.notices capability at initialize, so "notice" session updates
	// may be sent to it.
	clientTakesNotices atomic.Bool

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
		if err := json.Unmarshal(raw, &params); err != nil {
			// A malformed initialize still gets an answer, as it always has;
			// it advertises nothing, so no capability is assumed from it.
			params = acpInitializeParams{}
		}
	}
	s.clientTakesNotices.Store(params.ClientCapabilities.takesNotices())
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

func validateACPCWD(raw string) (string, error) {
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("invalid cwd %q: %w", raw, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("invalid cwd %q: %w", raw, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("invalid cwd %q: not a directory", raw)
	}
	f, err := os.Open(abs) // #nosec G304 -- validateACPCWD checks readability of caller-supplied session cwd
	if err != nil {
		return "", fmt.Errorf("inaccessible cwd %q: %w", raw, err)
	}
	_ = f.Close()
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return filepath.Clean(abs), nil
}

func resolveACPSessionRoot(cwd string, explicit bool) string {
	if explicit {
		return findProjectRootFrom(cwd)
	}
	return findProjectRoot(cwd)
}

func (s *acpServer) handleSessionNew(id json.RawMessage, raw json.RawMessage) {
	var params acpNewSessionParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			_ = s.sendError(id, -32602, "invalid session/new params: "+err.Error())
			return
		}
	}
	rawCWD := strings.TrimSpace(params.CWD)
	explicitCWD := rawCWD != ""
	if !explicitCWD {
		wd, err := os.Getwd()
		if err != nil {
			_ = s.sendError(id, -32602, "failed to resolve working directory: "+err.Error())
			return
		}
		rawCWD = wd
	}
	cwd, err := validateACPCWD(rawCWD)
	if err != nil {
		_ = s.sendError(id, -32602, err.Error())
		return
	}
	root := resolveACPSessionRoot(cwd, explicitCWD)
	if err := verifyStateDirFor(root); err != nil {
		_ = s.sendError(id, -32602, "unsafe state directory for session cwd: "+err.Error())
		return
	}
	sessID, err := session.NewID()
	if err != nil {
		_ = s.sendError(id, -32603, "failed to allocate session id: "+err.Error())
		return
	}
	sink := &acpSink{server: s, sessionID: sessID}
	sess := &acpSession{
		id:   sessID,
		cwd:  cwd,
		root: root,
		log:  newSessionLog(),
		sink: sink,
	}
	sess.log.Observe(ui.ProjectSink(sink))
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

	promptText, err := buildACPPromptText(params.Prompt, maxACPPromptBytes)
	if err != nil {
		_ = s.sendError(id, -32602, err.Error())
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
		var finishOnce sync.Once
		finishTurn := func() {
			finishOnce.Do(func() {
				cancel()
				sess.sink.flush()
				sess.sink.resetActiveTool()
				sess.mu.Lock()
				sess.busy = false
				sess.cancelTurn = nil
				sess.mu.Unlock()
			})
		}
		defer finishTurn()

		approver := &acpApprover{server: s, sessionID: sess.id}

		res, err := s.runTurn(turnCtx, sess, promptText, sess.sink, approver)
		cancelled := err != nil && (errors.Is(err, context.Canceled) || turnCtx.Err() != nil)
		finishTurn()
		if err != nil {
			if cancelled {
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
		_ = s.sendResult(id, payload)
	}()
}

// --- ui.Sink -> ACP session/update bridge ---

type acpSink struct {
	server    *acpServer
	sessionID string
	// streamMu covers stream and the sending of what it hands on, so that a
	// child's event cannot overtake text released ahead of it.
	streamMu sync.Mutex
	// stream keeps the end of a reply back while it could begin a credential.
	// The session log scrubbed each piece alone, so a value cut between two is
	// still in them. A turn sets its scrubber.
	stream   ui.Stream
	mu       sync.Mutex
	toolSeq  uint64
	activeID string
}

// watch sets the scrubber the client's text goes through.
func (k *acpSink) watch(s *credentials.Scrubber) {
	k.streamMu.Lock()
	defer k.streamMu.Unlock()
	k.stream.Secrets = s
}

// flush sends text still kept back, for a turn that ended without saying so.
func (k *acpSink) flush() {
	k.streamMu.Lock()
	defer k.streamMu.Unlock()
	k.stream.End(k.send)
}

func (k *acpSink) resetActiveTool() {
	k.mu.Lock()
	k.activeID = ""
	k.mu.Unlock()
}

// emitNotice carries a notice to the client in a form the ACP schema
// (schema-v1.39.0) defines.
//
// A client that advertised session.notices gets a "notice" session update:
// severity (warning when the notice names a degraded check, info otherwise)
// and title are the schema's required fields, description its optional plain
// text, and the degraded checks and sub-agent ride in _meta. The schema says
// an agent MUST NOT send that update to any other client, and that it may use
// an agent message instead when the information should still reach the user.
// So, for a client without the capability, a degraded notice — a stream
// retried after partial output, an empty response asked again — goes out as
// an agent_message_chunk set off on its own line, because it explains text
// the client has already shown; an informational one is dropped, as every
// notice was before.
func (k *acpSink) emitNotice(ev ui.Event) {
	if ev.Text == "" {
		return
	}
	degraded := len(ev.Degraded) > 0
	if k.server.clientTakesNotices.Load() {
		severity := "info"
		if degraded {
			severity = "warning"
		}
		update := map[string]any{
			"sessionUpdate": "notice",
			"severity":      severity,
			"title":         ev.Text,
		}
		if ev.Detail != "" {
			update["description"] = ev.Detail
		}
		meta := map[string]any{}
		if degraded {
			meta["degraded"] = ev.Degraded
		}
		if ev.Agent != "" {
			meta["agent"] = ev.Agent
		}
		if len(meta) > 0 {
			update["_meta"] = map[string]any{"manvi": meta}
		}
		_ = k.server.sendNotification("session/update", map[string]any{
			"sessionId": k.sessionID,
			"update":    update,
		})
		return
	}
	if !degraded {
		return
	}
	_ = k.server.sendNotification("session/update", map[string]any{
		"sessionId": k.sessionID,
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content": map[string]any{
				"type": "text",
				"text": "\n[" + ev.Text + "]\n",
			},
		},
	})
}

func (k *acpSink) Emit(ev ui.Event) {
	k.streamMu.Lock()
	defer k.streamMu.Unlock()
	k.stream.Next(ev, k.send)
}

// send passes one event to the client. Callers hold k.streamMu.
func (k *acpSink) send(ev ui.Event) {
	if k.stream.Secrets != nil && (ev.Kind == ui.KindText || ev.Kind == ui.KindReasoning) {
		ev.Text = k.stream.Secrets.Clean(ev.Text)
	}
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
	case ui.KindNotice:
		k.emitNotice(ev)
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
		k.activeID = ""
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
	case ui.KindStepUsage:
		if ev.NoResponse {
			return
		}
		update := map[string]any{
			"sessionUpdate":      "usage_update",
			"scope":              "step",
			"inputTokens":        ev.InputTokens,
			"outputTokens":       ev.OutputTokens,
			"cacheReadTokens":    ev.CacheReadTokens,
			"cacheWriteTokens":   ev.CacheWriteTokens,
			"reasoningTokens":    ev.ReasoningTokens,
			"costNanoUsd":        ev.CostNanoUSD,
			"settledCostNanoUsd": ev.SettledCostNanoUSD,
			"unpricedSteps":      ev.UnpricedSteps,
		}
		if ev.PricingSource != "" {
			update["pricingSource"] = ev.PricingSource
		}
		if ev.Model != "" {
			update["model"] = ev.Model
		}
		if ev.Agent != "" {
			update["agent"] = ev.Agent
		}
		_ = k.server.sendNotification("session/update", map[string]any{
			"sessionId": k.sessionID,
			"update":    update,
		})
	case ui.KindUsage:
		cacheRead := ev.CacheReadTokens
		cacheWrite := ev.CacheWriteTokens
		if cacheRead == 0 && cacheWrite == 0 && len(ev.ByModel) > 0 {
			for _, m := range ev.ByModel {
				cacheRead += m.CacheReadTokens
				cacheWrite += m.CacheWriteTokens
			}
		}
		update := map[string]any{
			"sessionUpdate":      "usage_update",
			"scope":              "turn",
			"inputTokens":        ev.InputTokens,
			"outputTokens":       ev.OutputTokens,
			"cacheReadTokens":    cacheRead,
			"cacheWriteTokens":   cacheWrite,
			"costNanoUsd":        ev.CostNanoUSD,
			"settledCostNanoUsd": ev.SettledCostNanoUSD,
			"unpricedSteps":      ev.UnpricedSteps,
		}
		if ev.PricingSource != "" {
			update["pricingSource"] = ev.PricingSource
		}
		if ev.Model != "" {
			update["model"] = ev.Model
		}
		if len(ev.ByModel) > 0 {
			update["byModel"] = ev.ByModel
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
	// Plan mode is strictly read-only: deny mutating approval requests without
	// asking the ACP client, while still allowing clarifying questions.
	if a.server != nil && isPlanPermissionMode(a.server.opts.mode) && !req.IsQuestion() {
		return ui.Decision{
			Allow:  false,
			Reason: "denied in plan mode (read-only)",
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
	if err := applyPermissionMode(s.reg, s.opts.mode); err != nil {
		return acpTurnResult{}, err
	}
	if s.opts.model != "" {
		_ = os.Setenv("MANVI_MODEL", s.opts.model)
	}
	root := sess.root
	if root == "" {
		if sess.cwd != "" {
			root = resolveACPSessionRoot(sess.cwd, true)
		} else {
			root = projectRoot()
		}
	}
	if err := verifyStateDirFor(root); err != nil {
		return acpTurnResult{}, err
	}
	native, pipeline, err := agentTools(ctx, s.reg, approver, sess.id, root)
	if err != nil {
		return acpTurnResult{}, err
	}
	planMode := isPlanPermissionMode(s.opts.mode)
	if planMode {
		pipeline = readOnlyTools(pipeline)
	}
	env, err := buildRunEnv(ctx, s.notes, s.reg, pipeline)
	if err != nil {
		return acpTurnResult{}, err
	}
	sess.sink.watch(env.scrubber)
	defer func() {
		if native.Session().TaskID == "" {
			return
		}
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 10*time.Second) //nolint:gocritic // post-turn lease release must outlive a cancelled turn context
		defer releaseCancel()
		_ = pipeline.Run(releaseCtx, tools.Call{
			ID: "shutdown", Name: "devcouncil_release_task", Arguments: []byte(`{}`),
		})
	}()

	coreOnly := coreToolsOnly(s.reg, env.provider.Name())
	dynamic := dynamicToolsEnabled(s.reg, env.provider.Name())
	if dynamic {
		pipeline.EnableDynamic()
	}
	subRunner, caps := harnessFor(pipeline)
	promptOpts := PromptOptions{
		Provider:                env.provider.Name(),
		TaskToolsOffered:        taskToolsOffered(pipeline, coreOnly),
		BatchOffered:            batchToolOffered(pipeline, coreOnly),
		DynamicTools:            dynamic,
		ActiveGroups:            pipeline.ActiveGroups(),
		AvailableExtendedGroups: pipeline.ExtendedGroups(),
		CodeMapAvailable:        codeMapAvailable(caps, pipeline, dynamic, coreOnly),
		DocLookupAvailable:      caps.DocLookup,
		Areas:                   caps.Areas,
		Workspace:               currentWorkspacePaths(native.Root()),
		NavTools:                pipeline.ActiveGroupSchemas(tools.GroupNav, coreOnly),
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
		cfg.sink = sink
		cfg.sessionID = sess.id
		subRunner.attach(cfg)
	}

	maxSteps := 500
	if n, _, err := s.reg.Int(flags.MaxSteps); err == nil && n > 0 {
		maxSteps = n
	}

	loop, err := newTurnLoop(ctx, turnFace{
		maxSteps: maxSteps,
		readOnly: planMode,
		check:    buildACPSensor(native, sess.log, s.reg, spec.PostTurn),

		autoCompact: autoCompact(s.reg),
	}, turnDeps{
		provider: env.provider, models: env.models, model: env.model,
		effort: env.effort, effortCeiling: env.effortCeiling,
		systemPrompt:    systemPrompt,
		coreToolsOnly:   coreOnly,
		assertInvariant: assertInvariant(s.reg),
		sessionID:       sess.id,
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

	return finishACPTurn(outcome, maxSteps, sink, buildACPTurnUsage(env.provider.Name(), env.model, total))
}

func buildACPSensor(native pathVerifier, log *session.Log, reg *flags.Registry, postTurn *harness.PostTurnPolicy) *sensor {
	return &sensor{
		native:  native,
		log:     log,
		flags:   reg,
		policy:  postTurnPolicyFromSpec(postTurn, reg),
		command: operatorVerifyCommand(),
	}
}

func finishACPTurn(outcome agent.Outcome, maxSteps int, sink ui.Sink, usage map[string]any) (acpTurnResult, error) {
	if sink != nil {
		for _, n := range outcomeNotices(outcome, maxSteps) {
			sink.Emit(ui.Event{
				Kind:     ui.KindNotice,
				At:       time.Now().UTC(),
				Text:     n.Text,
				Degraded: n.Degraded,
			})
		}
	}
	stopReason, err := acpTurnOutcome(outcome)
	if err != nil {
		return acpTurnResult{}, err
	}
	return acpTurnResult{
		StopReason: stopReason,
		Usage:      usage,
	}, nil
}

func acpTurnOutcome(outcome agent.Outcome) (string, error) {
	status := outcomeStatus(outcome)
	if status == nil {
		return "end_turn", nil
	}
	switch {
	case outcome.FinalTruncated:
		return "max_tokens", nil
	case outcome.TruncatedBySteps:
		return "max_turn_requests", nil
	case outcome.MalformedExhausted:
		return "", status
	case outcome.FinalEmpty:
		return "", status
	case outcome.StopReason == llm.StopRefusal:
		return "refusal", nil
	default:
		return "", status
	}
}

func buildACPPromptText(blocks []acpContentBlock, maxBytes int) (string, error) {
	if maxBytes <= 0 {
		maxBytes = maxACPPromptBytes
	}
	var parts []string
	totalBytes := 0
	addPart := func(part string) error {
		if part == "" {
			return nil
		}
		sep := 0
		if len(parts) > 0 {
			sep = 1 // "\n"
		}
		if totalBytes+sep+len(part) > maxBytes {
			return fmt.Errorf("session/prompt exceeds maximum prompt size of %d bytes", maxBytes)
		}
		parts = append(parts, part)
		totalBytes += sep + len(part)
		return nil
	}

	for i, block := range blocks {
		switch block.Type {
		case "text":
			if err := validateACPText(block.Text, "text block"); err != nil {
				return "", fmt.Errorf("prompt[%d]: %w", i, err)
			}
			if block.Text == "" {
				continue
			}
			if err := addPart(block.Text); err != nil {
				return "", err
			}
		case "resource":
			formatted, err := formatACPEmbeddedResource(block.Resource, maxBytes-totalBytes)
			if err != nil {
				return "", fmt.Errorf("prompt[%d]: %w", i, err)
			}
			if err := addPart(formatted); err != nil {
				return "", err
			}
		case "resource_link":
			formatted, err := formatACPResourceLink(block)
			if err != nil {
				return "", fmt.Errorf("prompt[%d]: %w", i, err)
			}
			if err := addPart(formatted); err != nil {
				return "", err
			}
		default:
			return "", fmt.Errorf("prompt[%d]: unsupported content block type %q", i, block.Type)
		}
	}

	promptText := strings.TrimSpace(strings.Join(parts, "\n"))
	if promptText == "" {
		return "", errors.New("session/prompt requires at least one non-empty prompt block")
	}
	if len(promptText) > maxBytes {
		return "", fmt.Errorf("session/prompt exceeds maximum prompt size of %d bytes", maxBytes)
	}
	return promptText, nil
}

func validateACPText(s, label string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s contains invalid UTF-8", label)
	}
	if strings.ContainsRune(s, 0) {
		return fmt.Errorf("%s contains NUL bytes (binary content is not supported)", label)
	}
	return nil
}

func formatACPEmbeddedResource(res *acpEmbeddedResource, remaining int) (string, error) {
	if res == nil {
		return "", errors.New("resource block is missing resource payload")
	}
	uri := strings.TrimSpace(res.URI)
	mimeType := strings.TrimSpace(res.MIMEType)
	if err := validateACPText(uri, "resource uri"); err != nil {
		return "", err
	}
	if err := validateACPText(mimeType, "resource mimeType"); err != nil {
		return "", err
	}
	if res.Text != "" && res.Blob != "" {
		return "", errors.New("resource block must not set both text and blob")
	}

	var body string
	if res.Blob != "" {
		if remaining < 0 || base64.StdEncoding.DecodedLen(len(res.Blob)) > remaining+2 {
			return "", fmt.Errorf("resource blob exceeds maximum prompt size of %d bytes", maxACPPromptBytes)
		}
		decoded, err := base64.StdEncoding.DecodeString(res.Blob)
		if err != nil {
			return "", fmt.Errorf("resource blob is not valid base64: %w", err)
		}
		if !utf8.Valid(decoded) || bytes.IndexByte(decoded, 0) >= 0 {
			return "", errors.New("binary or non-UTF-8 resource blob is not supported")
		}
		body = string(decoded)
	} else {
		if err := validateACPText(res.Text, "resource text"); err != nil {
			return "", err
		}
		body = res.Text
	}

	if uri == "" && strings.TrimSpace(body) == "" {
		return "", errors.New("resource block must include uri or text content")
	}

	var header strings.Builder
	header.WriteString("[Embedded Resource")
	if uri != "" {
		header.WriteString(": ")
		header.WriteString(uri)
	}
	if mimeType != "" {
		header.WriteString(" (")
		header.WriteString(mimeType)
		header.WriteString(")")
	}
	header.WriteString("]")
	if body == "" {
		return header.String(), nil
	}
	return header.String() + "\n" + body + "\n[/Embedded Resource]", nil
}

func formatACPResourceLink(block acpContentBlock) (string, error) {
	uri := strings.TrimSpace(block.URI)
	if uri == "" {
		return "", errors.New("resource_link block requires a non-empty uri")
	}
	name := strings.TrimSpace(block.Title)
	if name == "" {
		name = strings.TrimSpace(block.Name)
	}
	mimeType := strings.TrimSpace(block.MIMEType)
	desc := strings.TrimSpace(block.Description)
	for _, field := range []struct {
		val   string
		label string
	}{
		{uri, "resource_link uri"},
		{name, "resource_link name"},
		{mimeType, "resource_link mimeType"},
		{desc, "resource_link description"},
	} {
		if err := validateACPText(field.val, field.label); err != nil {
			return "", err
		}
	}

	var b strings.Builder
	b.WriteString("[Resource Link: ")
	if name != "" {
		b.WriteString(name)
		b.WriteString(" (")
		b.WriteString(uri)
		if mimeType != "" {
			b.WriteString(", ")
			b.WriteString(mimeType)
		}
		b.WriteString(")")
	} else {
		b.WriteString(uri)
		if mimeType != "" {
			b.WriteString(" (")
			b.WriteString(mimeType)
			b.WriteString(")")
		}
	}
	b.WriteString("]")
	if desc != "" {
		b.WriteString(" — ")
		b.WriteString(desc)
	}
	return b.String(), nil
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

func buildVersion() string {
	if v := strings.TrimSpace(stampedVersion); v != "" {
		return v
	}
	return "dev"
}
