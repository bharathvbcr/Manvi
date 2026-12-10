package devcouncil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/mcp/broker"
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

// MCPDynamicToolName returns the canonical tools.Registry name for a
// dynamically synced MCP tool.
func MCPDynamicToolName(server, tool string) string {
	return fmt.Sprintf("mcp__%s__%s", server, tool)
}

// ApplyBrokerCatalog reconciles this session's tools.Registry against a live
// CatalogSnapshot pushed by the persistent MCP catalog broker. Authorized MCP
// tools are registered dynamically as Extended: true, ThirdParty: true tools
// with their full InputSchema definitions; revoked or removed servers have
// their tools removed immediately.
func (r *Registry) ApplyBrokerCatalog(snap broker.CatalogSnapshot) {
	if r.toolsReg == nil {
		return
	}

	r.mcpSyncMu.Lock()
	if r.syncedMCPServers == nil {
		r.syncedMCPServers = make(map[string]bool)
	}
	seen := make(map[string]bool, len(snap.Servers))
	for _, srv := range snap.Servers {
		if checkMCPName("server_name", srv.Server) != nil {
			continue
		}
		seen[srv.Server] = true
		r.syncedMCPServers[srv.Server] = true
		regTools := make([]tools.Tool, 0, len(srv.Tools))
		for _, ct := range srv.Tools {
			if checkMCPName("tool_name", ct.Name) != nil {
				continue
			}
			serverName := srv.Server
			toolName := ct.Name
			params := ct.InputSchema
			if len(params) == 0 || !json.Valid(params) {
				params = json.RawMessage(`{"type":"object"}`)
			}
			desc := ct.Description
			if desc == "" {
				desc = fmt.Sprintf("MCP tool %s on server %s", toolName, serverName)
			} else {
				desc = fmt.Sprintf("[MCP %s] %s", serverName, desc)
			}
			regTools = append(regTools, tools.Tool{
				Schema: llm.ToolSchema{
					Name:        MCPDynamicToolName(serverName, toolName),
					Description: desc,
					InputSchema: params,
				},
				Group:      tools.GroupMCP,
				Extended:   true,
				ThirdParty: true,
				MCPServer:  serverName,
				Handler: func(ctx context.Context, call tools.Call) tools.Result {
					var args map[string]any
					if len(call.Arguments) > 0 {
						if err := json.Unmarshal(call.Arguments, &args); err != nil {
							return tools.Errorf("bad arguments: %v", err)
						}
					}
					return r.invokeMCPTool(ctx, serverName, toolName, args)
				},
			})
		}
		r.toolsReg.SyncMCPServerTools(srv.Server, regTools)
	}

	for _, revoked := range snap.Revoked {
		delete(r.syncedMCPServers, revoked)
		r.toolsReg.RemoveMCPServerTools(revoked)
	}
	for prev := range r.syncedMCPServers {
		if !seen[prev] {
			delete(r.syncedMCPServers, prev)
			r.toolsReg.RemoveMCPServerTools(prev)
		}
	}
	r.mcpSyncMu.Unlock()
}

// getMCPManager returns the manager this surface was built with, and refuses
// rather than improvising one when it was built without.
func (r *Registry) getMCPManager() *mcp.Manager {
	if r.deps.MCP != nil {
		return r.deps.MCP
	}
	return mcp.NewDisabledManager(r.deps.Root,
		"this harness was built without an MCP manager (Deps.MCP is nil), so no servers were ever configured")
}

// Bounds on what one MCP tool call or listing may return into a model's context.
const (
	maxMCPResultBytes  = broker.MaxPayloadBytes
	maxMCPContentParts = broker.MaxToolContentParts
)

func checkMCPName(kind, name string) error {
	return policy.ValidateCapabilityName(kind, name)
}

// maxMCPResourceURI bounds a URI before it is evaluated by the capability gate.
const maxMCPResourceURI = policy.MaxRFC3986URILen

