package devcouncil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/internal/hygiene"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func (r *Registry) mcpTools() []tools.Tool {
	return []tools.Tool{
		{
			Schema: schema("mcp_list_tools",
				"List available tools from configured Model Context Protocol (MCP 2.0) servers and Open Plugins.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"optional server name to filter by"}},"required":[]}`),
			Group:      tools.GroupMCP,
			ThirdParty: true,
			ReadOnly:   true,
			Handler:    r.mcpListTools,
			Extended:   true,
		},
		{
			Schema: schema("mcp_call_tool",
				"Call a tool on an external MCP 2.0 server or Open Plugin over stateless JSON-RPC.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"target MCP server name"},"tool_name":{"type":"string","description":"tool name to invoke"},"arguments":{"type":"object","description":"tool arguments object"}},"required":["server_name","tool_name","arguments"]}`),
			Group:      tools.GroupMCP,
			ThirdParty: true,
			Handler:    r.mcpCallTool,
			Extended:   true,
		},
		{
			Schema: schema("mcp_list_resources",
				"List resources exposed by a target MCP server.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"target MCP server name"}},"required":["server_name"]}`),
			Group:      tools.GroupMCP,
			ThirdParty: true,
			ReadOnly:   true,
			Handler:    r.mcpListResources,
			Extended:   true,
		},
		{
			Schema: schema("mcp_read_resource",
				"Read the contents of a resource from a target MCP server by URI.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"target MCP server name"},"uri":{"type":"string","description":"resource URI"}},"required":["server_name","uri"]}`),
			Group:      tools.GroupMCP,
			ThirdParty: true,
			ReadOnly:   true,
			Handler:    r.mcpReadResource,
			Extended:   true,
		},
	}
}

// getMCPManager returns the manager this surface was built with, and refuses
// rather than improvising one when it was built without.
//
// It used to construct a manager and auto-discover servers whenever Deps.MCP
// was nil, which made mcp.enabled unenforceable through this path: the setting
// is applied where the manager is built, so a surface that builds its own has
// already decided the question. cmd/manvi now always passes one — a live
// manager, or a disabled manager carrying the reason — so the nil case is no
// longer the harness. It is some other embedder: Waylode constructing Deps
// over the sidecar, or a caller yet to be written.
//
// Silently enabling MCP for exactly those callers is the wrong default. An
// embedder that wants MCP passes a manager; one that did not pass anything did
// not ask for servers, and discovering some on its behalf is a decision this
// package is not entitled to make. So the nil case becomes a disabled manager,
// whose refusals name the cause — distinct from the refusal an operator gets
// from mcp.enabled=false, because the remedies differ: one is a setting to
// change, the other a Deps field to populate.
func (r *Registry) getMCPManager() *mcp.Manager {
	if r.deps.MCP != nil {
		return r.deps.MCP
	}
	return mcp.NewDisabledManager(r.deps.Root,
		"this harness was built without an MCP manager (Deps.MCP is nil), so no servers were ever configured")
}

// mcpListToolsTarget is what the command gate is asked about for listing one
// server's tools: asking a server for its tools starts it, and it is an
// operation like the other three MCP tools, so it is judged like them.
func mcpListToolsTarget(server string) string {
	return fmt.Sprintf("mcp_list_tools %s", server)
}

func (r *Registry) mcpListTools(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		ServerName string `json:"server_name,omitempty"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}

	mgr := r.getMCPManager()
	if args.ServerName != "" {
		if err := checkMCPName("server_name", args.ServerName); err != nil {
			return tools.Errorf("%v", err)
		}
		// Asked before the gate, as the other MCP tools do: a missing manager is
		// a configuration fault, not a policy refusal.
		if err := mgr.Unavailable(); err != nil {
			return tools.Errorf("accessing MCP server %q: %v", args.ServerName, err)
		}
		// The gate is consulted before Client, which is what starts the process.
		// A server that cannot start — unregistered, or not authorized — is
		// refused by Client itself without one, and its refusal is the more
		// useful answer, so it is not hidden behind a policy decision about a
		// call that was never going to run.
		//
		// The survey carries one read of the authorization list to both
		// questions, and Client is told whether the gate was consulted: a server
		// that was not startable when asked and is when Client looks (an operator
		// authorized it between the two) is not started on a gate nobody
		// consulted.
		survey := mgr.BeginSurvey()
		var decision policy.Decision
		gated := survey.CanStart(args.ServerName)
		if gated {
			var refused *tools.Result
			decision, refused = r.gateMCPAccess(ctx, "listing MCP tools", mcpListToolsTarget(args.ServerName))
			if refused != nil {
				return *refused
			}
		}
		client, err := survey.Client(ctx, args.ServerName, gated)
		if err != nil {
			return annotate(tools.Errorf("accessing MCP server %q: %v", args.ServerName, err), decision)
		}
		tList, err := client.ListTools(ctx)
		if err != nil {
			return annotate(tools.Errorf("listing tools from %q: %v", args.ServerName, err), decision)
		}
		r.mcpSchemas.store(mgr, args.ServerName, tList)
		return annotate(ok(map[string]any{
			"server": args.ServerName,
			"tools":  tList,
		}), decision)
	}

	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("listing MCP tools: %v", err)
	}
	return r.listAllMCPTools(ctx, mgr)
}

// listAllMCPTools surveys every server, consulting the gate first for each one
// the survey would start. A server the gate refuses appears in the survey with
// the refusal as its Error, so it is not mistaken for a server with no tools;
// the servers that need no process (a manifest's static list) and the ones that
// cannot start (their own refusal says why) are surveyed as before.
func (r *Registry) listAllMCPTools(ctx context.Context, mgr *mcp.Manager) tools.Result {
	names := mgr.ServerNames()
	// One read of the authorization list for the whole survey: the gate is asked
	// about the servers this read says would start, and the same read decides
	// whether each of them may, so a server cannot become startable between the
	// two and be started without a gate decision.
	survey := mgr.BeginSurvey()
	refusedBy := make(map[string]string)
	surveyed := make([]string, 0, len(names))
	decided := make(map[string]bool, len(names))
	var decisions []policy.Decision
	for _, name := range names {
		if survey.NeedsGate(name) {
			decision, refused := r.gateMCPAccess(ctx, "listing MCP tools", mcpListToolsTarget(name))
			if refused != nil {
				refusedBy[name] = refused.Text
				continue
			}
			decided[name] = true
			decisions = append(decisions, decision)
		}
		surveyed = append(surveyed, name)
	}

	listed, err := survey.ListTools(ctx, surveyed, decided)
	if err != nil {
		return tools.Errorf("listing MCP tools: %v", err)
	}
	byName := make(map[string]mcp.ServerTools, len(listed))
	for _, entry := range listed {
		byName[entry.Server] = entry
		if entry.Error == "" {
			r.mcpSchemas.store(mgr, entry.Server, entry.Tools)
		}
	}
	servers := make([]mcp.ServerTools, 0, len(names))
	for _, name := range names {
		if reason, refused := refusedBy[name]; refused {
			servers = append(servers, mcp.ServerTools{Server: name, Error: reason})
			continue
		}
		servers = append(servers, byName[name])
	}

	result := ok(map[string]any{"servers": servers})
	for _, decision := range decisions {
		if !decision.Clean() {
			// One result, several judgements: it carries the first that was not
			// a plain allow, so a qualified allow still travels to the run report.
			return annotate(result, decision)
		}
	}
	return result
}

// Bounds on what one MCP tool call may return into a model's context. The
// server is a separate program and its reply is entirely its own choice.
const (
	maxMCPResultBytes  = 256 << 10
	maxMCPContentParts = 512
)

// mcpToolTarget is what the command gate is asked about for an MCP tool call.
//
// The call is gated as a command because that is what it is: an instruction to
// a separate program to do something outside this harness, with effects the
// harness cannot see. An MCP server advertising run_shell or write_file was,
// before this, a complete route around the command gate, the write gate and the
// approval prompt at once — mgr.CallTool was reached with no Gate call and no
// Approver call, and Result.Blocked could not be set on this path at all, so
// the run report had no way to show that anything had happened.
//
// The rendered form is stable and allowlistable: an operator who wants a
// particular server's tools to run without a prompt every time adds
// "mcp_call_tool weather/*" to the task or global allowed commands, exactly as
// they would for any other command.
func mcpToolTarget(server, tool string) string {
	return fmt.Sprintf("mcp_call_tool %s/%s", server, tool)
}

// checkMCPName rejects a server or tool name that could not be rendered into
// the gate's target unambiguously.
//
// Both names are attacker-influenced: the server name comes from a declaration
// file in the checked-out tree, and the tool name from the server's own
// listing. A name carrying shell metacharacters would be split by the gate's
// command-chain splitter into parts that were never one command, so the thing
// judged would not be the thing invoked. Refusing the name is the fix; sanitising
// it would leave two spellings of the same call.
func checkMCPName(kind, name string) error {
	if len(name) > 256 {
		return fmt.Errorf("%s is %d bytes, past the 256-byte limit", kind, len(name))
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_' || r == '-' || r == '.' || r == ':':
		default:
			return fmt.Errorf("%s %q contains %q; MCP names are limited to letters, digits, "+
				"and the characters _-.:", kind, name, r)
		}
	}
	return nil
}

// mcpListResourcesTarget and mcpReadResourceTarget are what the command gate is
// asked about for the two resource tools.
//
// Gated for the same reason mcp_call_tool is. The trust fix means these can
// only reach a server an operator authorized, but an authorized server is
// still a separate program the harness does not control, and a resource read
// returns bytes of that program's choosing straight into the model's context.
// "Which third-party programs may feed this model, and which of their
// resources" is a policy question, and leaving it unasked made the answer
// "all of them, always" — with nothing in the run report to show it happened.
//
// Both forms are stable and allowlistable: an operator who wants a particular
// server's resources read without a prompt adds "mcp_list_resources weather"
// and "mcp_read_resource weather *" to the task or global allowed commands.
// The URI is a separate token rather than joined to the server with "/",
// because a URI carries "/" of its own and gluing the two together would make
// "which part is the server" a question the pattern could not answer.
func mcpListResourcesTarget(server string) string {
	return fmt.Sprintf("mcp_list_resources %s", server)
}

func mcpReadResourceTarget(server, uri string) string {
	return fmt.Sprintf("mcp_read_resource %s %s", server, uri)
}

// maxMCPResourceURI bounds a URI before it is rendered into a gate target.
const maxMCPResourceURI = 2048

// checkMCPResourceURI rejects a resource URI that could not be rendered into
// the gate's target unambiguously.
//
// The URI reaches here either from the model or from a server's own resource
// listing, so it is attacker-influenced on both routes. The gate splits its
// subject into a command chain before judging it, so a URI containing ";",
// "&&", "|", a newline, "$(" or a backtick would be split into parts that were
// never one operation: the thing judged would not be the thing read. Refusing
// is the fix; sanitising would leave two spellings of the same read.
//
// The accepted set is deliberately narrower than RFC 3986 — no "?", "&", "#",
// "*", "!", "$", quotes or parentheses — which costs query-string URIs and
// buys a target that no server-supplied string can restructure. A server that
// needs one of those characters is a refusal an operator can see and answer,
// which is the direction this has to fail.
func checkMCPResourceURI(uri string) error {
	if len(uri) > maxMCPResourceURI {
		return fmt.Errorf("uri is %d bytes, past the %d-byte limit", len(uri), maxMCPResourceURI)
	}
	for _, r := range uri {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("_-.:/~%+@,=", r):
		default:
			return fmt.Errorf("uri %q contains %q; a resource URI is limited to letters, digits, "+
				"and the characters _-.:/~%%+@,= so it cannot restructure the policy target", uri, r)
		}
	}
	return nil
}

// gateMCPAccess runs one MCP operation through the command gate and returns the
// settled decision, or the refusal to hand back unchanged.
//
// Shared by the two resource tools so they cannot drift into two different
// answers for the same question. mcp_call_tool keeps its own copy of this
// sequence only because its refusal text names the tool as well as the server.
func (r *Registry) gateMCPAccess(ctx context.Context, verb, target string) (policy.Decision, *tools.Result) {
	task, refusal := r.authorisingTask(ctx, verb)
	if refusal != nil {
		return policy.Decision{}, refusal
	}
	// A gate that is not there does not mean an operation that is permitted.
	// This is an error result, not a pass — see unavailable.
	if r.deps.Gate == nil {
		res := unavailable("MCP resource policy decision",
			errors.New("this harness was built without a policy gate, so nothing was read"))
		return policy.Decision{}, &res
	}
	decision, err := r.deps.Gate.EvaluateCommand(target, task)
	if err != nil {
		res := unavailable("MCP resource policy decision", err)
		return policy.Decision{}, &res
	}
	if decision.Blocked() {
		// The subject is the operation the human is being asked to clear, not
		// the decision's own target: an approval card naming something other
		// than what will run is not consent.
		escalated, ok := r.escalate(ctx, decision, target)
		if !ok {
			res := r.refusal(decision)
			return policy.Decision{}, &res
		}
		decision = escalated
	}
	return decision, nil
}

func (r *Registry) mcpCallTool(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		ServerName string          `json:"server_name"`
		ToolName   string          `json:"tool_name"`
		Arguments  json.RawMessage `json:"arguments"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.ServerName) == "" {
		return tools.Errorf("server_name is required")
	}
	if strings.TrimSpace(args.ToolName) == "" {
		return tools.Errorf("tool_name is required")
	}
	if err := checkMCPName("server_name", args.ServerName); err != nil {
		return tools.Errorf("%v", err)
	}
	if err := checkMCPName("tool_name", args.ToolName); err != nil {
		return tools.Errorf("%v", err)
	}

	rawArgs := bytes.TrimSpace(args.Arguments)
	if len(rawArgs) == 0 || bytes.Equal(rawArgs, []byte("null")) {
		return tools.Errorf("arguments is required and must be a JSON object")
	}
	if rawArgs[0] != '{' {
		return tools.Errorf("arguments must be a JSON object")
	}
	argMap := make(map[string]any)
	if err := json.Unmarshal(rawArgs, &argMap); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}

	mgr := r.getMCPManager()
	// Asked before the gate so that a surface with no manager keeps reporting
	// the configuration fault it has, rather than a policy refusal for a call
	// that was never going to reach a server.
	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("calling MCP tool %s/%s: %v", args.ServerName, args.ToolName, err)
	}

	task, refusal := r.authorisingTask(ctx, "calling an MCP tool")
	if refusal != nil {
		return *refusal
	}

	// A gate that is not there does not mean a call that is permitted. This is
	// an error result, not a pass — see unavailable.
	if r.deps.Gate == nil {
		return unavailable("MCP tool policy decision",
			errors.New("this harness was built without a policy gate, so the call was not made"))
	}
	decision, err := r.deps.Gate.EvaluateCommand(mcpToolTarget(args.ServerName, args.ToolName), task)
	if err != nil {
		return unavailable("MCP tool policy decision", err)
	}
	if decision.Blocked() {
		// The subject is the operation the human is being asked to clear, not
		// the decision's own target: an approval card that names something
		// other than what will run is not consent.
		escalated, ok := r.escalate(ctx, decision,
			mcpToolTarget(args.ServerName, args.ToolName))
		if !ok {
			return r.refusal(decision)
		}
		decision = escalated
	}

	// Resolve and validate against the target tool's InputSchema after policy
	// authorization (so lazy tools/list never starts a server the gate refused)
	// and before sending tools/call.
	var client *mcp.Client
	compiled, serverCached, toolFound, schemaErr := r.mcpSchemas.getCompiled(mgr, args.ServerName, args.ToolName)
	if !serverCached {
		client, err = mgr.Client(ctx, args.ServerName)
		if err != nil {
			return annotate(tools.Result{
				Text:    fmt.Sprintf("calling MCP tool %s/%s: %v", args.ServerName, args.ToolName, err),
				IsError: true,
			}, decision)
		}
		tList, err := client.ListTools(ctx)
		if err != nil {
			return annotate(tools.Result{
				Text:    fmt.Sprintf("listing tools from %s before calling %s: %v", args.ServerName, args.ToolName, err),
				IsError: true,
			}, decision)
		}
		r.mcpSchemas.store(mgr, args.ServerName, tList)
		compiled, _, toolFound, schemaErr = r.mcpSchemas.getCompiled(mgr, args.ServerName, args.ToolName)
	}
	if !toolFound {
		return annotate(tools.Result{
			Text:    fmt.Sprintf("MCP tool %s/%s was not found in the server's tool listing", args.ServerName, args.ToolName),
			IsError: true,
		}, decision)
	}
	if schemaErr != nil {
		return annotate(tools.Result{
			Text:    fmt.Sprintf("MCP tool %s/%s schema error: %v", args.ServerName, args.ToolName, schemaErr),
			IsError: true,
		}, decision)
	}
	if err := validateMCPArguments(compiled, rawArgs); err != nil {
		return annotate(tools.Result{
			Text:    fmt.Sprintf("invalid arguments for MCP tool %s/%s: %v", args.ServerName, args.ToolName, err),
			IsError: true,
		}, decision)
	}

	var res *mcp.CallToolResult
	if client != nil {
		res, err = client.CallTool(ctx, args.ToolName, argMap)
	} else {
		res, err = mgr.CallTool(ctx, args.ServerName, args.ToolName, argMap)
	}
	if err != nil {
		return annotate(tools.Result{
			Text:    fmt.Sprintf("calling MCP tool %s/%s: %v", args.ServerName, args.ToolName, err),
			IsError: true,
		}, decision)
	}

	payload, notes := buildMCPEnvelope(args.ServerName, args.ToolName, res)
	var out tools.Result
	if len(notes) > 0 {
		out = okDegraded(payload, notes)
	} else {
		out = ok(payload)
	}
	if res.IsError {
		out.IsError = true
	}
	return annotate(out, decision)
}

