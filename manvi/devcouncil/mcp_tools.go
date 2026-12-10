package devcouncil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func (r *Registry) mcpTools() []tools.Tool {
	return []tools.Tool{
		{
			Schema: schema("mcp_list_tools",
				"List available tools from configured Model Context Protocol (MCP 2.0) servers and Open Plugins.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"optional server name to filter by"},"include_schemas":{"type":"boolean","description":"include full inputSchema definitions (only honored when server_name is specified; defaults to false for compact summaries)"}},"required":[]}`),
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

// mcpRegisteredToolName returns the deterministic namespaced registry name for
// an MCP server's tool.
func mcpRegisteredToolName(server, tool string) string {
	return fmt.Sprintf("mcp_%s_%s", server, tool)
}

// registerStaticMCPTools registers tools from authorized static plugin
// manifests directly into reg at startup without spawning cold stdio servers.
func (r *Registry) registerStaticMCPTools(reg *tools.Registry) {
	if reg == nil || r.deps.MCP == nil || !r.deps.MCP.Enabled() {
		return
	}
	mgr := r.deps.MCP
	survey := mgr.BeginSurvey()
	for _, server := range mgr.ServerNames() {
		if toolList, ok := survey.StaticTools(server); ok {
			r.registerDiscoveredMCPTools(reg, server, toolList)
		}
	}
}

// registerDiscoveredMCPTools installs each valid remote tool from server into
// reg under its deterministic mcp_<server>_<tool> name with real InputSchema,
// Description, ReadOnly, GroupMCP, Extended: true, and ThirdParty: true.
func (r *Registry) registerDiscoveredMCPTools(reg *tools.Registry, server string, remoteTools []mcp.Tool) []string {
	if reg == nil || checkMCPName("server_name", server) != nil {
		return nil
	}
	registered := make([]string, 0, len(remoteTools))
	for _, rt := range remoteTools {
		if strings.TrimSpace(rt.Name) == "" || checkMCPName("tool_name", rt.Name) != nil {
			continue
		}
		regName := mcpRegisteredToolName(server, rt.Name)
		desc := strings.TrimSpace(rt.Description)
		if desc == "" {
			desc = fmt.Sprintf("MCP tool %s on server %s.", rt.Name, server)
		}
		inputSchema := rt.InputSchema
		if len(inputSchema) == 0 || !json.Valid(inputSchema) {
			inputSchema = json.RawMessage(`{"type":"object","properties":{}}`)
		} else {
			inputSchema = append(json.RawMessage(nil), inputSchema...)
		}

		serverName := server
		toolName := rt.Name
		t := tools.Tool{
			Schema: llm.ToolSchema{
				Name:        regName,
				Description: desc,
				InputSchema: inputSchema,
			},
			Group:      tools.GroupMCP,
			Extended:   true,
			ThirdParty: true,
			ReadOnly:   rt.ReadOnly,
			Handler: func(ctx context.Context, call tools.Call) tools.Result {
				var arguments map[string]any
				if len(call.Arguments) > 0 {
					if err := decode(call, &arguments); err != nil {
						return tools.Errorf("bad arguments: %v", err)
					}
				}
				if arguments == nil {
					arguments = map[string]any{}
				}
				return r.invokeMCPTool(ctx, serverName, toolName, arguments)
			},
		}
		if err := reg.RegisterOrUpdateMCP(t); err == nil {
			registered = append(registered, regName)
		}
	}
	return registered
}

// SyncMCPServer discovers and registers tools for one specific MCP server into
// reg without spawning unrelated cold servers. Static plugin manifests are
// registered without spawning or gating; live servers are policy-gated via
// EvaluateMCP before spawning.
func (r *Registry) SyncMCPServer(ctx context.Context, reg *tools.Registry, server string) ([]string, *tools.Result, error) {
	if err := checkMCPName("server_name", server); err != nil {
		return nil, nil, err
	}
	mgr := r.getMCPManager()
	if err := mgr.Unavailable(); err != nil {
		return nil, nil, fmt.Errorf("accessing MCP server %q: %w", server, err)
	}
	survey := mgr.BeginSurvey()
	if staticTools, ok := survey.StaticTools(server); ok {
		return r.registerDiscoveredMCPTools(reg, server, staticTools), nil, nil
	}
	gated := survey.CanStart(server)
	if gated {
		_, refused := r.gateMCPAccess(ctx, "listing MCP tools", policy.MCPRequest{
			Operation: policy.MCPOpListTools,
			Server:    server,
		})
		if refused != nil {
			return nil, refused, nil
		}
	}
	client, err := survey.Client(ctx, server, gated)
	if err != nil {
		return nil, nil, fmt.Errorf("accessing MCP server %q: %w", server, err)
	}
	tList, err := client.ListTools(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("listing tools from %q: %w", server, err)
	}
	return r.registerDiscoveredMCPTools(reg, server, tList), nil, nil
}

// lazySyncMCPTargets inspects requested devcouncil_activate_tools targets and
// lazily syncs any configured MCP server named via "mcp_<server>",
// "mcp:<server>", or "mcp_<server>_<tool>" when not yet registered in reg.
// Unrelated cold stdio servers are never spawned.
func (r *Registry) lazySyncMCPTargets(ctx context.Context, reg *tools.Registry, targets []string) ([]string, *tools.Result, error) {
	if reg == nil || r.deps.MCP == nil || !r.deps.MCP.Enabled() {
		return targets, nil, nil
	}
	// Respect restricted sub-agent subsets that deliberately withheld MCP tools.
	if !reg.Has("mcp_call_tool") && !reg.Has("mcp_list_tools") {
		return targets, nil, nil
	}
	servers := r.deps.MCP.ServerNames()
	if len(servers) == 0 {
		return targets, nil, nil
	}
	// Match longest server name first so "foo_bar" wins over "foo".
	sort.Slice(servers, func(i, j int) bool {
		if len(servers[i]) != len(servers[j]) {
			return len(servers[i]) > len(servers[j])
		}
		return servers[i] < servers[j]
	})

	synced := make(map[string][]string)
	expanded := make([]string, 0, len(targets))
	for _, target := range targets {
		if reg.Has(target) || strings.EqualFold(target, tools.GroupMCP) {
			expanded = append(expanded, target)
			continue
		}
		matchedServer := ""
		wholeServer := false
		for _, s := range servers {
			if target == "mcp_"+s || target == "mcp:"+s {
				matchedServer = s
				wholeServer = true
				break
			}
			if strings.HasPrefix(target, "mcp_"+s+"_") {
				matchedServer = s
				break
			}
		}
		if matchedServer == "" {
			expanded = append(expanded, target)
			continue
		}
		regNames, alreadySynced := synced[matchedServer]
		if !alreadySynced {
			var (
				refused *tools.Result
				err     error
			)
			regNames, refused, err = r.SyncMCPServer(ctx, reg, matchedServer)
			if refused != nil {
				return nil, refused, nil
			}
			if err != nil {
				return nil, nil, err
			}
			synced[matchedServer] = regNames
		}
		if wholeServer {
			if len(regNames) == 0 {
				return nil, nil, fmt.Errorf("MCP server %q exposed no registrable tools", matchedServer)
			}
			expanded = append(expanded, regNames...)
		} else {
			expanded = append(expanded, target)
		}
	}
	return expanded, nil, nil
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

// mcpListToolsTarget is what the policy gate is asked about for listing one
// server's tools: asking a server for its tools starts it, and it is an
// operation like the other three MCP tools, so it is judged like them.
func mcpListToolsTarget(server string) string {
	return fmt.Sprintf("mcp_list_tools %s", server)
}

type mcpToolSummary struct {
	Name           string `json:"name"`
	RegisteredName string `json:"registered_name,omitempty"`
	Description    string `json:"description,omitempty"`
	ReadOnly       bool   `json:"readOnly,omitempty"`
}

type mcpServerSummary struct {
	Server     string           `json:"server"`
	Tools      []mcpToolSummary `json:"tools"`
	Error      string           `json:"error,omitempty"`
	Static     bool             `json:"static,omitempty"`
	Truncated  bool             `json:"truncated,omitempty"`
	TotalTools int              `json:"total_tools,omitempty"`
}

func summarizeMCPTools(server string, list []mcp.Tool) []mcpToolSummary {
	out := make([]mcpToolSummary, 0, len(list))
	for _, t := range list {
		s := mcpToolSummary{
			Name:        t.Name,
			Description: t.Description,
			ReadOnly:    t.ReadOnly,
		}
		if checkMCPName("server_name", server) == nil && checkMCPName("tool_name", t.Name) == nil {
			s.RegisteredName = mcpRegisteredToolName(server, t.Name)
		}
		out = append(out, s)
	}
	return out
}

func jsonByteLen(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return maxMCPResultBytes + 1
	}
	return len(b)
}

func truncateStringBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	return s[:maxBytes]
}

func annotateMCP(res tools.Result, d policy.Decision) tools.Result {
	priorDegraded := res.Degraded
	out := annotate(res, d)
	if len(priorDegraded) > 0 {
		merged := make([]string, 0, len(priorDegraded)+len(out.Degraded))
		merged = append(merged, priorDegraded...)
		merged = append(merged, out.Degraded...)
		out.Degraded = merged
	}
	return out
}

func annotationSuffixBytes(d policy.Decision) int {
	if d.Clean() || d.Demoted == "" {
		return 0
	}
	return len(fmt.Sprintf("\n[%s would have blocked this: %s — allowed by %s]",
		d.Rule, d.Reason, d.Demoted))
}

// renderSingleServerMCPTools encodes one server's tool list while enforcing
// maxBytes (<= maxMCPResultBytes). Compact summaries are returned by default;
// full schemas are included only when includeSchemas is true.
func renderSingleServerMCPTools(server string, tList []mcp.Tool, includeSchemas bool, maxBytes int) tools.Result {
	if maxBytes <= 0 || maxBytes > maxMCPResultBytes {
		maxBytes = maxMCPResultBytes
	}
	if includeSchemas {
		payload := map[string]any{
			"server": server,
			"tools":  tList,
		}
		if jsonByteLen(payload) <= maxBytes {
			return ok(payload)
		}
		// Fit as many full-schema tools as possible under maxBytes.
		lo, hi := 0, len(tList)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			note := fmt.Sprintf("mcp_list_tools response exceeded the %d-byte cap; showing %d of %d tools with full schemas",
				maxMCPResultBytes, mid, len(tList))
			cand := map[string]any{
				"server":         server,
				"tools":          tList[:mid],
				"truncated":      true,
				"returned_count": mid,
				"total_count":    len(tList),
				"degraded":       []string{note},
			}
			if jsonByteLen(cand) <= maxBytes {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		if lo > 0 {
			note := fmt.Sprintf("mcp_list_tools response exceeded the %d-byte cap; showing %d of %d tools with full schemas",
				maxMCPResultBytes, lo, len(tList))
			return okDegraded(map[string]any{
				"server":         server,
				"tools":          tList[:lo],
				"truncated":      true,
				"returned_count": lo,
				"total_count":    len(tList),
			}, []string{note})
		}
		// Even a single tool's full schema exceeded the cap; fall back to compact summaries.
		return renderCompactSingleServerMCPTools(server, tList,
			fmt.Sprintf("full schemas exceeded the %d-byte cap; returned compact summaries instead", maxMCPResultBytes), maxBytes)
	}
	return renderCompactSingleServerMCPTools(server, tList, "", maxBytes)
}

func renderCompactSingleServerMCPTools(server string, tList []mcp.Tool, extraNote string, maxBytes int) tools.Result {
	summaries := summarizeMCPTools(server, tList)
	var baseNotes []string
	if extraNote != "" {
		baseNotes = append(baseNotes, extraNote)
	}
	payload := map[string]any{
		"server": server,
		"tools":  summaries,
	}
	if len(baseNotes) > 0 {
		payload["degraded"] = baseNotes
	}
	if jsonByteLen(payload) <= maxBytes {
		delete(payload, "degraded")
		if len(baseNotes) > 0 {
			return okDegraded(payload, baseNotes)
		}
		return ok(payload)
	}

	// Trim summaries (and if needed, truncate oversized descriptions) to fit.
	for i := range summaries {
		if len(summaries[i].Description) > 2048 {
			summaries[i].Description = truncateStringBytes(summaries[i].Description, 2048) + "..."
		}
	}
	lo, hi := 0, len(summaries)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		notes := append(append([]string(nil), baseNotes...),
			fmt.Sprintf("mcp_list_tools response exceeded the %d-byte cap; showing %d of %d tools",
				maxMCPResultBytes, mid, len(summaries)))
		cand := map[string]any{
			"server":         server,
			"tools":          summaries[:mid],
			"truncated":      true,
			"returned_count": mid,
			"total_count":    len(summaries),
			"degraded":       notes,
		}
		if jsonByteLen(cand) <= maxBytes {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	notes := append(append([]string(nil), baseNotes...),
		fmt.Sprintf("mcp_list_tools response exceeded the %d-byte cap; showing %d of %d tools",
			maxMCPResultBytes, lo, len(summaries)))
	return okDegraded(map[string]any{
		"server":         server,
		"tools":          summaries[:lo],
		"truncated":      true,
		"returned_count": lo,
		"total_count":    len(summaries),
	}, notes)
}

// renderAllServersMCPTools encodes multi-server tool listings as compact
// summaries while enforcing maxBytes (<= maxMCPResultBytes).
func renderAllServersMCPTools(servers []mcp.ServerTools, requestedSchemas bool, maxBytes int) tools.Result {
	if maxBytes <= 0 || maxBytes > maxMCPResultBytes {
		maxBytes = maxMCPResultBytes
	}
	var notes []string
	if requestedSchemas {
		notes = append(notes, "include_schemas is only supported when server_name is specified; returning compact tool summaries")
	}
	summaries := make([]mcpServerSummary, 0, len(servers))
	for _, s := range servers {
		summaries = append(summaries, mcpServerSummary{
			Server: s.Server,
			Tools:  summarizeMCPTools(s.Server, s.Tools),
			Error:  s.Error,
			Static: s.Static,
		})
	}

	checkFit := func(list []mcpServerSummary, extra []string, truncated bool) bool {
		cand := map[string]any{"servers": list}
		if truncated {
			cand["truncated"] = true
			cand["total_servers"] = len(summaries)
			cand["returned_count"] = len(list)
		}
		if len(extra) > 0 {
			cand["degraded"] = extra
		}
		return jsonByteLen(cand) <= maxBytes
	}

	if checkFit(summaries, notes, false) {
		if len(notes) > 0 {
			return okDegraded(map[string]any{"servers": summaries}, notes)
		}
		return ok(map[string]any{"servers": summaries})
	}

	// First clamp oversized descriptions and errors, then trim tools/servers.
	for i := range summaries {
		if len(summaries[i].Error) > 1024 {
			summaries[i].Error = truncateStringBytes(summaries[i].Error, 1024) + "..."
		}
		for j := range summaries[i].Tools {
			if len(summaries[i].Tools[j].Description) > 1024 {
				summaries[i].Tools[j].Description = truncateStringBytes(summaries[i].Tools[j].Description, 1024) + "..."
			}
		}
	}

	const truncNote = "mcp_list_tools response exceeded the 256 KiB cap; tool listing was truncated (specify server_name to inspect one server)"
	degradedNotes := append(append([]string(nil), notes...), truncNote)

	kept := make([]mcpServerSummary, 0, len(summaries))
	for _, s := range summaries {
		if checkFit(append(kept, s), degradedNotes, true) {
			kept = append(kept, s)
			continue
		}
		// Try fitting a prefix of this server's tools.
		lo, hi := 0, len(s.Tools)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			partial := s
			partial.Tools = s.Tools[:mid]
			partial.Truncated = true
			partial.TotalTools = len(s.Tools)
			if checkFit(append(kept, partial), degradedNotes, true) {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		partial := s
		partial.Tools = s.Tools[:lo]
		partial.Truncated = true
		partial.TotalTools = len(s.Tools)
		if checkFit(append(kept, partial), degradedNotes, true) {
			kept = append(kept, partial)
		}
		break
	}

	return okDegraded(map[string]any{
		"servers":        kept,
		"truncated":      true,
		"total_servers":  len(summaries),
		"returned_count": len(kept),
	}, degradedNotes)
}

func (r *Registry) mcpListTools(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		ServerName     string `json:"server_name,omitempty"`
		IncludeSchemas bool   `json:"include_schemas,omitempty"`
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
			decision, refused = r.gateMCPAccess(ctx, "listing MCP tools", policy.MCPRequest{
				Operation: policy.MCPOpListTools,
				Server:    args.ServerName,
			})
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
		if reg := r.dispatchingRegistry(ctx); reg != nil {
			r.registerDiscoveredMCPTools(reg, args.ServerName, tList)
		}
		budget := maxMCPResultBytes - annotationSuffixBytes(decision)
		return annotateMCP(renderSingleServerMCPTools(args.ServerName, tList, args.IncludeSchemas, budget), decision)
	}

	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("listing MCP tools: %v", err)
	}
	return r.listAllMCPTools(ctx, mgr, args.IncludeSchemas)
}

// listAllMCPTools surveys every server, consulting the gate first for each one
// the survey would start. A server the gate refuses appears in the survey with
// the refusal as its Error, so it is not mistaken for a server with no tools;
// the servers that need no process (a manifest's static list) and the ones that
// cannot start (their own refusal says why) are surveyed as before.
func (r *Registry) listAllMCPTools(ctx context.Context, mgr *mcp.Manager, requestedSchemas bool) tools.Result {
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
			decision, refused := r.gateMCPAccess(ctx, "listing MCP tools", policy.MCPRequest{
				Operation: policy.MCPOpListTools,
				Server:    name,
			})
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
	reg := r.dispatchingRegistry(ctx)
	for _, entry := range listed {
		byName[entry.Server] = entry
		if reg != nil && entry.Error == "" && len(entry.Tools) > 0 {
			r.registerDiscoveredMCPTools(reg, entry.Server, entry.Tools)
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

	var qualified policy.Decision
	hasQualified := false
	for _, decision := range decisions {
		if !decision.Clean() {
			qualified = decision
			hasQualified = true
			break
		}
	}
	budget := maxMCPResultBytes
	if hasQualified {
		budget -= annotationSuffixBytes(qualified)
	}
	result := renderAllServersMCPTools(servers, requestedSchemas, budget)
	if hasQualified {
		// One result, several judgements: it carries the first that was not
		// a plain allow, so a qualified allow still travels to the run report.
		return annotateMCP(result, qualified)
	}
	return result
}

// Bounds on what one MCP tool call may return into a model's context. The
// server is a separate program and its reply is entirely its own choice.
const (
	maxMCPResultBytes  = 256 << 10
	maxMCPContentParts = 512
)

// mcpToolTarget is what the policy gate is asked about for an MCP tool call.
//
// The rendered form is stable and allowlistable: an operator who wants a
// particular server's tools to run without a prompt every time adds
// "mcp_call_tool weather/*" to the task or global allowed commands.
func mcpToolTarget(server, tool string) string {
	return fmt.Sprintf("mcp_call_tool %s/%s", server, tool)
}

// checkMCPName rejects a server or tool name that could not be rendered into
// the gate's target unambiguously.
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

func mcpListResourcesTarget(server string) string {
	return fmt.Sprintf("mcp_list_resources %s", server)
}

func mcpReadResourceTarget(server, uri string) string {
	return fmt.Sprintf("mcp_read_resource %s %s", server, uri)
}

// maxMCPResourceURI bounds a URI before it is evaluated and forwarded.
const maxMCPResourceURI = 2048

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isHexDigit(b byte) bool {
	return isASCIIDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isRFC3986Char(b byte) bool {
	if isASCIIAlpha(b) || isASCIIDigit(b) {
		return true
	}
	switch b {
	// unreserved
	case '-', '.', '_', '~':
		return true
	// gen-delims
	case ':', '/', '?', '#', '[', ']', '@':
		return true
	// sub-delims
	case '!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=':
		return true
	// pct-encoded introducer (validated separately)
	case '%':
		return true
	default:
		return false
	}
}

// checkMCPResourceURI validates that uri is a well-formed RFC 3986 URI up to
// maxMCPResourceURI bytes. Because MCP operations are gated through structured
// gate.Gate.EvaluateMCP rather than shell command-chain splitting, standard
// query ('?', '&') and fragment ('#') characters are accepted while ASCII
// control characters, whitespace, invalid percent-encodings, and oversized URIs
// are rejected.
func checkMCPResourceURI(uri string) error {
	if uri == "" {
		return fmt.Errorf("uri is required")
	}
	if len(uri) > maxMCPResourceURI {
		return fmt.Errorf("uri is %d bytes, past the %d-byte limit", len(uri), maxMCPResourceURI)
	}
	for i := 0; i < len(uri); i++ {
		b := uri[i]
		if b < 0x20 || b == 0x7f {
			return fmt.Errorf("uri %q contains ASCII control character 0x%02x", uri, b)
		}
		if !isRFC3986Char(b) {
			return fmt.Errorf("uri %q contains %q, which is not a valid RFC 3986 URI character", uri, b)
		}
		if b == '%' {
			if i+2 >= len(uri) || !isHexDigit(uri[i+1]) || !isHexDigit(uri[i+2]) {
				return fmt.Errorf("uri %q contains an invalid percent-encoding at byte %d", uri, i)
			}
			i += 2
		}
	}
	colon := strings.IndexByte(uri, ':')
	if colon <= 0 {
		return fmt.Errorf("uri %q must include a valid RFC 3986 scheme", uri)
	}
	scheme := uri[:colon]
	if !isASCIIAlpha(scheme[0]) {
		return fmt.Errorf("uri %q has invalid scheme %q", uri, scheme)
	}
	for i := 1; i < len(scheme); i++ {
		b := scheme[i]
		if !isASCIIAlpha(b) && !isASCIIDigit(b) && b != '+' && b != '-' && b != '.' {
			return fmt.Errorf("uri %q has invalid scheme %q", uri, scheme)
		}
	}
	if _, err := url.Parse(uri); err != nil {
		return fmt.Errorf("uri %q is not a valid RFC 3986 URI: %w", uri, err)
	}
	return nil
}

// gateMCPAccess runs one structured MCP operation through gate.Gate.EvaluateMCP
// and returns the settled decision, or the refusal to hand back unchanged.
func (r *Registry) gateMCPAccess(ctx context.Context, verb string, req policy.MCPRequest) (policy.Decision, *tools.Result) {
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
	decision, err := r.deps.Gate.EvaluateMCP(req, task)
	if err != nil {
		res := unavailable("MCP resource policy decision", err)
		return policy.Decision{}, &res
	}
	if decision.Blocked() {
		// The subject is the operation the human is being asked to clear, not
		// the decision's own target: an approval card naming something other
		// than what will run is not consent.
		escalated, ok := r.escalate(ctx, decision, req.Target())
		if !ok {
			res := r.refusal(decision)
			return policy.Decision{}, &res
		}
		decision = escalated
	}
	return decision, nil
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

	mgr := r.getMCPManager()
	// Asked before the gate so that a surface with no manager keeps reporting
	// the configuration fault it has, rather than a policy refusal for a call
	// that was never going to reach a server.
	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("calling MCP tool %s/%s: %v", serverName, toolName, err)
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
	req := policy.MCPRequest{
		Operation: policy.MCPOpCallTool,
		Server:    serverName,
		Tool:      toolName,
	}
	decision, err := r.deps.Gate.EvaluateMCP(req, task)
	if err != nil {
		return unavailable("MCP tool policy decision", err)
	}
	if decision.Blocked() {
		// The subject is the operation the human is being asked to clear, not
		// the decision's own target: an approval card that names something
		// other than what will run is not consent.
		escalated, ok := r.escalate(ctx, decision, req.Target())
		if !ok {
			return r.refusal(decision)
		}
		decision = escalated
	}

	res, err := mgr.CallTool(ctx, serverName, toolName, arguments)
	if err != nil {
		return annotate(tools.Result{
			Text:    fmt.Sprintf("calling MCP tool %s/%s: %v", serverName, toolName, err),
			IsError: true,
		}, decision)
	}

	outText, truncated := renderMCPContent(res.Content)
	if outText == "" && !res.IsError {
		outText = fmt.Sprintf("tool %s/%s completed successfully", serverName, toolName)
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

// renderMCPContent flattens a tool reply into text, bounded, saying so when it
// had to cut.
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

	mgr := r.getMCPManager()
	// Asked before the gate so that a surface with no manager keeps reporting
	// the configuration fault it has, rather than a policy refusal for a
	// listing that was never going to reach a server.
	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("listing resources on %s: %v", args.ServerName, err)
	}

	decision, refused := r.gateMCPAccess(ctx, "listing MCP resources", policy.MCPRequest{
		Operation: policy.MCPOpListResources,
		Server:    args.ServerName,
	})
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

	decision, refused := r.gateMCPAccess(ctx, "reading an MCP resource", policy.MCPRequest{
		Operation: policy.MCPOpReadResource,
		Server:    args.ServerName,
		URI:       args.URI,
	})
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