// checkMCPResourceURI validates a resource URI strictly against RFC 3986.
// Query strings ('?', '&') and fragments ('#') work natively because MCP
// operations are evaluated by Gate.EvaluateCapability without shell splitting.
func checkMCPResourceURI(uri string) error {
	return policy.ValidateRFC3986URI(uri)
}

// gateMCPCapability runs one structured MCP capability operation through
// Gate.EvaluateCapability and returns the settled decision, or the refusal to
// hand back unchanged.
func (r *Registry) gateMCPCapability(ctx context.Context, verb, checkLabel string, req policy.CapabilityRequest) (policy.Decision, *tools.Result) {
	task, refusal := r.authorisingTask(ctx, verb)
	if refusal != nil {
		return policy.Decision{}, refusal
	}
	if r.deps.Gate == nil {
		res := unavailable(checkLabel,
			errors.New("this harness was built without a policy gate, so the operation did not run"))
		return policy.Decision{}, &res
	}
	decision, err := r.deps.Gate.EvaluateCapability(req, task)
	if err != nil {
		res := unavailable(checkLabel, err)
		return policy.Decision{}, &res
	}
	if decision.Blocked() {
		escalated, ok := r.escalate(ctx, decision, req.Target())
		if !ok {
			res := r.refusal(decision)
			return policy.Decision{}, &res
		}
		decision = escalated
	}
	return decision, nil
}

func (r *Registry) mcpListTools(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		ServerName string `json:"server_name,omitempty"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}

	// Broker path: route through persistent broker with capability gating and 256 KiB cap.
	if r.deps.MCPBroker != nil {
		if args.ServerName != "" {
			if err := checkMCPName("server_name", args.ServerName); err != nil {
				return tools.Errorf("%v", err)
			}
			decision, refused := r.gateMCPCapability(ctx, "listing MCP tools", "MCP resource policy decision",
				policy.CapabilityRequest{Kind: policy.CapabilityMCPListTools, Server: args.ServerName})
			if refused != nil {
				return *refused
			}
			listed, err := r.deps.MCPBroker.ListTools(ctx, args.ServerName)
			if err != nil {
				return annotate(tools.Errorf("listing tools from %q: %v", args.ServerName, err), decision)
			}
			payload := map[string]any{
				"server": args.ServerName,
				"tools":  listed.Tools,
			}
			if listed.Truncated {
				payload["truncated"] = true
			}
			return annotate(ok(payload), decision)
		}
		listed, err := r.deps.MCPBroker.ListTools(ctx, "")
		if err != nil {
			return tools.Errorf("listing MCP tools: %v", err)
		}
		payload := map[string]any{"servers": listed.Servers}
		if listed.Truncated {
			payload["truncated"] = true
		}
		return ok(payload)
	}

	mgr := r.getMCPManager()
	if args.ServerName != "" {
		if err := checkMCPName("server_name", args.ServerName); err != nil {
			return tools.Errorf("%v", err)
		}
		if err := mgr.Unavailable(); err != nil {
			return tools.Errorf("accessing MCP server %q: %v", args.ServerName, err)
		}
		survey := mgr.BeginSurvey()
		var decision policy.Decision
		gated := survey.CanStart(args.ServerName)
		if gated {
			var refused *tools.Result
			decision, refused = r.gateMCPCapability(ctx, "listing MCP tools", "MCP resource policy decision",
				policy.CapabilityRequest{Kind: policy.CapabilityMCPListTools, Server: args.ServerName})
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
		bounded, truncated := broker.BoundServerTools([]mcp.ServerTools{{Server: args.ServerName, Tools: tList}}, maxMCPResultBytes)
		var outTools []mcp.Tool
		if len(bounded) > 0 {
			outTools = bounded[0].Tools
		}
		payload := map[string]any{
			"server": args.ServerName,
			"tools":  outTools,
		}
		if truncated {
			payload["truncated"] = true
		}
		return annotate(ok(payload), decision)
	}

	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("listing MCP tools: %v", err)
	}
	return r.listAllMCPTools(ctx, mgr)
}

func (r *Registry) listAllMCPTools(ctx context.Context, mgr *mcp.Manager) tools.Result {
	names := mgr.ServerNames()
	survey := mgr.BeginSurvey()
	refusedBy := make(map[string]string)
	surveyed := make([]string, 0, len(names))
	decided := make(map[string]bool, len(names))
	var decisions []policy.Decision
	for _, name := range names {
		if survey.NeedsGate(name) {
			decision, refused := r.gateMCPCapability(ctx, "listing MCP tools", "MCP resource policy decision",
				policy.CapabilityRequest{Kind: policy.CapabilityMCPListTools, Server: name})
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
	}
	servers := make([]mcp.ServerTools, 0, len(names))
	for _, name := range names {
		if reason, refused := refusedBy[name]; refused {
			servers = append(servers, mcp.ServerTools{Server: name, Error: reason})
			continue
		}
		servers = append(servers, byName[name])
	}

	bounded, truncated := broker.BoundServerTools(servers, maxMCPResultBytes)
	payload := map[string]any{"servers": bounded}
	if truncated {
		payload["truncated"] = true
	}
	result := ok(payload)
	for _, decision := range decisions {
		if !decision.Clean() {
			return annotate(result, decision)
		}
	}
	return result
}

func (r *Registry) mcpCallTool(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		ServerName string         `json:"server_name"`
		ToolName   string         `json:"tool_name"`
		Arguments  map[string]any `json:"arguments"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	return r.invokeMCPTool(ctx, args.ServerName, args.ToolName, args.Arguments)
}

