package devcouncil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/internal/hygiene"
	"github.com/bharathvbcr/Manvi/manvi/internal/schemaval"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func (r *Registry) mcpTools() []tools.Tool {
	return []tools.Tool{
		{
			Schema: schema("mcp_list_tools",
				"List available tools from configured Model Context Protocol (MCP 2.0) servers and Open Plugins.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"optional server name to filter by"},"include_schemas":{"type":"boolean","description":"include full inputSchema payloads (defaults to true for single-server listings and false for multi-server listings)"}},"required":[],"additionalProperties":false}`),
			Group:      tools.GroupMCP,
			ThirdParty: true,
			ReadOnly:   true,
			Handler:    r.mcpListTools,
			Extended:   true,
		},
		{
			Schema: schema("mcp_call_tool",
				"Call a tool on an external MCP 2.0 server or Open Plugin over stateless JSON-RPC.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"target MCP server name"},"tool_name":{"type":"string","description":"tool name to invoke"},"arguments":{"type":["object","string"],"description":"tool arguments object (optional; defaults to {})"}},"required":["server_name","tool_name"],"additionalProperties":false}`),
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

// mcpToolIndex caches MCP tool metadata from completed server listings so
// devcouncil_search_tools can surface known server tools and mcp_call_tool can
// validate arguments locally against cached InputSchema definitions.
type mcpToolIndex struct {
	mu      sync.RWMutex
	servers map[string][]mcp.Tool
}

func (idx *mcpToolIndex) recordServer(server string, list []mcp.Tool) {
	if server == "" {
		return
	}
	copied := make([]mcp.Tool, len(list))
	for i, t := range list {
		copied[i] = mcp.Tool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: append(json.RawMessage(nil), t.InputSchema...),
			ReadOnly:    t.ReadOnly,
		}
	}
	idx.mu.Lock()
	if idx.servers == nil {
		idx.servers = make(map[string][]mcp.Tool)
	}
	idx.servers[server] = copied
	idx.mu.Unlock()
}

func (idx *mcpToolIndex) lookup(server, tool string) (mcp.Tool, bool) {
	idx.mu.RLock()
	list := idx.servers[server]
	idx.mu.RUnlock()
	for _, t := range list {
		if t.Name == tool {
			return t, true
		}
	}
	return mcp.Tool{}, false
}

func (idx *mcpToolIndex) snapshot() map[string][]mcp.Tool {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if len(idx.servers) == 0 {
		return nil
	}
	out := make(map[string][]mcp.Tool, len(idx.servers))
	for server, list := range idx.servers {
		out[server] = append([]mcp.Tool(nil), list...)
	}
	return out
}

// lookupMCPTool returns the cached MCP tool definition from completed listings
// or authorized static plugin manifests.
func (r *Registry) lookupMCPTool(server, tool string) (mcp.Tool, bool) {
	if t, ok := r.mcpIndex.lookup(server, tool); ok {
		return t, true
	}
	if r.deps.MCP != nil && r.deps.MCP.Enabled() {
		for _, entry := range r.deps.MCP.StaticServerTools() {
			if entry.Server != server {
				continue
			}
			for _, t := range entry.Tools {
				if t.Name == tool {
					return t, true
				}
			}
		}
	}
	return mcp.Tool{}, false
}

// searchMCPTools searches authorized static plugin manifests and cached live
// server listings, labelling each match with its target server name.
func (r *Registry) searchMCPTools(reg *tools.Registry, query string) []tools.ToolSummary {
	// Respect sub-agent tool boundaries: if mcp_call_tool is not registered on
	// the dispatching registry, do not advertise MCP server tools.
	var mcpCallActive bool
	hasMCPCall := false
	for _, s := range reg.Search("mcp_call_tool") {
		if s.Name == "mcp_call_tool" {
			hasMCPCall = true
			mcpCallActive = s.Active
			break
		}
	}
	if !hasMCPCall {
		return nil
	}

	merged := make(map[string][]mcp.Tool)
	if r.deps.MCP != nil && r.deps.MCP.Enabled() {
		for _, entry := range r.deps.MCP.StaticServerTools() {
			if len(entry.Tools) > 0 {
				merged[entry.Server] = entry.Tools
			}
		}
	}
	for server, list := range r.mcpIndex.snapshot() {
		merged[server] = list
	}
	if len(merged) == 0 {
		return nil
	}

	servers := make([]string, 0, len(merged))
	for server := range merged {
		servers = append(servers, server)
	}
	sort.Strings(servers)

	q := strings.ToLower(strings.TrimSpace(query))
	var out []tools.ToolSummary
	for _, server := range servers {
		serverLower := strings.ToLower(server)
		list := append([]mcp.Tool(nil), merged[server]...)
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		for _, t := range list {
			if q == "" ||
				strings.Contains(strings.ToLower(t.Name), q) ||
				strings.Contains(serverLower, q) ||
				strings.Contains(strings.ToLower(t.Description), q) ||
				strings.Contains(tools.GroupMCP, q) {
				out = append(out, tools.ToolSummary{
					Name:        t.Name,
					Server:      server,
					Group:       tools.GroupMCP,
					Description: t.Description,
					Active:      mcpCallActive,
					ReadOnly:    t.ReadOnly,
					Extended:    true,
				})
			}
		}
	}
	return out
}

// mcpListedTool is the model-facing representation of a tool returned by
// mcp_list_tools. InputSchema uses omitempty so multi-server listings can omit
// full schemas by default without emitting "inputSchema":null.
type mcpListedTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
	ReadOnly    bool            `json:"readOnly,omitempty"`
}

type mcpListedServer struct {
	Server string          `json:"server"`
	Tools  []mcpListedTool `json:"tools,omitempty"`
	Error  string          `json:"error,omitempty"`
	Static bool            `json:"static,omitempty"`
}

func formatMCPListedTools(list []mcp.Tool, includeSchemas bool) []mcpListedTool {
	if len(list) == 0 {
		return nil
	}
	out := make([]mcpListedTool, len(list))
	for i, t := range list {
		item := mcpListedTool{
			Name:        t.Name,
			Description: t.Description,
			ReadOnly:    t.ReadOnly,
		}
		if includeSchemas && len(t.InputSchema) > 0 {
			item.InputSchema = t.InputSchema
		}
		out[i] = item
	}
	return out
}

// maxMCPListBudget reserves headroom inside maxMCPResultBytes for the degraded
// note array and any policy demotion suffix appended by annotate.
const maxMCPListBudget = maxMCPResultBytes - 1024

func buildSingleServerListResult(server string, tList []mcp.Tool, includeSchemas bool) tools.Result {
	listed := formatMCPListedTools(tList, includeSchemas)
	payload := map[string]any{
		"server": server,
		"tools":  listed,
	}
	if data, err := json.Marshal(payload); err == nil && len(data) <= maxMCPResultBytes {
		return tools.Result{Text: string(data)}
	}

	stripped := formatMCPListedTools(tList, false)
	if includeSchemas {
		note := fmt.Sprintf("mcp_list_tools for %q exceeded the %d-byte budget with schemas; omitted inputSchema payloads",
			server, maxMCPResultBytes)
		strippedPayload := map[string]any{
			"server": server,
			"tools":  stripped,
		}
		res := okDegraded(strippedPayload, []string{note})
		if !res.IsError && len(res.Text) <= maxMCPListBudget {
			return res
		}
	}

	kept := make([]mcpListedTool, 0, len(stripped))
	used := len(server) + 64
	for _, item := range stripped {
		encoded, err := json.Marshal(item)
		if err != nil {
			continue
		}
		if used+len(encoded)+1 > maxMCPListBudget {
			break
		}
		kept = append(kept, item)
		used += len(encoded) + 1
	}
	note := fmt.Sprintf("mcp_list_tools for %q exceeded the %d-byte budget; showing %d of %d tools without inputSchema payloads",
		server, maxMCPResultBytes, len(kept), len(tList))
	return okDegraded(map[string]any{
		"server": server,
		"tools":  kept,
	}, []string{note})
}

func buildMultiServerListResult(servers []mcp.ServerTools, includeSchemas bool) tools.Result {
	formatAll := func(withSchemas bool) []mcpListedServer {
		out := make([]mcpListedServer, len(servers))
		for i, s := range servers {
			out[i] = mcpListedServer{
				Server: s.Server,
				Tools:  formatMCPListedTools(s.Tools, withSchemas),
				Error:  s.Error,
				Static: s.Static,
			}
		}
		return out
	}

	listed := formatAll(includeSchemas)
	payload := map[string]any{"servers": listed}
	if data, err := json.Marshal(payload); err == nil && len(data) <= maxMCPResultBytes {
		return tools.Result{Text: string(data)}
	}

	stripped := formatAll(false)
	if includeSchemas {
		note := fmt.Sprintf("mcp_list_tools exceeded the %d-byte budget with schemas; omitted inputSchema payloads (pass server_name with include_schemas: true to inspect one server)",
			maxMCPResultBytes)
		res := okDegraded(map[string]any{"servers": stripped}, []string{note})
		if !res.IsError && len(res.Text) <= maxMCPListBudget {
			return res
		}
	}

	totalTools := 0
	for _, s := range stripped {
		totalTools += len(s.Tools)
	}
	keptServers := make([]mcpListedServer, 0, len(stripped))
	shownTools := 0
	used := 64
	for _, s := range stripped {
		entry := mcpListedServer{
			Server: s.Server,
			Error:  s.Error,
			Static: s.Static,
		}
		headerBytes, err := json.Marshal(entry)
		if err != nil {
			continue
		}
		if used+len(headerBytes)+2 > maxMCPListBudget {
			break
		}
		used += len(headerBytes) + 2
		for _, t := range s.Tools {
			tb, err := json.Marshal(t)
			if err != nil {
				continue
			}
			if used+len(tb)+1 > maxMCPListBudget {
				break
			}
			entry.Tools = append(entry.Tools, t)
			used += len(tb) + 1
			shownTools++
		}
		keptServers = append(keptServers, entry)
	}
	note := fmt.Sprintf("mcp_list_tools exceeded the %d-byte budget; showing %d of %d tools across %d of %d servers (pass server_name to inspect one server)",
		maxMCPResultBytes, shownTools, totalTools, len(keptServers), len(servers))
	return okDegraded(map[string]any{"servers": keptServers}, []string{note})
}

func (r *Registry) mcpListTools(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		ServerName     string `json:"server_name,omitempty"`
		IncludeSchemas *bool  `json:"include_schemas,omitempty"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}

	mgr := r.getMCPManager()
	if args.ServerName != "" {
		if err := mcp.ValidateServerName(args.ServerName); err != nil {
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
		tList, err := survey.ListServerTools(ctx, args.ServerName, gated)
		if err != nil {
			return annotate(tools.Errorf("listing tools from %q: %v", args.ServerName, err), decision)
		}
		r.mcpIndex.recordServer(args.ServerName, tList)
		includeSchemas := true
		if args.IncludeSchemas != nil {
			includeSchemas = *args.IncludeSchemas
		}
		return annotate(buildSingleServerListResult(args.ServerName, tList, includeSchemas), decision)
	}

	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("listing MCP tools: %v", err)
	}
	includeSchemas := false
	if args.IncludeSchemas != nil {
		includeSchemas = *args.IncludeSchemas
	}
	return r.listAllMCPTools(ctx, mgr, includeSchemas)
}

// listAllMCPTools surveys every server, consulting the gate first for each one
// the survey would start. A server the gate refuses appears in the survey with
// the refusal as its Error, so it is not mistaken for a server with no tools;
// the servers that need no process (a manifest's static list) and the ones that
// cannot start (their own refusal says why) are surveyed as before.
func (r *Registry) listAllMCPTools(ctx context.Context, mgr *mcp.Manager, includeSchemas bool) tools.Result {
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
			if !entry.Static {
				r.mcpIndex.recordServer(entry.Server, entry.Tools)
			}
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

	result := buildMultiServerListResult(servers, includeSchemas)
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
			result = annotate(result, decision)
			break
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

// checkMCPServerName and checkMCPToolName keep the devcouncil-side spellings of the
// canonical MCP name validators (mcp.ValidateServerName, mcp.ValidateToolName), which
// own the rules: slash-free server names, slash-namespaced tool names (SEP-986), and
// refusal of control characters, shell metacharacters, empty slash segments and
// ".." segments, so the gate target "mcp_call_tool <server>/<tool>" splits unambiguously.
func checkMCPServerName(name string) error { return mcp.ValidateServerName(name) }

func checkMCPToolName(name string) error { return mcp.ValidateToolName(name) }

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

var mcpURIGateEncoder = strings.NewReplacer(
	"?", "%3F",
	"&", "%26",
	"#", "%23",
)

func mcpReadResourceTarget(server, uri string) string {
	return fmt.Sprintf("mcp_read_resource %s %s", server, mcpURIGateEncoder.Replace(uri))
}

// maxMCPResourceURI bounds a URI before it is rendered into a gate target.
const maxMCPResourceURI = 2048

// checkMCPResourceURI validates that uri is a bounded RFC 3986 URI that can be
// rendered into the command gate's target unambiguously after deterministic
// percent-encoding of ?, &, and #.
//
// The URI reaches here either from the model or from a server's own resource
// listing, so it is attacker-influenced on both routes. RFC 3986 query and
// fragment delimiters (?, &, #) are accepted and percent-encoded inside
// mcpReadResourceTarget before Gate.EvaluateCommand sees the target, while
// whitespace, control characters, malformed percent-escapes, missing schemes,
// and shell-injection characters (;, |, $, `, quotes, parentheses, globs) are
// rejected outright.
func checkMCPResourceURI(uri string) error {
	if len(uri) > maxMCPResourceURI {
		return fmt.Errorf("uri is %d bytes, past the %d-byte limit", len(uri), maxMCPResourceURI)
	}
	for i := 0; i < len(uri); i++ {
		c := uri[i]
		if c <= 0x20 || c >= 0x7f {
			return fmt.Errorf("uri %q contains non-printable or whitespace byte 0x%02x", uri, c)
		}
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("_-.:/~%+@,=?&#", c) >= 0:
			if c == '%' {
				if i+2 >= len(uri) || !isHexDigit(uri[i+1]) || !isHexDigit(uri[i+2]) {
					return fmt.Errorf("uri %q contains an invalid percent-encoding at offset %d", uri, i)
				}
			}
		default:
			return fmt.Errorf("uri %q contains %q; a resource URI must be a valid RFC 3986 URI "+
				"without shell metacharacters", uri, rune(c))
		}
	}
	parsed, err := url.Parse(uri)
	if err != nil {
		return fmt.Errorf("uri %q is not a valid RFC 3986 URI: %w", uri, err)
	}
	if !isValidURIScheme(parsed.Scheme) {
		return fmt.Errorf("uri %q must include a valid RFC 3986 scheme", uri)
	}
	return nil
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isValidURIScheme(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
				return false
			}
			continue
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	return true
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

// decodeMCPCallArguments decodes the arguments field of mcp_call_tool.
// Omitted or empty arguments default to an empty JSON object ({}). A single
// layer of stringified JSON object (e.g. "{\"k\":\"v\"}") is unwrapped and
// strictly decoded; null, double-encoded strings, arrays, primitives, and
// malformed or duplicate-key JSON are rejected.
func decodeMCPCallArguments(raw json.RawMessage) (map[string]any, error) {
	rawArgs := bytes.TrimSpace(raw)
	if len(rawArgs) == 0 {
		return map[string]any{}, nil
	}
	if bytes.Equal(rawArgs, []byte("null")) {
		return nil, errors.New("arguments must be a JSON object, not null")
	}
	if rawArgs[0] == '"' {
		var inner string
		if err := json.Unmarshal(rawArgs, &inner); err != nil {
			return nil, fmt.Errorf("bad arguments: %w", err)
		}
		innerTrimmed := strings.TrimSpace(inner)
		if innerTrimmed == "" {
			return nil, errors.New("arguments must be a JSON object")
		}
		if innerTrimmed == "null" {
			return nil, errors.New("arguments must be a JSON object, not null")
		}
		if innerTrimmed[0] != '{' {
			return nil, errors.New("arguments must be a JSON object")
		}
		rawArgs = []byte(innerTrimmed)
	}
	if rawArgs[0] != '{' {
		return nil, errors.New("arguments must be a JSON object")
	}
	val, err := schemaval.DecodeStrictJSONValue(rawArgs)
	if err != nil {
		return nil, fmt.Errorf("bad arguments: %w", err)
	}
	toolArgs, ok := val.(map[string]any)
	if !ok || toolArgs == nil {
		return nil, errors.New("arguments must be a JSON object")
	}
	return toolArgs, nil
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
	if err := mcp.ValidateServerName(args.ServerName); err != nil {
		return tools.Errorf("%v", err)
	}
	if err := mcp.ValidateToolName(args.ToolName); err != nil {
		return tools.Errorf("%v", err)
	}

	toolArgs, err := decodeMCPCallArguments(args.Arguments)
	if err != nil {
		return tools.Errorf("%v", err)
	}

	mgr := r.getMCPManager()
	// Asked before the gate so that a surface with no manager keeps reporting
	// the configuration fault it has, rather than a policy refusal for a call
	// that was never going to reach a server.
	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("calling MCP tool %s/%s: %v", args.ServerName, args.ToolName, err)
	}
	// Validate against cached InputSchema before policy gating so invalid calls
	// fail locally without triggering approval prompts. A live connection's own
	// listing is authoritative; the registry's index of completed listings
	// covers a server that is not currently connected.
	var inputSchema json.RawMessage
	if tool, ok := mgr.CachedTool(args.ServerName, args.ToolName); ok && len(tool.InputSchema) > 0 {
		inputSchema = tool.InputSchema
	} else if cached, ok := r.lookupMCPTool(args.ServerName, args.ToolName); ok {
		inputSchema = cached.InputSchema
	}
	if len(inputSchema) > 0 {
		if err := mcp.ValidateToolArgumentsFor(args.ServerName, args.ToolName, inputSchema, toolArgs); err != nil {
			return tools.Errorf("%s", err.Error())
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

	if !cut && !structuredContentMatchesText(res.StructuredContent, blocks) {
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

func structuredContentMatchesText(raw json.RawMessage, blocks []mcp.ContentBlock) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var compactStructured bytes.Buffer
	if json.Compact(&compactStructured, trimmed) != nil {
		return false
	}

	var (
		parsedStructured any
		parsedReady      bool
		parsedOK         bool
	)
	for _, block := range blocks {
		if block.Type != "text" && (block.Type != "" || block.Text == "") {
			continue
		}
		textTrimmed := bytes.TrimSpace([]byte(block.Text))
		if len(textTrimmed) == 0 {
			continue
		}
		var compactText bytes.Buffer
		if json.Compact(&compactText, textTrimmed) != nil {
			continue
		}
		// The text block is shown through Escape. Only a block whose displayed
		// form still decodes to the value the raw block carries can stand in
		// for the structured copy: Escape writes an invisible rune below
		// U+0100 and a lone carriage return as \xNN, which is not a JSON
		// escape, and a rune above U+FFFF as \u followed by five or six hex
		// digits, which JSON reads as a different rune and literal digits.
		if shown := hygiene.Escape(block.Text); shown != block.Text {
			var rawValue, shownValue any
			if decodeJSONExactNumbers(compactText.Bytes(), &rawValue) != nil ||
				decodeJSONExactNumbers([]byte(shown), &shownValue) != nil ||
				!reflect.DeepEqual(rawValue, shownValue) {
				continue
			}
		}
		if bytes.Equal(compactText.Bytes(), compactStructured.Bytes()) {
			return true
		}
		if !parsedReady {
			parsedReady = true
			parsedOK = decodeJSONExactNumbers(compactStructured.Bytes(), &parsedStructured) == nil
		}
		if !parsedOK {
			continue
		}
		var parsedText any
		if decodeJSONExactNumbers(compactText.Bytes(), &parsedText) != nil {
			continue
		}
		if reflect.DeepEqual(parsedText, parsedStructured) {
			return true
		}
	}
	return false
}

// decodeJSONExactNumbers decodes data with numbers kept as json.Number
// literals, so two distinct integers never collapse to the same float64 and
// compare equal. Numbers spelled differently (1 and 1.0) compare unequal,
// which errs toward keeping structuredContent rather than dropping it.
func decodeJSONExactNumbers(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing data after JSON value")
	}
	return nil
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

	if err := mcp.ValidateServerName(args.ServerName); err != nil {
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

	// Only now: ListResources connects lazily, which spawns the server process
	// — the effect the gate is there to decide about — and bounds the listing
	// under the server's configured timeout budget.
	res, err := mgr.ListResources(ctx, args.ServerName)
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

	if err := mcp.ValidateServerName(args.ServerName); err != nil {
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
