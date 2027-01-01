package devcouncil

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"sort"
	"strconv"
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
				"List available tools from configured Model Context Protocol (MCP 2.0) servers and Open Plugins. "+
					"Listing a server is what lets mcp_call_tool call it: list again after the server disconnects, restarts or announces that its tools changed.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"optional server name to filter by"},"tool_name":{"type":"string","description":"optional exact tool name to inspect with its full schema"},"include_schemas":{"type":"boolean","description":"include full inputSchema payloads (defaults to true for single-server or tool_name lookups and false for multi-server listings)"},"cursor":{"type":"string","description":"optional pagination cursor returned by a previous mcp_list_tools call"}},"required":[],"additionalProperties":false}`),
			Group:      tools.GroupMCP,
			ThirdParty: true,
			ReadOnly:   true,
			Handler:    r.mcpListTools,
			Extended:   true,
		},
		{
			Schema: schema("mcp_call_tool",
				"Call a tool on an external MCP 2.0 server or Open Plugin over stateless JSON-RPC. "+
					"The server needs a fresh tool listing first: call mcp_list_tools with its server_name (an authorized plugin manifest also counts). "+
					"A call to a server with no fresh listing, or to a tool its listing does not name, is refused before any approval prompt and nothing runs; "+
					"a listing goes stale when the server disconnects, restarts or announces that its tools changed.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"target MCP server name"},"tool_name":{"type":"string","description":"tool name to invoke"},"arguments":{"type":["object","string"],"description":"tool arguments object (optional; defaults to {})"}},"required":["server_name","tool_name"],"additionalProperties":false}`),
			Group:      tools.GroupMCP,
			ThirdParty: true,
			Handler:    r.mcpCallTool,
			Extended:   true,
		},
		{
			Schema: schema("mcp_list_resources",
				"List resources exposed by a target MCP server.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"target MCP server name"},"cursor":{"type":"string","description":"optional pagination cursor returned by a previous mcp_list_resources call"}},"required":["server_name"],"additionalProperties":false}`),
			Group:      tools.GroupMCP,
			ThirdParty: true,
			ReadOnly:   true,
			Handler:    r.mcpListResources,
			Extended:   true,
		},
		{
			Schema: schema("mcp_read_resource",
				"Read the contents of a resource from a target MCP server by URI.",
				`{"type":"object","properties":{"server_name":{"type":"string","description":"target MCP server name"},"uri":{"type":"string","description":"resource URI"},"offset":{"type":"integer","minimum":0,"description":"optional byte offset for continuing a large text resource"},"limit":{"type":"integer","minimum":1,"description":"optional maximum byte budget for a text resource chunk"}},"required":["server_name","uri"],"additionalProperties":false}`),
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

func (idx *mcpToolIndex) lookupState(server, tool string) (mcp.Tool, mcp.ToolLookupState) {
	idx.mu.RLock()
	list, listed := idx.servers[server]
	idx.mu.RUnlock()
	if !listed {
		return mcp.Tool{}, mcp.ToolLookupUnlisted
	}
	for _, t := range list {
		if t.Name == tool {
			copied := t
			if len(t.InputSchema) > 0 {
				copied.InputSchema = append(json.RawMessage(nil), t.InputSchema...)
			}
			return copied, mcp.ToolLookupFound
		}
	}
	return mcp.Tool{}, mcp.ToolLookupUnknown
}

func (idx *mcpToolIndex) lookup(server, tool string) (mcp.Tool, bool) {
	t, state := idx.lookupState(server, tool)
	return t, state == mcp.ToolLookupFound
}

func (idx *mcpToolIndex) invalidateServer(server string) {
	if server == "" {
		return
	}
	idx.mu.Lock()
	delete(idx.servers, server)
	idx.mu.Unlock()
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

// ensureMCPInvalidationHook subscribes Registry.mcpIndex to cache-invalidation
// events on mgr at most once per manager instance so Client.Close,
// notifications/tools/list_changed, stream EOF, and reconnects clear stale
// server entries from Registry.mcpIndex immediately.
func (r *Registry) ensureMCPInvalidationHook(mgr *mcp.Manager) {
	if mgr == nil || !mgr.Enabled() {
		return
	}
	r.mcpHookMu.Lock()
	defer r.mcpHookMu.Unlock()
	if r.mcpHookClosed || r.mcpHooked == mgr {
		return
	}
	if r.mcpUnhook != nil {
		r.mcpUnhook()
	}
	r.mcpHooked = mgr
	r.mcpUnhook = mgr.OnToolCacheInvalidated(r.mcpIndex.invalidateServer)
}

// releaseMCPInvalidationHook takes the registry's listener off the manager it
// subscribed to, so a closed Registry is neither kept alive by the manager nor
// called by it, and no later call subscribes it again.
func (r *Registry) releaseMCPInvalidationHook() {
	r.mcpHookMu.Lock()
	defer r.mcpHookMu.Unlock()
	r.mcpHookClosed = true
	if r.mcpUnhook != nil {
		r.mcpUnhook()
	}
	r.mcpUnhook, r.mcpHooked = nil, nil
}

// lookupMCPToolState resolves server/tool across the live client cache, the
// registry's synchronized listing index, and authorized static plugin
// manifests, distinguishing a known tool, an unknown tool on a listed server,
// and an unlisted server without starting any MCP server process.
func (r *Registry) lookupMCPToolState(mgr *mcp.Manager, server, tool string) (mcp.Tool, mcp.ToolLookupState) {
	if mgr != nil {
		if t, state := mgr.LookupCachedTool(server, tool); state != mcp.ToolLookupUnlisted {
			return t, state
		}
	}
	if t, state := r.mcpIndex.lookupState(server, tool); state != mcp.ToolLookupUnlisted {
		return t, state
	}
	if mgr != nil && mgr.Enabled() {
		for _, entry := range mgr.StaticServerTools() {
			if entry.Server != server {
				continue
			}
			for _, t := range entry.Tools {
				if t.Name == tool {
					return t, mcp.ToolLookupFound
				}
			}
			return mcp.Tool{}, mcp.ToolLookupUnknown
		}
	}
	return mcp.Tool{}, mcp.ToolLookupUnlisted
}

// lookupMCPTool returns the cached MCP tool definition from completed listings
// or authorized static plugin manifests.
func (r *Registry) lookupMCPTool(server, tool string) (mcp.Tool, bool) {
	t, state := r.lookupMCPToolState(r.deps.MCP, server, tool)
	return t, state == mcp.ToolLookupFound
}

// HasStaticMCPTools reports whether server already resolves from an authorized
// static plugin manifest without starting an MCP server process.
func (r *Registry) HasStaticMCPTools(server string) bool {
	if r == nil || server == "" {
		return false
	}
	mgr := r.deps.MCP
	if mgr == nil || !mgr.Enabled() {
		return false
	}
	for _, entry := range mgr.StaticServerTools() {
		if entry.Server == server {
			return true
		}
	}
	return false
}

// mcpBinding describes how an activated MCP tool alias must be invoked.
type mcpBinding struct {
	ServerName string `json:"server_name"`
	ToolName   string `json:"tool_name"`
	InvokeVia  string `json:"invoke_via"`
}

// hasMCPCallTool reports whether mcp_call_tool is registered on reg and
// whether it is currently active. Sub-agent subsets that withhold GroupMCP
// return (false, false) so MCP tools are neither advertised nor aliased.
func (r *Registry) hasMCPCallTool(reg *tools.Registry) (exists bool, active bool) {
	if reg == nil {
		return false, false
	}
	for _, s := range reg.Search("mcp_call_tool") {
		if s.Name == "mcp_call_tool" {
			return true, s.Active
		}
	}
	return false, false
}

// knownMCPTools merges authorized static plugin manifests and cached live
// server listings without spawning any MCP server process.
func (r *Registry) knownMCPTools() map[string][]mcp.Tool {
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
	return merged
}

// resolveMCPTarget resolves a target of the form "server:tool" or a unique
// bare MCP tool name against knownMCPTools. If two or more servers expose the
// same bare tool name, it fails closed with a disambiguation error listing the
// candidate server:tool names.
func (r *Registry) resolveMCPTarget(reg *tools.Registry, target string) (mcpBinding, bool, error) {
	hasMCPCall, _ := r.hasMCPCallTool(reg)
	if !hasMCPCall {
		return mcpBinding{}, false, nil
	}
	merged := r.knownMCPTools()
	if len(merged) == 0 {
		return mcpBinding{}, false, nil
	}

	if server, toolName, hasColon := strings.Cut(target, ":"); hasColon {
		if server == "" || toolName == "" {
			return mcpBinding{}, false, nil
		}
		for _, t := range merged[server] {
			if t.Name == toolName {
				return mcpBinding{
					ServerName: server,
					ToolName:   t.Name,
					InvokeVia:  "mcp_call_tool",
				}, true, nil
			}
		}
		return mcpBinding{}, false, nil
	}

	servers := make([]string, 0, len(merged))
	for server := range merged {
		servers = append(servers, server)
	}
	sort.Strings(servers)

	var matches []mcpBinding
	for _, server := range servers {
		for _, t := range merged[server] {
			if t.Name == target {
				matches = append(matches, mcpBinding{
					ServerName: server,
					ToolName:   t.Name,
					InvokeVia:  "mcp_call_tool",
				})
				break
			}
		}
	}
	switch len(matches) {
	case 0:
		return mcpBinding{}, false, nil
	case 1:
		return matches[0], true, nil
	default:
		candidates := make([]string, len(matches))
		for i, m := range matches {
			candidates[i] = m.ServerName + ":" + m.ToolName
		}
		return mcpBinding{}, false, fmt.Errorf(
			"ambiguous MCP tool %q is provided by multiple servers (%s); specify server:tool (e.g. %q)",
			target, strings.Join(candidates, ", "), candidates[0],
		)
	}
}

// searchMCPTools searches authorized static plugin manifests and cached live
// server listings, labelling each match with its target server name and
// ranking results by relevance tier then name then server.
func (r *Registry) searchMCPTools(reg *tools.Registry, query string) []tools.ToolSummary {
	// Respect sub-agent tool boundaries: if mcp_call_tool is not registered on
	// the dispatching registry, do not advertise MCP server tools.
	hasMCPCall, mcpCallActive := r.hasMCPCallTool(reg)
	if !hasMCPCall {
		return nil
	}

	merged := r.knownMCPTools()
	if len(merged) == 0 {
		return nil
	}

	servers := make([]string, 0, len(merged))
	for server := range merged {
		servers = append(servers, server)
	}
	sort.Strings(servers)

	var out []tools.ToolSummary
	for _, server := range servers {
		list := append([]mcp.Tool(nil), merged[server]...)
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		for _, t := range list {
			if _, matched := tools.ScoreSearchMatch(query, t.Name, tools.GroupMCP, server, t.Description); matched {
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
	tools.RankToolSummaries(query, out)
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
// note array, pagination metadata, and any policy demotion suffix appended by annotate.
const maxMCPListBudget = maxMCPResultBytes - 1024

func parseMCPCursor(cursor string) (int, error) {
	trimmed := strings.TrimSpace(cursor)
	if trimmed == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid pagination cursor %q: must be a non-negative integer offset", cursor)
	}
	return n, nil
}

func brokerMCPToolListSingle(server string, tList []mcp.Tool, toolName string, includeSchemas bool, cursor string) tools.Result {
	if toolName != "" {
		var matched []mcp.Tool
		for _, t := range tList {
			if t.Name == toolName {
				matched = append(matched, t)
				break
			}
		}
		if len(matched) == 0 {
			return tools.Errorf("tool %q not found on MCP server %q", toolName, server)
		}
		listed := formatMCPListedTools(matched, includeSchemas)
		payload := map[string]any{
			"server": server,
			"tools":  listed,
		}
		if data, err := json.Marshal(payload); err == nil && len(data) <= maxMCPListBudget {
			return tools.Result{Text: string(data)}
		}
		stripped := formatMCPListedTools(matched, false)
		note := fmt.Sprintf("mcp_list_tools for %q/%q exceeded the %d-byte budget with schema; omitted inputSchema payload",
			server, toolName, maxMCPResultBytes)
		return okDegraded(map[string]any{
			"server": server,
			"tools":  stripped,
		}, []string{note})
	}

	start, err := parseMCPCursor(cursor)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	if start > len(tList) {
		start = len(tList)
	}

	if start == 0 {
		listed := formatMCPListedTools(tList, includeSchemas)
		payload := map[string]any{
			"server": server,
			"tools":  listed,
		}
		if data, err := json.Marshal(payload); err == nil && len(data) <= maxMCPListBudget {
			return tools.Result{Text: string(data)}
		}
	}

	pack := func(withSchemas bool) ([]mcpListedTool, int) {
		slice := formatMCPListedTools(tList[start:], withSchemas)
		kept := make([]mcpListedTool, 0, len(slice))
		used := len(server) + 128
		for _, item := range slice {
			encoded, err := json.Marshal(item)
			if err != nil {
				continue
			}
			if len(kept) > 0 && used+len(encoded)+1 > maxMCPListBudget {
				break
			}
			if len(kept) == 0 && used+len(encoded)+1 > maxMCPListBudget {
				return nil, 0
			}
			kept = append(kept, item)
			used += len(encoded) + 1
		}
		return kept, start + len(kept)
	}

	schemasOmitted := false
	kept, nextIdx := pack(includeSchemas)
	if len(kept) == 0 && start < len(tList) && includeSchemas {
		kept, nextIdx = pack(false)
		schemasOmitted = true
	}
	if len(kept) == 0 && start < len(tList) {
		// Even a single schema-less entry exceeded the budget; truncate its description.
		item := formatMCPListedTools(tList[start:start+1], false)[0]
		item.Description = truncateUTF8Bytes(item.Description, 1024)
		kept = []mcpListedTool{item}
		nextIdx = start + 1
		schemasOmitted = true
	}

	payload := map[string]any{
		"server": server,
		"tools":  kept,
		"total":  len(tList),
	}
	var notes []string
	if nextIdx < len(tList) {
		nextCursor := strconv.Itoa(nextIdx)
		payload["next_cursor"] = nextCursor
		notes = append(notes, fmt.Sprintf("mcp_list_tools for %q returned %d of %d tools (offset %d); pass cursor=%q for the next page or tool_name to inspect one tool",
			server, len(kept), len(tList), start, nextCursor))
	}
	if schemasOmitted {
		notes = append(notes, fmt.Sprintf("mcp_list_tools for %q omitted inputSchema payloads on this page to stay within the %d-byte budget (pass tool_name to inspect one tool's schema)",
			server, maxMCPResultBytes))
	}
	if len(notes) > 0 {
		return okDegraded(payload, notes)
	}
	return ok(payload)
}

func brokerMCPToolListMulti(servers []mcp.ServerTools, toolName string, includeSchemas bool, cursor string) tools.Result {
	filtered := servers
	if toolName != "" {
		filtered = make([]mcp.ServerTools, 0, len(servers))
		for _, s := range servers {
			if s.Error != "" {
				filtered = append(filtered, s)
				continue
			}
			var matched []mcp.Tool
			for _, t := range s.Tools {
				if t.Name == toolName {
					matched = append(matched, t)
					break
				}
			}
			if len(matched) > 0 {
				filtered = append(filtered, mcp.ServerTools{
					Server: s.Server,
					Tools:  matched,
					Static: s.Static,
				})
			}
		}
		if len(filtered) == 0 {
			if len(servers) == 0 {
				return tools.Errorf("tool %q not found: no MCP servers configured", toolName)
			}
			searched := make([]string, 0, len(servers))
			for _, s := range servers {
				searched = append(searched, s.Server)
			}
			return tools.Errorf("tool %q not found on any MCP server (searched: %s)", toolName, strings.Join(searched, ", "))
		}
	}

	start, err := parseMCPCursor(cursor)
	if err != nil {
		return tools.Errorf("%v", err)
	}

	formatAll := func(withSchemas bool) []mcpListedServer {
		out := make([]mcpListedServer, len(filtered))
		for i, s := range filtered {
			out[i] = mcpListedServer{
				Server: s.Server,
				Tools:  formatMCPListedTools(s.Tools, withSchemas),
				Error:  s.Error,
				Static: s.Static,
			}
		}
		return out
	}

	if start == 0 {
		listed := formatAll(includeSchemas)
		payload := map[string]any{"servers": listed}
		if data, err := json.Marshal(payload); err == nil && len(data) <= maxMCPListBudget {
			return tools.Result{Text: string(data)}
		}
	}

	totalTools := 0
	for _, s := range filtered {
		totalTools += len(s.Tools)
	}

	pack := func(withSchemas bool) ([]mcpListedServer, int, int) {
		all := formatAll(withSchemas)
		keptServers := make([]mcpListedServer, 0, len(all))
		used := 128
		flatIdx := 0
		shownTools := 0
		nextFlatIdx := start
		budgetHit := false

		for _, s := range all {
			if len(s.Tools) == 0 {
				if start == 0 && !budgetHit {
					entry := mcpListedServer{Server: s.Server, Error: s.Error, Static: s.Static}
					hb, err := json.Marshal(entry)
					if err == nil && used+len(hb)+2 <= maxMCPListBudget {
						keptServers = append(keptServers, entry)
						used += len(hb) + 2
					}
				}
				continue
			}
			if flatIdx+len(s.Tools) <= start {
				flatIdx += len(s.Tools)
				continue
			}
			entry := mcpListedServer{Server: s.Server, Error: s.Error, Static: s.Static}
			hb, err := json.Marshal(entry)
			if err != nil {
				flatIdx += len(s.Tools)
				continue
			}
			if used+len(hb)+2 > maxMCPListBudget {
				budgetHit = true
				break
			}
			used += len(hb) + 2
			for _, t := range s.Tools {
				if flatIdx < start {
					flatIdx++
					continue
				}
				tb, err := json.Marshal(t)
				if err != nil {
					flatIdx++
					continue
				}
				if used+len(tb)+1 > maxMCPListBudget {
					budgetHit = true
					break
				}
				entry.Tools = append(entry.Tools, t)
				used += len(tb) + 1
				shownTools++
				flatIdx++
				nextFlatIdx = flatIdx
			}
			if len(entry.Tools) > 0 || entry.Error != "" {
				keptServers = append(keptServers, entry)
			}
			if budgetHit {
				break
			}
		}
		return keptServers, shownTools, nextFlatIdx
	}

	schemasOmitted := false
	keptServers, shownTools, nextIdx := pack(includeSchemas)
	if shownTools == 0 && start < totalTools && includeSchemas {
		keptServers, shownTools, nextIdx = pack(false)
		schemasOmitted = true
	}
	if shownTools == 0 && start < totalTools {
		// Even a single schema-less entry exceeded the budget; truncate its description.
		flatIdx := 0
		for _, s := range filtered {
			if len(s.Tools) == 0 {
				continue
			}
			if flatIdx+len(s.Tools) <= start {
				flatIdx += len(s.Tools)
				continue
			}
			toolIdx := start - flatIdx
			item := formatMCPListedTools(s.Tools[toolIdx:toolIdx+1], false)[0]
			item.Description = truncateUTF8Bytes(item.Description, 1024)
			if len(keptServers) > 0 && keptServers[len(keptServers)-1].Server == s.Server {
				keptServers[len(keptServers)-1].Tools = []mcpListedTool{item}
			} else {
				keptServers = append(keptServers, mcpListedServer{
					Server: s.Server,
					Tools:  []mcpListedTool{item},
					Error:  s.Error,
					Static: s.Static,
				})
			}
			shownTools = 1
			nextIdx = start + 1
			schemasOmitted = true
			break
		}
	}

	payload := map[string]any{
		"servers": keptServers,
		"total":   totalTools,
	}
	var notes []string
	if nextIdx < totalTools {
		nextCursor := strconv.Itoa(nextIdx)
		payload["next_cursor"] = nextCursor
		notes = append(notes, fmt.Sprintf("mcp_list_tools returned %d of %d tools across %d server(s); pass cursor=%q for the next page (or server_name + tool_name to inspect one tool)",
			shownTools, totalTools, len(keptServers), nextCursor))
	}
	if schemasOmitted {
		notes = append(notes, fmt.Sprintf("mcp_list_tools exceeded the %d-byte budget with schemas; omitted inputSchema payloads (pass server_name and tool_name to inspect one tool's schema)",
			maxMCPResultBytes))
	}
	if len(notes) > 0 {
		return okDegraded(payload, notes)
	}
	return ok(payload)
}

func (r *Registry) mcpListTools(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		ServerName     string `json:"server_name,omitempty"`
		ToolName       string `json:"tool_name,omitempty"`
		IncludeSchemas *bool  `json:"include_schemas,omitempty"`
		Cursor         string `json:"cursor,omitempty"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if args.ToolName != "" {
		if err := mcp.ValidateToolName(args.ToolName); err != nil {
			return tools.Errorf("%v", err)
		}
	}
	if _, err := parseMCPCursor(args.Cursor); err != nil {
		return tools.Errorf("%v", err)
	}

	mgr := r.getMCPManager()
	r.ensureMCPInvalidationHook(mgr)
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
		return annotate(brokerMCPToolListSingle(args.ServerName, tList, args.ToolName, includeSchemas, args.Cursor), decision)
	}

	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("listing MCP tools: %v", err)
	}
	includeSchemas := args.ToolName != ""
	if args.IncludeSchemas != nil {
		includeSchemas = *args.IncludeSchemas
	}
	return r.listAllMCPTools(ctx, mgr, args.ToolName, includeSchemas, args.Cursor)
}

// listAllMCPTools surveys every server, consulting the gate first for each one
// the survey would start. A server the gate refuses appears in the survey with
// the refusal as its Error, so it is not mistaken for a server with no tools;
// the servers that need no process (a manifest's static list) and the ones that
// cannot start (their own refusal says why) are surveyed as before.
func (r *Registry) listAllMCPTools(ctx context.Context, mgr *mcp.Manager, toolName string, includeSchemas bool, cursor string) tools.Result {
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

	result := brokerMCPToolListMulti(servers, toolName, includeSchemas, cursor)
	if len(denials) > 0 {
		result.Denials = denials
		if gatedCount > 0 && len(denials) == gatedCount && !succeeded {
			result.IsError = true
			result.Blocked = true
			result.Rule = denials[0].Rule
			result.Severity = denials[0].Severity
		}
	}
	return annotateAll(result, decisions...)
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
// Omitted, empty, or explicit JSON null arguments default to an empty JSON
// object ({}). A single layer of stringified JSON object (e.g. "{\"k\":\"v\"}")
// is unwrapped and strictly decoded; stringified "null", double-encoded strings,
// arrays, primitives, and malformed or duplicate-key JSON are rejected.
func decodeMCPCallArguments(raw json.RawMessage) (map[string]any, error) {
	rawArgs := bytes.TrimSpace(raw)
	if len(rawArgs) == 0 || bytes.Equal(rawArgs, []byte("null")) {
		return map[string]any{}, nil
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
	schemaErrorf := func(format string, a ...any) tools.Result {
		res := tools.Errorf(format, a...)
		res.SchemaError = true
		return res
	}
	if err := decode(call, &args); err != nil {
		return schemaErrorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.ServerName) == "" {
		return schemaErrorf("server_name is required")
	}
	if strings.TrimSpace(args.ToolName) == "" {
		return schemaErrorf("tool_name is required")
	}
	if err := mcp.ValidateServerName(args.ServerName); err != nil {
		return schemaErrorf("%v", err)
	}
	if err := mcp.ValidateToolName(args.ToolName); err != nil {
		return schemaErrorf("%v", err)
	}

	toolArgs, err := decodeMCPCallArguments(args.Arguments)
	if err != nil {
		res := tools.Errorf("%v", err)
		res.SchemaError = true
		return res
	}

	mgr := r.getMCPManager()
	r.ensureMCPInvalidationHook(mgr)
	// Asked before the gate so that a surface with no manager keeps reporting
	// the configuration fault it has, rather than a policy refusal for a call
	// that was never going to reach a server.
	if err := mgr.Unavailable(); err != nil {
		return tools.Errorf("calling MCP tool %s/%s: %v", args.ServerName, args.ToolName, err)
	}
	// Enforce local admission against a fresh server tool listing (or authorized
	// static plugin manifest) before policy gating so unknown tools and unlisted
	// servers fail locally without starting a server or showing approval prompts.
	toolDef, state := r.lookupMCPToolState(mgr, args.ServerName, args.ToolName)
	switch state {
	case mcp.ToolLookupUnlisted:
		return tools.Errorf("no fresh tool listing for MCP server %q: call mcp_list_tools with server_name=%q first before calling %s/%s. No action was taken.",
			args.ServerName, args.ServerName, args.ServerName, args.ToolName)
	case mcp.ToolLookupUnknown:
		return tools.Errorf("unknown MCP tool %s/%s: server %q does not list %q. Pick a listed tool or call mcp_list_tools with server_name=%q to refresh the server's tool list. No action was taken.",
			args.ServerName, args.ToolName, args.ServerName, args.ToolName, args.ServerName)
	}
	var schemaWarning string
	if len(toolDef.InputSchema) > 0 {
		var valErr error
		toolArgs, schemaWarning, valErr = mcp.NormalizeAndValidateToolArgumentsForWithWarning(args.ServerName, args.ToolName, toolDef.InputSchema, toolArgs)
		if valErr != nil {
			res := tools.Errorf("%s", valErr.Error())
			res.SchemaError = true
			return res
		}
		if schemaWarning != "" {
			mgr.RecordDiagnostic(args.ServerName, schemaWarning)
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
		errText := fmt.Sprintf("calling MCP tool %s/%s: %v", args.ServerName, args.ToolName, err)
		if schemaWarning != "" {
			errText += "\n[" + schemaWarning + "]"
		}
		return annotate(tools.Result{
			Text:    errText,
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
	if schemaWarning != "" {
		outText += "\n[" + schemaWarning + "]"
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

type mcpBrokeredResourceContent struct {
	URI        string `json:"uri,omitempty"`
	MIMEType   string `json:"mimeType,omitempty"`
	Text       string `json:"text,omitempty"`
	Summary    string `json:"summary,omitempty"`
	BlobBytes  int    `json:"blob_bytes,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	NextOffset *int   `json:"next_offset,omitempty"`
}

func brokerMCPResourceList(server string, resources []mcp.Resource, cursor string) tools.Result {
	start, err := parseMCPCursor(cursor)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	if start > len(resources) {
		start = len(resources)
	}

	if start == 0 {
		payload := map[string]any{
			"server":    server,
			"resources": resources,
		}
		if data, err := json.Marshal(payload); err == nil && len(data) <= maxMCPListBudget {
			return tools.Result{Text: string(data)}
		}
	}

	kept := make([]mcp.Resource, 0, len(resources)-start)
	used := len(server) + 128
	for _, res := range resources[start:] {
		encoded, err := json.Marshal(res)
		if err != nil {
			continue
		}
		if len(kept) > 0 && used+len(encoded)+1 > maxMCPListBudget {
			break
		}
		if len(kept) == 0 && used+len(encoded)+1 > maxMCPListBudget {
			trimmed := res
			trimmed.Description = truncateUTF8Bytes(trimmed.Description, 1024)
			kept = append(kept, trimmed)
			break
		}
		kept = append(kept, res)
		used += len(encoded) + 1
	}

	nextIdx := start + len(kept)
	payload := map[string]any{
		"server":    server,
		"resources": kept,
		"total":     len(resources),
	}
	if nextIdx < len(resources) {
		nextCursor := strconv.Itoa(nextIdx)
		payload["next_cursor"] = nextCursor
		note := fmt.Sprintf("mcp_list_resources for %q returned %d of %d resources (offset %d); pass cursor=%q for the next page",
			server, len(kept), len(resources), start, nextCursor)
		return okDegraded(payload, []string{note})
	}
	return ok(payload)
}

func advanceUTF8Offset(s string, offset int) int {
	if offset <= 0 {
		return 0
	}
	if offset >= len(s) {
		return len(s)
	}
	for offset < len(s) && !utf8.RuneStart(s[offset]) {
		offset++
	}
	return offset
}

func fitJSONTextChunk(s string, maxEncodedBytes int) string {
	if maxEncodedBytes <= 2 || s == "" {
		return ""
	}
	if enc, err := json.Marshal(s); err == nil && len(enc) <= maxEncodedBytes {
		return s
	}
	// Binary search the largest valid UTF-8 prefix whose JSON encoding fits.
	lo, hi := 0, min(len(s), maxEncodedBytes)
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		cand := truncateUTF8Bytes(s, mid)
		if len(cand) <= lo {
			_, size := utf8.DecodeRuneInString(s[lo:])
			next := lo + size
			if next > hi {
				hi = lo
				break
			}
			nextCand := s[:next]
			if utf8.ValidString(nextCand) {
				if enc, err := json.Marshal(nextCand); err == nil && len(enc) <= maxEncodedBytes {
					lo = next
					continue
				}
			}
			hi = lo
			break
		}
		if enc, err := json.Marshal(cand); err == nil && len(enc) <= maxEncodedBytes {
			lo = len(cand)
		} else {
			hi = mid - 1
		}
	}
	return truncateUTF8Bytes(s, lo)
}

func jsonEncodedLen(v any) int {
	data, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(data)
}

func degradedNotesBytes(notes []string) int {
	if len(notes) == 0 {
		return 0
	}
	return len(`,"degraded":`) + jsonEncodedLen(notes)
}

func degradedNoteDelta(notes []string, note string) int {
	noteLen := jsonEncodedLen(note)
	if len(notes) == 0 {
		return len(`,"degraded":[]`) + noteLen
	}
	return 1 + noteLen
}

func brokerMCPResourceRead(server, uri string, contents []mcp.ResourceContent, offset, limit int) tools.Result {
	basePayload := map[string]any{
		"server":   server,
		"uri":      uri,
		"contents": []mcpBrokeredResourceContent{},
	}
	usedBytes := jsonEncodedLen(basePayload)
	hasLimit := limit > 0
	remainingTextBudget := limit

	rendered := make([]mcpBrokeredResourceContent, 0, len(contents))
	var notes []string
	notesBytes := 0
	addNote := func(note string) {
		notes = append(notes, note)
		notesBytes = degradedNotesBytes(notes)
	}
	displayURI := uri
	if len(displayURI) > 256 {
		displayURI = truncateUTF8Bytes(displayURI, 256) + "..."
	}

	for idx, c := range contents {
		sepBytes := 0
		if len(rendered) > 0 {
			sepBytes = 1
		}

		item := mcpBrokeredResourceContent{
			URI:      c.URI,
			MIMEType: c.MIMEType,
		}
		if c.Blob != "" {
			blobBytes := len(c.Blob)
			if decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(c.Blob)); err == nil {
				blobBytes = len(decoded)
			}
			item.Summary = fmt.Sprintf("[blob: %d bytes]", blobBytes)
			item.BlobBytes = blobBytes
		}

		if c.Text == "" {
			itemBytes := jsonEncodedLen(item)
			if len(rendered) > 0 && usedBytes+notesBytes+sepBytes+itemBytes > maxMCPListBudget {
				addNote(fmt.Sprintf("resource %q omitted %d of %d content items to stay within the %d-byte budget",
					displayURI, len(contents)-idx, len(contents), maxMCPResultBytes))
				break
			}
			if len(rendered) == 0 && usedBytes+notesBytes+itemBytes > maxMCPListBudget && len(item.URI) > 1024 {
				item.URI = truncateUTF8Bytes(item.URI, 1024)
				itemBytes = jsonEncodedLen(item)
				addNote(fmt.Sprintf("resource %q truncated an oversized item URI to stay within the %d-byte budget",
					displayURI, maxMCPResultBytes))
			}
			rendered = append(rendered, item)
			usedBytes += sepBytes + itemBytes
			continue
		}

		escaped := hygiene.Escape(c.Text)
		start := advanceUTF8Offset(escaped, offset)
		if start >= len(escaped) {
			var pendingNote string
			noteDelta := 0
			if offset > 0 {
				pendingNote = fmt.Sprintf("offset %d is at or past the end of resource %q (%d bytes)", offset, uri, len(escaped))
				noteDelta = degradedNoteDelta(notes, pendingNote)
			}
			itemBytes := jsonEncodedLen(item)
			if len(rendered) > 0 && usedBytes+notesBytes+noteDelta+sepBytes+itemBytes > maxMCPListBudget {
				addNote(fmt.Sprintf("resource %q omitted %d of %d content items to stay within the %d-byte budget",
					displayURI, len(contents)-idx, len(contents), maxMCPResultBytes))
				break
			}
			if pendingNote != "" {
				addNote(pendingNote)
			}
			rendered = append(rendered, item)
			usedBytes += sepBytes + itemBytes
			continue
		}

		rem := escaped[start:]
		if !hasLimit || (len(rem) <= remainingTextBudget && jsonEncodedLen(rem) <= remainingTextBudget+2) {
			fullItem := item
			fullItem.Text = rem
			fullBytes := jsonEncodedLen(fullItem)
			if usedBytes+notesBytes+sepBytes+fullBytes <= maxMCPListBudget {
				rendered = append(rendered, fullItem)
				usedBytes += sepBytes + fullBytes
				if hasLimit {
					remainingTextBudget -= len(rem)
					if remainingTextBudget < 0 {
						remainingTextBudget = 0
					}
				}
				continue
			}
		}

		minTruncItem := item
		minTruncItem.Truncated = true
		minTruncBytes := jsonEncodedLen(minTruncItem)
		if len(rendered) > 0 && usedBytes+notesBytes+sepBytes+minTruncBytes > maxMCPListBudget {
			addNote(fmt.Sprintf("resource %q omitted %d of %d content items to stay within the %d-byte budget",
				displayURI, len(contents)-idx, len(contents), maxMCPResultBytes))
			break
		}
		if len(rendered) == 0 && usedBytes+notesBytes+minTruncBytes > maxMCPListBudget && len(item.URI) > 1024 {
			item.URI = truncateUTF8Bytes(item.URI, 1024)
			minTruncItem.URI = item.URI
			addNote(fmt.Sprintf("resource %q truncated an oversized item URI to stay within the %d-byte budget",
				displayURI, maxMCPResultBytes))
		}

		worstNext := len(escaped)
		metaItem := item
		metaItem.Truncated = true
		metaItem.NextOffset = &worstNext
		metaBytes := jsonEncodedLen(metaItem)

		worstNote := fmt.Sprintf("resource %q text could not fit any bytes at offset %d within the current budget; retry with a larger limit or read remaining items separately",
			uri, start)
		noteReserve := degradedNoteDelta(notes, worstNote)
		if len(rendered) > 0 && usedBytes+notesBytes+noteReserve+sepBytes+minTruncBytes > maxMCPListBudget {
			addNote(fmt.Sprintf("resource %q omitted %d of %d content items to stay within the %d-byte budget",
				displayURI, len(contents)-idx, len(contents), maxMCPResultBytes))
			break
		}

		wireMaxEncoded := maxMCPListBudget - usedBytes - notesBytes - noteReserve - sepBytes - metaBytes - len(`,"text":`)
		if wireMaxEncoded < 0 {
			wireMaxEncoded = 0
		}
		maxEncodedBytes := wireMaxEncoded
		if hasLimit {
			limitMaxEncoded := 0
			if remainingTextBudget > 0 {
				limitMaxEncoded = remainingTextBudget + 2
			}
			if limitMaxEncoded < maxEncodedBytes {
				maxEncodedBytes = limitMaxEncoded
			}
		}

		chunk := fitJSONTextChunk(rem, maxEncodedBytes)
		if hasLimit && len(chunk) > remainingTextBudget {
			chunk = truncateUTF8Bytes(chunk, remainingTextBudget)
		}
		item.Text = chunk
		if hasLimit {
			remainingTextBudget -= len(chunk)
			if remainingTextBudget < 0 {
				remainingTextBudget = 0
			}
		}
		if len(chunk) < len(rem) {
			item.Truncated = true
			if len(chunk) == 0 {
				addNote(fmt.Sprintf("resource %q text could not fit any bytes at offset %d within the current budget; retry with a larger limit or read remaining items separately",
					uri, start))
			} else {
				next := start + len(chunk)
				item.NextOffset = &next
				addNote(fmt.Sprintf("resource %q text was truncated at %d bytes; pass offset=%d to continue",
					uri, len(chunk), next))
			}
		}
		rendered = append(rendered, item)
		usedBytes += sepBytes + jsonEncodedLen(item)
	}

	payload := map[string]any{
		"server":   server,
		"uri":      uri,
		"contents": rendered,
	}
	if len(notes) > 0 {
		return okDegraded(payload, notes)
	}
	return ok(payload)
}

func (r *Registry) mcpListResources(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		ServerName string `json:"server_name"`
		Cursor     string `json:"cursor,omitempty"`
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
	if _, err := parseMCPCursor(args.Cursor); err != nil {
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

	return annotate(brokerMCPResourceList(args.ServerName, res, args.Cursor), decision)
}

func (r *Registry) mcpReadResource(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		ServerName string `json:"server_name"`
		URI        string `json:"uri"`
		Offset     int    `json:"offset,omitempty"`
		Limit      int    `json:"limit,omitempty"`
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
	if args.Offset < 0 {
		return tools.Errorf("offset must be >= 0, got %d", args.Offset)
	}
	if args.Limit < 0 {
		return tools.Errorf("limit must be >= 1, got %d", args.Limit)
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

	return annotate(brokerMCPResourceRead(args.ServerName, args.URI, contents, args.Offset, args.Limit), decision)
}