func (r *Registry) invokeMCPTool(ctx context.Context, serverName, toolName string, arguments map[string]any) tools.Result {
	if strings.TrimSpace(serverName) == "" {
		return tools.Errorf("server_name is required")
	}
	if strings.TrimSpace(toolName) == "" {
		return tools.Errorf("tool_name is required")
	}
	if err := checkMCPName("server_name", serverName); err != nil {
		return tools.Errorf("%v", err)
	}
	if err := checkMCPName("tool_name", toolName); err != nil {
		return tools.Errorf("%v", err)
	}

	// If no broker is attached, check manager availability before the gate so
	// configuration faults remain distinguishable from policy refusals.
	if r.deps.MCPBroker == nil {
		mgr := r.getMCPManager()
		if err := mgr.Unavailable(); err != nil {
			return tools.Errorf("calling MCP tool %s/%s: %v", serverName, toolName, err)
		}
	}

	decision, refused := r.gateMCPCapability(ctx, "calling an MCP tool", "MCP tool policy decision",
		policy.CapabilityRequest{
			Kind:   policy.CapabilityMCPTool,
			Server: serverName,
			Tool:   toolName,
		})
	if refused != nil {
		return *refused
	}

	var (
		res *mcp.CallToolResult
		err error
	)
	if r.deps.MCPBroker != nil {
		bResp, bErr := r.deps.MCPBroker.CallTool(ctx, serverName, toolName, arguments)
		if bErr != nil {
			return annotate(tools.Result{
				Text:    fmt.Sprintf("calling MCP tool %s/%s: %v", serverName, toolName, bErr),
				IsError: true,
			}, decision)
		}
		res = &bResp.Result
	} else {
		res, err = r.getMCPManager().CallTool(ctx, serverName, toolName, arguments)
		if err != nil {
			return annotate(tools.Result{
				Text:    fmt.Sprintf("calling MCP tool %s/%s: %v", serverName, toolName, err),
				IsError: true,
			}, decision)
		}
	}

	outText, truncated := renderMCPContent(res.Content)
	if outText == "" && !res.IsError {
		outText = fmt.Sprintf("tool %s/%s completed successfully", serverName, toolName)
	}
	if truncated != "" {
		outText += "\n[" + truncated + "]"
	}

	return annotate(tools.Result{
		Text:    outText,
		IsError: res.IsError,
	}, decision)
}