const (
	// mcpEnvelopeDegradedHeadroom reserves enough bytes inside maxMCPResultBytes
	// for degradation notes and envelope keys so appending notes never pushes
	// the serialized JSON past the cap.
	mcpEnvelopeDegradedHeadroom = 512
	// maxMCPErrorSummaryBytes bounds the top-level "error" summary field when a
	// tool returns isError=true.
	maxMCPErrorSummaryBytes = 512
)

// buildMCPEnvelope constructs a bounded, hygiene-escaped JSON envelope from an
// MCP tools/call result, enforcing maxMCPContentParts and maxMCPResultBytes on
// valid UTF-8 rune boundaries.
func buildMCPEnvelope(server, tool string, res *mcp.CallToolResult) (map[string]any, []string) {
	if res == nil {
		res = &mcp.CallToolResult{}
	}
	blocks := res.Content
	notes := make([]string, 0, 3)
	if len(blocks) > maxMCPContentParts {
		notes = append(notes, fmt.Sprintf("the server returned %d content blocks; only the first %d are shown",
			len(blocks), maxMCPContentParts))
		blocks = blocks[:maxMCPContentParts]
	}

	payload := map[string]any{
		"server":   server,
		"tool":     tool,
		"content":  []map[string]any{},
		"is_error": res.IsError,
	}
	if res.IsError {
		payload["error"] = mcpErrorSummary(server, tool, blocks)
	}

	baseBytes, _ := json.Marshal(payload)
	remaining := maxMCPResultBytes - len(baseBytes) - mcpEnvelopeDegradedHeadroom
	if remaining < 0 {
		remaining = 0
	}

	contentOut := make([]map[string]any, 0, len(blocks))
	var resourcesOut []map[string]any
	bytesCut := false

	for _, block := range blocks {
		entry, isResource, okEntry := normalizeMCPBlock(block)
		if !okEntry {
			continue
		}
		if isResource && len(resourcesOut) == 0 {
			// Account for the ,"resources":[] key overhead the first time a
			// resource is added.
			remaining -= len(`,"resources":[]`)
			if remaining < 0 {
				remaining = 0
			}
		}
		fitted, cut := fitMCPEntry(entry, remaining)
		if fitted != nil {
			marshaled, _ := json.Marshal(fitted)
			if isResource {
				resourcesOut = append(resourcesOut, fitted)
			} else {
				contentOut = append(contentOut, fitted)
			}
			remaining -= len(marshaled) + 1
			if remaining < 0 {
				remaining = 0
			}
		}
		if cut {
			bytesCut = true
			break
		}
	}

	if rawSC := bytes.TrimSpace(res.StructuredContent); len(rawSC) > 0 && !bytes.Equal(rawSC, []byte("null")) {
		if !json.Valid(rawSC) {
			notes = append(notes, "the server returned invalid structuredContent JSON; it was omitted")
		} else {
			escapedSC := hygiene.EscapeJSON(string(rawSC))
			needed := len(escapedSC) + len(`,"structured_content":`)
			if needed <= remaining {
				payload["structured_content"] = json.RawMessage(escapedSC)
				remaining -= needed
			} else {
				notes = append(notes, fmt.Sprintf("structured_content (%d bytes) was omitted because the reply hit the %d-byte cap",
					len(escapedSC), maxMCPResultBytes))
			}
		}
	}

	if bytesCut {
		notes = append(notes, fmt.Sprintf("the reply was cut at %d bytes; this is not the whole of what "+
			"the server returned", maxMCPResultBytes))
	}

	payload["content"] = contentOut
	if len(resourcesOut) > 0 {
		payload["resources"] = resourcesOut
	}
	return payload, notes
}

