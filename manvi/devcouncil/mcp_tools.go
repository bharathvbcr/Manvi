package devcouncil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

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
				`{"type":"object","properties":{"server_name":{"type":"string","description":"optional server name to filter by"}},"required":[],"additionalProperties":false}`),
			Group:      tools.GroupMCP,
			ThirdParty: true,
			ReadOnly:   true,
			Handler:    r.mcpListTools,
			Extended:   true,
		},
		{
			Schema: schema("mcp_call_tool",
				"Call a tool on an external MCP 2.0 server or Open Plugin over stateless JSON-RPC.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"target MCP server name"},"tool_name":{"type":"string","description":"tool name to invoke"},"arguments":{"type":"object","description":"tool arguments object"}},"required":["server_name","tool_name","arguments"],"additionalProperties":false}`),
			Group:      tools.GroupMCP,
			ThirdParty: true,
			Handler:    r.mcpCallTool,
			Extended:   true,
		},
		{
			Schema: schema("mcp_list_resources",
				"List resources exposed by a target MCP server.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"target MCP server name"}},"required":["server_name"],"additionalProperties":false}`),
			Group:      tools.GroupMCP,
			ThirdParty: true,
			ReadOnly:   true,
			Handler:    r.mcpListResources,
			Extended:   true,
		},
		{
			Schema: schema("mcp_read_resource",
				"Read the contents of a resource from a target MCP server by URI.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"target MCP server name"},"uri":{"type":"string","description":"resource URI"}},"required":["server_name","uri"],"additionalProperties":false}`),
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
	var denials []tools.Denial
	gatedCount := 0
	surveyed := make([]string, 0, len(names))
	decided := make(map[string]bool, len(names))
	var decisions []policy.Decision
	for _, name := range names {
		if survey.NeedsGate(name) {
			gatedCount++
			target := mcpListToolsTarget(name)
			decision, refused := r.gateMCPAccess(ctx, "listing MCP tools", target)
			if refused != nil {
				refusedBy[name] = refused.Text
				if refused.Blocked {
					denials = append(denials, tools.Denial{
						Rule:     refused.Rule,
						Severity: refused.Severity,
						Reason:   refused.Text,
						Target:   target,
					})
				}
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
	succeeded := false
	for _, entry := range listed {
		byName[entry.Server] = entry
		if entry.Error == "" {
			succeeded = true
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
	if len(denials) > 0 {
		result.Denials = denials
		if gatedCount > 0 && len(denials) == gatedCount && !succeeded {
			result.IsError = true
			result.Blocked = true
			result.Rule = denials[0].Rule
			result.Severity = denials[0].Severity
		}
	}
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
	if args.Arguments == nil {
		return tools.Errorf("arguments is required")
	}
	if err := checkMCPName("server_name", args.ServerName); err != nil {
		return tools.Errorf("%v", err)
	}
	if err := checkMCPName("tool_name", args.ToolName); err != nil {
		return tools.Errorf("%v", err)
	}

	rawArgs := bytes.TrimSpace(args.Arguments)
	if len(rawArgs) == 0 {
		return tools.Errorf("arguments is required and must be a JSON object")
	}
	if bytes.Equal(rawArgs, []byte("null")) {
		return tools.Errorf("arguments must be a JSON object, not null")
	}
	if rawArgs[0] != '{' {
		return tools.Errorf("arguments must be a JSON object")
	}
	var toolArgs map[string]any
	if err := json.Unmarshal(rawArgs, &toolArgs); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if toolArgs == nil {
		return tools.Errorf("arguments must be a JSON object")
	}

	mgr := r.getMCPManager()
	// Asked before the gate so that a surface with no manager keeps reporting
	// the configuration fault it has, rather than a policy refusal for a call
	// that was never going to reach a server.
	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("calling MCP tool %s/%s: %v", args.ServerName, args.ToolName, err)
	}

	// Validate against cached InputSchema before policy gating so invalid calls
	// fail locally without triggering approval prompts.
	if tool, ok := mgr.CachedTool(args.ServerName, args.ToolName); ok && len(tool.InputSchema) > 0 {
		if err := mcp.ValidateToolArguments(tool.InputSchema, toolArgs); err != nil {
			return tools.Errorf("invalid arguments for %s/%s: %v", args.ServerName, args.ToolName, err)
		}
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

	res, err := mgr.CallTool(ctx, args.ServerName, args.ToolName, toolArgs)
	if err != nil {
		return annotate(tools.Result{
			Text:    fmt.Sprintf("calling MCP tool %s/%s: %v", args.ServerName, args.ToolName, err),
			IsError: true,
		}, decision)
	}

	outText, truncated := renderMCPResult(res)
	if outText == "" {
		if res.IsError {
			outText = fmt.Sprintf("tool %s/%s returned an error with no content", args.ServerName, args.ToolName)
		} else {
			outText = fmt.Sprintf("tool %s/%s completed successfully", args.ServerName, args.ToolName)
		}
	}
	if truncated != "" {
		// Said out loud, and inside the text the model reads. A capped sample
		// presented as the whole reply is how a partial answer comes to be
		// treated as a complete one.
		outText += "\n[" + truncated + "]"
	}

	return annotate(tools.Result{
		Text:    outText,
		IsError: res.IsError,
	}, decision)
}

const maxMCPMetaPreview = 200

// renderMCPContent flattens content blocks into text, bounded, saying so when
// it had to cut.
func renderMCPContent(blocks []mcp.ContentBlock) (text string, truncated string) {
	return renderMCPResult(&mcp.CallToolResult{Content: blocks})
}

// renderMCPResult flattens an MCP 2025-11-25 CallToolResult (content blocks and
// structuredContent) into bounded, hygiene-escaped text, truncating on a valid
// UTF-8 rune boundary and reporting any cuts or skipped unknown block types.
func renderMCPResult(res *mcp.CallToolResult) (text string, truncated string) {
	if res == nil {
		return "", ""
	}
	blocks := res.Content
	notes := make([]string, 0, 2)
	if len(blocks) > maxMCPContentParts {
		notes = append(notes, fmt.Sprintf("the server returned %d content blocks; only the first %d are shown",
			len(blocks), maxMCPContentParts))
		blocks = blocks[:maxMCPContentParts]
	}

	var b strings.Builder
	cut := false
	appendPart := func(part string) bool {
		if part == "" {
			return true
		}
		if b.Len() > 0 {
			if b.Len() >= maxMCPResultBytes {
				cut = true
				return false
			}
			b.WriteByte('\n')
		}
		if remaining := maxMCPResultBytes - b.Len(); len(part) > remaining {
			if remaining > 0 {
				b.WriteString(truncateUTF8Bytes(part, remaining))
			}
			cut = true
			return false
		}
		b.WriteString(part)
		return true
	}

	for _, block := range blocks {
		part := renderMCPBlock(block)
		if part == "" {
			continue
		}
		if !appendPart(part) {
			break
		}
	}

	if !cut {
		if structured := renderMCPStructuredContent(res.StructuredContent); structured != "" {
			appendPart(structured)
		}
	}

	if cut {
		notes = append(notes, fmt.Sprintf("the reply was cut at %d bytes; this is not the whole of what "+
			"the server returned", maxMCPResultBytes))
	}
	return b.String(), strings.Join(notes, "; ")
}

func renderMCPBlock(block mcp.ContentBlock) string {
	switch block.Type {
	case "text":
		if block.Text == "" {
			return ""
		}
		return hygiene.Escape(block.Text)
	case "image", "audio":
		if block.Data != "" {
			mime := escapeMCPMeta(block.MIMEType)
			if mime == "" {
				mime = block.Type
			}
			return fmt.Sprintf("[%s data: %d bytes]", mime, len(block.Data))
		}
		return fmt.Sprintf("[%s content: empty]", escapeMCPMeta(block.Type))
	case "resource":
		return renderMCPEmbeddedResource(block.Resource)
	case "resource_link":
		return renderMCPResourceLink(block)
	case "":
		switch {
		case block.Text != "":
			return hygiene.Escape(block.Text)
		case block.Data != "":
			return fmt.Sprintf("[%s data: %d bytes]", escapeMCPMeta(block.MIMEType), len(block.Data))
		case block.Resource != nil:
			return renderMCPEmbeddedResource(block.Resource)
		case block.URI != "":
			return renderMCPResourceLink(block)
		default:
			return "[skipped unsupported content block type: (empty)]"
		}
	default:
		return fmt.Sprintf("[skipped unsupported content block type: %s]", escapeMCPMeta(block.Type))
	}
}

func renderMCPEmbeddedResource(res *mcp.ResourceContent) string {
	if res == nil {
		return "[resource: empty]"
	}
	uri := escapeMCPMeta(res.URI)
	mime := escapeMCPMeta(res.MIMEType)
	var header string
	switch {
	case uri != "" && mime != "":
		header = fmt.Sprintf("[resource %s (%s)]", uri, mime)
	case uri != "":
		header = fmt.Sprintf("[resource %s]", uri)
	case mime != "":
		header = fmt.Sprintf("[resource (%s)]", mime)
	default:
		header = "[resource]"
	}
	switch {
	case res.Text != "":
		return header + "\n" + hygiene.Escape(res.Text)
	case res.Blob != "":
		return fmt.Sprintf("%s [blob: %d bytes]", header, len(res.Blob))
	default:
		return header + " [empty]"
	}
}

func renderMCPResourceLink(block mcp.ContentBlock) string {
	fields := make([]string, 0, 5)
	if uri := escapeMCPMeta(block.URI); uri != "" {
		fields = append(fields, uri)
	}
	if name := escapeMCPMeta(block.Name); name != "" {
		fields = append(fields, "name="+name)
	}
	if title := escapeMCPMeta(block.Title); title != "" {
		fields = append(fields, "title="+title)
	}
	if mime := escapeMCPMeta(block.MIMEType); mime != "" {
		fields = append(fields, "mimeType="+mime)
	}
	if block.Size != nil {
		fields = append(fields, fmt.Sprintf("size=%d bytes", *block.Size))
	}
	desc := escapeMCPMeta(block.Description)
	if len(fields) == 0 && desc == "" {
		return "[resource_link]"
	}
	var b strings.Builder
	b.WriteString("[resource_link")
	if len(fields) > 0 {
		b.WriteByte(' ')
		b.WriteString(strings.Join(fields, " "))
	}
	if desc != "" {
		b.WriteString(" — ")
		b.WriteString(desc)
	}
	b.WriteByte(']')
	return b.String()
}

func renderMCPStructuredContent(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var indented bytes.Buffer
	if json.Indent(&indented, trimmed, "", "  ") == nil {
		return "structuredContent:\n" + hygiene.EscapeJSON(indented.String())
	}
	return "structuredContent:\n" + hygiene.Escape(string(trimmed))
}

func escapeMCPMeta(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) > maxMCPMetaPreview {
		trimmed = truncateUTF8Bytes(trimmed, maxMCPMetaPreview) + "…"
	}
	return hygiene.EscapeLine(trimmed)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := s[:maxBytes]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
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