func renderMCPContent(blocks []mcp.ContentBlock) (text string, truncated string) {
	notes := make([]string, 0, 2)
	if len(blocks) > maxMCPContentParts {
		notes = append(notes, fmt.Sprintf("the server returned %d content blocks; only the first %d are shown",
			len(blocks), maxMCPContentParts))
		blocks = blocks[:maxMCPContentParts]
	}

	var b strings.Builder
	cut := false
	for _, block := range blocks {
		var part string
		switch {
		case block.Text != "":
			part = block.Text
		case block.Data != "":
			part = fmt.Sprintf("[%s data: %d bytes]", block.MIMEType, len(block.Data))
		default:
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		if remaining := maxMCPResultBytes - b.Len(); len(part) > remaining {
			if remaining > 0 {
				b.WriteString(part[:remaining])
			}
			cut = true
			break
		}
		b.WriteString(part)
	}
	if cut {
		notes = append(notes, fmt.Sprintf("the reply was cut at %d bytes; this is not the whole of what "+
			"the server returned", maxMCPResultBytes))
	}
	return b.String(), strings.Join(notes, "; ")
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

	if r.deps.MCPBroker == nil {
		if err := r.getMCPManager().Unavailable(); err != nil {
			return tools.Errorf("listing resources on %s: %v", args.ServerName, err)
		}
	}

	decision, refused := r.gateMCPCapability(ctx, "listing MCP resources", "MCP resource policy decision",
		policy.CapabilityRequest{Kind: policy.CapabilityMCPListResources, Server: args.ServerName})
	if refused != nil {
		return *refused
	}

	if r.deps.MCPBroker != nil {
		res, err := r.deps.MCPBroker.ListResources(ctx, args.ServerName)
		if err != nil {
			return annotate(tools.Errorf("listing resources on %s: %v", args.ServerName, err), decision)
		}
		payload := map[string]any{
			"server":    args.ServerName,
			"resources": res.Resources,
		}
		if res.Truncated {
			payload["truncated"] = true
		}
		return annotate(ok(payload), decision)
	}

	client, err := r.getMCPManager().Client(ctx, args.ServerName)
	if err != nil {
		return annotate(tools.Errorf("accessing server %s: %v", args.ServerName, err), decision)
	}
	res, err := client.ListResources(ctx)
	if err != nil {
		return annotate(tools.Errorf("listing resources on %s: %v", args.ServerName, err), decision)
	}
	bounded, truncated := broker.BoundResources(res, maxMCPResultBytes)
	payload := map[string]any{
		"server":    args.ServerName,
		"resources": bounded,
	}
	if truncated {
		payload["truncated"] = true
	}
	return annotate(ok(payload), decision)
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

	if r.deps.MCPBroker == nil {
		if err := r.getMCPManager().Unavailable(); err != nil {
			return tools.Errorf("reading resource %s on %s: %v", args.URI, args.ServerName, err)
		}
	}

	decision, refused := r.gateMCPCapability(ctx, "reading an MCP resource", "MCP resource policy decision",
		policy.CapabilityRequest{
			Kind:   policy.CapabilityMCPReadResource,
			Server: args.ServerName,
			URI:    args.URI,
		})
	if refused != nil {
		return *refused
	}

	if r.deps.MCPBroker != nil {
		res, err := r.deps.MCPBroker.ReadResource(ctx, args.ServerName, args.URI)
		if err != nil {
			return annotate(tools.Errorf("reading resource %s on %s: %v", args.URI, args.ServerName, err), decision)
		}
		payload := map[string]any{
			"server":   args.ServerName,
			"uri":      args.URI,
			"contents": res.Contents,
		}
		if res.Truncated {
			payload["truncated"] = true
		}
		return annotate(ok(payload), decision)
	}

	contents, err := r.getMCPManager().ReadResource(ctx, args.ServerName, args.URI)
	if err != nil {
		return annotate(tools.Errorf("reading resource %s on %s: %v", args.URI, args.ServerName, err), decision)
	}
	bounded, truncated := broker.BoundResourceContents(contents, maxMCPResultBytes)
	payload := map[string]any{
		"server":   args.ServerName,
		"uri":      args.URI,
		"contents": bounded,
	}
	if truncated {
		payload["truncated"] = true
	}
	return annotate(ok(payload), decision)
}