func mcpErrorSummary(server, tool string, blocks []mcp.ContentBlock) string {
	for _, b := range blocks {
		if t := strings.TrimSpace(b.Text); t != "" {
			escaped := hygiene.Escape(t)
			if len(escaped) > maxMCPErrorSummaryBytes {
				return truncateUTF8Bytes(escaped, maxMCPErrorSummaryBytes) + "…"
			}
			return escaped
		}
	}
	return fmt.Sprintf("MCP tool %s/%s returned an error with empty content", server, tool)
}

func normalizeMCPBlock(block mcp.ContentBlock) (entry map[string]any, isResource bool, ok bool) {
	switch {
	case block.Type == "resource" || block.Resource != nil:
		if block.Resource == nil {
			return nil, true, false
		}
		m := map[string]any{
			"type": "resource",
			"uri":  hygiene.Escape(block.Resource.URI),
		}
		if block.Resource.MIMEType != "" {
			m["mime_type"] = hygiene.Escape(block.Resource.MIMEType)
		}
		if block.Resource.Text != "" {
			m["text"] = hygiene.Escape(block.Resource.Text)
		}
		if block.Resource.Blob != "" {
			m["blob_bytes"] = len(block.Resource.Blob)
		}
		return m, true, true

	case block.Type == "resource_link":
		m := map[string]any{
			"type": "resource_link",
			"uri":  hygiene.Escape(block.URI),
		}
		if block.Name != "" {
			m["name"] = hygiene.Escape(block.Name)
		}
		if block.Title != "" {
			m["title"] = hygiene.Escape(block.Title)
		}
		if block.Description != "" {
			m["description"] = hygiene.Escape(block.Description)
		}
		if block.MIMEType != "" {
			m["mime_type"] = hygiene.Escape(block.MIMEType)
		}
		if block.Size != nil {
			m["size"] = *block.Size
		}
		return m, true, true

	case block.Text != "" || block.Type == "text":
		return map[string]any{
			"type": "text",
			"text": hygiene.Escape(block.Text),
		}, false, true

	case block.Data != "":
		blockType := hygiene.Escape(block.Type)
		if blockType == "" {
			blockType = "data"
		}
		m := map[string]any{
			"type":       blockType,
			"data_bytes": len(block.Data),
		}
		if block.MIMEType != "" {
			m["mime_type"] = hygiene.Escape(block.MIMEType)
		}
		return m, false, true

	default:
		return nil, false, false
	}
}

// fitMCPEntry checks whether entry fits in budget bytes when JSON-marshaled
// (including 1 byte for an array separator). If it exceeds budget and carries a
// "text" field, it binary-searches the longest valid UTF-8 prefix of "text"
// that fits. Returns (entry-or-nil, wasCut).
func fitMCPEntry(entry map[string]any, budget int) (map[string]any, bool) {
	if budget <= 1 {
		return nil, true
	}
	marshaled, err := json.Marshal(entry)
	if err != nil {
		return nil, true
	}
	if len(marshaled)+1 <= budget {
		return entry, false
	}
	text, hasText := entry["text"].(string)
	if !hasText || text == "" {
		return nil, true
	}
	// Check whether the entry fits with empty text first.
	candidate := make(map[string]any, len(entry))
	for k, v := range entry {
		candidate[k] = v
	}
	candidate["text"] = ""
	emptyBytes, err := json.Marshal(candidate)
	if err != nil || len(emptyBytes)+1 > budget {
		return nil, true
	}
	lo, hi := 0, len(text)
	best := ""
	for lo <= hi {
		mid := lo + (hi-lo)/2
		prefix := truncateUTF8Bytes(text, mid)
		candidate["text"] = prefix
		b, err := json.Marshal(candidate)
		if err == nil && len(b)+1 <= budget {
			best = prefix
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	candidate["text"] = best
	return candidate, true
}

func (r *Registry) mcpListResources(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		ServerName string `json:"server_name"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.ServerName) == "" {
		return tools.Errorf("server_name is required")
	}

	if err := checkMCPName("server_name", args.ServerName); err != nil {
		return tools.Errorf("%v", err)
	}

	mgr := r.getMCPManager()
	// Asked before the gate so that a surface with no manager keeps reporting
	// the configuration fault it has, rather than a policy refusal for a
	// listing that was never going to reach a server.
	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("listing resources on %s: %v", args.ServerName, err)
	}

	decision, refused := r.gateMCPAccess(ctx, "listing MCP resources",
		mcpListResourcesTarget(args.ServerName))
	if refused != nil {
		return *refused
	}

	// Only now: Client spawns the server process, which is itself the effect
	// the gate is there to decide about.
	client, err := mgr.Client(ctx, args.ServerName)
	if err != nil {
		return annotate(tools.Errorf("accessing server %s: %v", args.ServerName, err), decision)
	}

	res, err := client.ListResources(ctx)
	if err != nil {
		return annotate(tools.Errorf("listing resources on %s: %v", args.ServerName, err), decision)
	}

	return annotate(ok(map[string]any{
		"server":    args.ServerName,
		"resources": res,
	}), decision)
}

func (r *Registry) mcpReadResource(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		ServerName string `json:"server_name"`
		URI        string `json:"uri"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.ServerName) == "" {
		return tools.Errorf("server_name is required")
	}
	if strings.TrimSpace(args.URI) == "" {
		return tools.Errorf("uri is required")
	}

	if err := checkMCPName("server_name", args.ServerName); err != nil {
		return tools.Errorf("%v", err)
	}
	if err := checkMCPResourceURI(args.URI); err != nil {
		return tools.Errorf("%v", err)
	}

	mgr := r.getMCPManager()
	// Asked before the gate, for the reason mcp_call_tool asks first: a
	// missing manager is a configuration fault, not a policy refusal.
	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("reading resource %s on %s: %v", args.URI, args.ServerName, err)
	}

	decision, refused := r.gateMCPAccess(ctx, "reading an MCP resource",
		mcpReadResourceTarget(args.ServerName, args.URI))
	if refused != nil {
		return *refused
	}

	contents, err := mgr.ReadResource(ctx, args.ServerName, args.URI)
	if err != nil {
		return annotate(tools.Errorf("reading resource %s on %s: %v", args.URI, args.ServerName, err),
			decision)
	}

	return annotate(ok(map[string]any{
		"server":   args.ServerName,
		"uri":      args.URI,
		"contents": contents,
	}), decision)
}
