package serve

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const (
	toolReviewGrep          = "review_grep"
	toolReviewDevmapOutline = "review_devmap_outline"
	toolReviewSource        = "review_source"
	toolReviewSymbol        = "review_symbol"

	maxReviewGrepMatches     = 30
	maxReviewGrepOutputBytes = 16 << 10
	maxReviewDevmapBytes     = 16 << 10
)

// prReviewAllowedReadOnlyTools is the exact allowlist of read-only tools a
// reviewer persona may be offered inside agent.Loop. Any tool outside this
// set fails isolationHeld.
var prReviewAllowedReadOnlyTools = map[string]bool{
	toolReviewGrep:          true,
	toolReviewDevmapOutline: true,
	toolReviewSource:        true,
	toolReviewSymbol:        true,
}

// PRReviewGrepClient is the bounded lexical repository search boundary used by
// the read-only review_grep tool (implemented by *dcgrep.Client). It is the
// scan plane's ScanText, one DevCouncil search client, not a second one.
type PRReviewGrepClient = ScanText

// resolvePRReviewGrepClient resolves a read-only dcgrep client whose binary
// lies strictly outside the untrusted checkout root. Returns (client, status, reason).
func (m *PRReviewModule) resolvePRReviewGrepClient(ctx context.Context, root string) (PRReviewGrepClient, string, string) {
	if m.Deps.GrepClient != nil {
		c := m.Deps.GrepClient(root)
		if c == nil {
			return nil, PRCheckNotRun, "dcgrep client factory returned nil"
		}
		return c, PRCheckPassed, ""
	}
	var comp hostprogram.Component
	if bin := strings.TrimSpace(m.Deps.GrepBinary); bin != "" || m.Deps.GrepRefused != "" {
		comp = hostprogram.Component{
			Path:    bin,
			Chosen:  m.Deps.GrepChosen,
			Refused: m.Deps.GrepRefused,
		}
	} else if envBin := strings.TrimSpace(os.Getenv("MANVI_GREP_BINARY")); envBin != "" {
		comp = hostprogram.Setting("MANVI_GREP_BINARY", "dcgrep", envBin)
	} else {
		return nil, PRCheckNotRun, "dcgrep binary is not configured (set MANVI_GREP_BINARY)"
	}
	bin, err := comp.For(ctx, root)
	if err != nil {
		return nil, PRCheckNotRun, err.Error()
	}
	if !filepath.IsAbs(bin) {
		return nil, PRCheckNotRun, fmt.Sprintf("dcgrep binary %q must be an absolute path outside the checkout", bin)
	}
	within, err := pathWithin(root, bin)
	if err != nil {
		return nil, PRCheckNotRun, fmt.Sprintf("dcgrep binary %q could not be validated: %v", bin, err)
	}
	if within {
		return nil, PRCheckNotRun, fmt.Sprintf("refusing dcgrep binary %q inside untrusted checkout root", bin)
	}
	info, statErr := os.Stat(bin)
	if statErr != nil || !execfile.Runnable(bin, info) {
		return nil, PRCheckNotRun, fmt.Sprintf("dcgrep binary %q is not executable", bin)
	}
	return dcgrep.New(bin, root), PRCheckPassed, ""
}

// withoutPRDevmapRepository drops the envelope's repository member: the
// checkout's path on this host, which no reviewer needs.
func withoutPRDevmapRepository(raw jsontext.Value) jsontext.Value {
	var doc map[string]jsontext.Value
	if json.Unmarshal(raw, &doc) != nil {
		return raw
	}
	if _, ok := doc["repository"]; !ok {
		return raw
	}
	delete(doc, "repository")
	out, err := json.Marshal(doc, json.Deterministic(true))
	if err != nil {
		return raw
	}
	return out
}

// scrubReviewToolOutput passes read-only review tool output through dcredact
// and the process credential scrubber before it can enter session logs or LLM
// egress. Any dcredact failure fails closed.
func scrubReviewToolOutput(ctx context.Context, text string, dcScrubber *dcredact.Scrubber, credScrubber redact.CredentialCleaner) (string, error) {
	if dcScrubber != nil && text != "" {
		clean, err := dcScrubber.Scrub(ctx, text)
		if err != nil {
			return "", fmt.Errorf("dcredact tool output redaction failed: %w", err)
		}
		text = clean
	}
	if credScrubber != nil && text != "" {
		text = credScrubber.Clean(text)
	}
	return text, nil
}

// filterSecretPathsInDevmapJSON removes any entry referencing a path matching
// policy.SecretPathSpelling from a DevMap JSON payload before it is returned
// to a reviewer persona, returning the filtered JSON and the count of withheld
// entries.
func filterSecretPathsInDevmapJSON(raw []byte) (string, int, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "{}", 0, nil
	}
	var doc any
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		return "", 0, fmt.Errorf("invalid devmap JSON payload: %w", err)
	}
	filtered, keep, withheld := filterSecretPathsValue(doc)
	if !keep {
		filtered = nil
	}
	encoded, err := json.Marshal(filtered, json.Deterministic(true))
	if err != nil {
		return "", 0, fmt.Errorf("re-encode filtered devmap payload: %w", err)
	}
	return string(encoded), withheld, nil
}

func filterSecretPathsValue(v any) (any, bool, int) {
	switch x := v.(type) {
	case map[string]any:
		for _, k := range []string{"path", "file", "file_path", "Path", "File", "FilePath"} {
			if rawPath, ok := x[k].(string); ok && policy.SecretPathSpelling(rawPath) {
				return nil, false, 1
			}
		}
		out := make(map[string]any, len(x))
		withheld := 0
		for k, val := range x {
			if policy.SecretPathSpelling(k) {
				withheld++
				continue
			}
			fv, keep, w := filterSecretPathsValue(val)
			withheld += w
			if keep {
				out[k] = fv
			}
		}
		return out, true, withheld
	case []any:
		out := make([]any, 0, len(x))
		withheld := 0
		for _, item := range x {
			if s, ok := item.(string); ok && policy.SecretPathSpelling(s) {
				withheld++
				continue
			}
			fv, keep, w := filterSecretPathsValue(item)
			withheld += w
			if keep {
				out = append(out, fv)
			}
		}
		return out, true, withheld
	case string:
		if policy.SecretPathSpelling(x) {
			return "[WITHHELD_SECRET_PATH]", true, 1
		}
		return x, true, 0
	default:
		return v, true, 0
	}
}

// prReviewDevmapEnvelope wraps read-only DevMap tool answers with protected
// completeness and index-freshness metadata matching manvi/devcouncil/codegraph.go
// and tools.protectedJSONKeys.
type prReviewDevmapEnvelope struct {
	IndexNotice     string         `json:"index_notice,omitempty"`
	IndexGeneration *int           `json:"index_generation,omitempty"`
	Stale           bool           `json:"stale,omitzero"`
	Withheld        int            `json:"withheld,omitzero"`
	AnswerIsPartial bool           `json:"answer_is_partial,omitzero"`
	Answer          jsontext.Value `json:"answer"`
}

func formatPRReviewDevmapResult(
	ctx context.Context,
	toolName string,
	adv mapclient.AdvancedResult,
	want *mapclient.Status,
	dcScrubber *dcredact.Scrubber,
	scrubber redact.CredentialCleaner,
) tools.Result {
	filtered, withheld, filterErr := filterSecretPathsInDevmapJSON(adv.Data)
	if filterErr != nil {
		return tools.Result{Text: fmt.Sprintf("%s filtering failed: %v", toolName, filterErr), IsError: true}
	}

	env := prReviewDevmapEnvelope{
		Withheld: withheld,
		Answer:   jsontext.Value(filtered),
	}
	if withheld > 0 {
		env.AnswerIsPartial = true
	}

	var notices []string
	if adv.Index == nil {
		env.Stale = true
		env.AnswerIsPartial = true
		notices = append(notices, "DevMap did not report index freshness metadata; treat this answer as potentially stale")
	} else {
		gen := adv.Index.GenerationID
		env.IndexGeneration = &gen
		if !adv.Index.IsFresh {
			env.Stale = true
			env.AnswerIsPartial = true
			notices = append(notices, fmt.Sprintf("DevMap index generation %d is stale relative to the checkout", gen))
		}
	}

	if want != nil {
		if why := prSameSnapshot(want, adv.Index); why != "" {
			env.Stale = true
			env.AnswerIsPartial = true
			notices = append(notices, why)
		}
	}

	if payloadNotices := scanPRReviewDevmapCompleteness([]byte(filtered)); len(payloadNotices) > 0 {
		env.AnswerIsPartial = true
		notices = append(notices, payloadNotices...)
	}

	if len(notices) > 0 {
		env.IndexNotice = strings.Join(notices, "; ")
	}

	encoded, err := json.Marshal(env, json.Deterministic(true))
	if err != nil {
		return tools.Result{Text: fmt.Sprintf("%s envelope encoding failed: %v", toolName, err), IsError: true}
	}
	scrubbed, scrubErr := scrubReviewToolOutput(ctx, string(encoded), dcScrubber, scrubber)
	if scrubErr != nil {
		return tools.Result{Text: scrubErr.Error(), IsError: true}
	}
	capped, _ := tools.CapTextToBytes(toolName, scrubbed, maxReviewDevmapBytes)
	return tools.Result{Text: capped}
}

const maxPRDevmapScanDepth = 8

// scanPRReviewDevmapCompleteness walks a secret-filtered DevMap JSON payload
// (bounded in depth) and returns human-readable notices for any completeness,
// unavailability, truncation, walk_incomplete, or unavailable-resolution signal.
func scanPRReviewDevmapCompleteness(raw []byte) []string {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	var notices []string
	seen := make(map[string]bool)
	add := func(msg string) {
		msg = strings.TrimSpace(msg)
		if msg != "" && !seen[msg] {
			seen[msg] = true
			notices = append(notices, msg)
		}
	}
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > maxPRDevmapScanDepth || v == nil {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			if c, ok := x["complete"].(bool); ok && !c {
				add("DevMap payload reports complete=false")
			}
			if u, exists := x["unavailable"]; exists && u != nil {
				switch uv := u.(type) {
				case []any:
					if len(uv) > 0 {
						var kinds []string
						for _, elem := range uv {
							if m, ok := elem.(map[string]any); ok {
								if k, ok := m["kind"].(string); ok && strings.TrimSpace(k) != "" {
									kinds = append(kinds, strings.TrimSpace(k))
								}
							}
						}
						if len(kinds) > 0 {
							add("DevMap payload reports unavailable item(s): " + strings.Join(kinds, ", "))
						} else {
							add(fmt.Sprintf("DevMap payload reports %d unavailable item(s)", len(uv)))
						}
					}
				case string:
					if s := strings.TrimSpace(uv); s != "" {
						add("DevMap payload reports unavailable: " + s)
					}
				}
			}
			if tr, ok := x["truncated"].(bool); ok && tr {
				add("DevMap payload is truncated")
			}
			if wi, exists := x["walk_incomplete"]; exists && wi != nil {
				switch wv := wi.(type) {
				case string:
					if s := strings.TrimSpace(wv); s != "" {
						add("DevMap walk_incomplete: " + s)
					}
				case bool:
					if wv {
						add("DevMap walk_incomplete=true")
					}
				}
			}
			if res, exists := x["resolution"]; exists && res != nil {
				if reason := prDevmapResolutionNotice(res); reason != "" {
					add("DevMap resolution unavailable: " + reason)
				}
			}
			// Walk nested values in deterministic key order.
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			// Simple insertion sort avoids importing slices/sort for tiny maps.
			for i := 1; i < len(keys); i++ {
				for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
					keys[j], keys[j-1] = keys[j-1], keys[j]
				}
			}
			for _, k := range keys {
				if k == "resolution" || k == "unavailable" {
					continue
				}
				walk(x[k], depth+1)
			}
		case []any:
			for _, elem := range x {
				walk(elem, depth+1)
			}
		}
	}
	walk(parsed, 0)
	return notices
}

func prDevmapResolutionNotice(v any) string {
	switch rv := v.(type) {
	case string:
		s := strings.TrimSpace(rv)
		if s == "" || strings.EqualFold(s, "available") {
			return ""
		}
		return s
	case map[string]any:
		if unavail, ok := rv["Unavailable"].(map[string]any); ok {
			if reason, ok := unavail["reason"].(string); ok && strings.TrimSpace(reason) != "" {
				return strings.TrimSpace(reason)
			}
			return "Unavailable"
		}
		if len(rv) == 0 {
			return ""
		}
		return "Unavailable"
	default:
		return "Unavailable"
	}
}

// prReviewToolDeps is what a reviewer's tools read from.
type prReviewToolDeps struct {
	// files reads the reviewed commit, for review_source and review_symbol.
	files *prHeadFiles
	// index is the DevMap snapshot the blast proved to describe headSHA, or
	// nil when none was: an answer from any other is marked as possibly stale.
	index      *mapclient.Status
	grep       PRReviewGrepClient
	devmap     DevmapClient
	dcScrubber *dcredact.Scrubber
	scrubber   redact.CredentialCleaner
	// allowance is how many bytes the tools may return over the whole review.
	allowance int
	// atHead says the checkout is clean at the reviewed head, which is what
	// review_grep searches.
	atHead bool
}

// buildPRReviewToolRegistry builds a fresh, strictly read-only tools.Registry
// exposing only bounded dcgrep and DevMap tools for a reviewer persona. No
// write, edit, delete, or shell-mutation tools are ever registered. Every tool
// enforces policy.SecretPathSpelling and dcredact scrubbing before egress.
func buildPRReviewToolRegistry(b *bus.Bus, d prReviewToolDeps) (*tools.Registry, error) {
	grepClient, devmapClient, dcScrubber, scrubber := d.grep, d.devmap, d.dcScrubber, d.scrubber
	meter := &prReviewToolMeter{left: d.allowance}
	reg := tools.NewRegistry(b)
	if scrubber != nil {
		reg.SetScrubber(scrubber.Clean)
	}

	if grepClient != nil {
		if err := reg.Register(tools.Tool{
			Group:      tools.GroupNav,
			ReadOnly:   true,
			ThirdParty: true,
			Schema: llm.ToolSchema{
				Name:        toolReviewGrep,
				Description: "Search repository files using bounded lexical regex/literal grep (dcgrep) to verify call sites, definitions, and references.",
				InputSchema: []byte(jsontext.Value(`{
					"type": "object",
					"properties": {
						"pattern": {"type": "string", "description": "Regex or literal pattern to search for"},
						"path": {"type": "string", "description": "Optional repository-relative subdirectory or file path"},
						"literal": {"type": "boolean", "description": "Treat pattern as a literal string instead of regex"},
						"max_matches": {"type": "integer", "description": "Maximum matches to return (1-30, default 20)"}
					},
					"required": ["pattern"],
					"additionalProperties": false
				}`)),
			},
			Handler: meter.wrap(toolReviewGrep, func(ctx context.Context, call tools.Call) tools.Result {
				var args struct {
					Pattern    string `json:"pattern"`
					Path       string `json:"path,omitempty"`
					Literal    bool   `json:"literal,omitempty"`
					MaxMatches int    `json:"max_matches,omitempty"`
				}
				if err := json.Unmarshal(call.Arguments, &args); err != nil {
					return tools.Result{Text: fmt.Sprintf("invalid review_grep arguments: %v", err), IsError: true}
				}
				args.Pattern = strings.TrimSpace(args.Pattern)
				if args.Pattern == "" {
					return tools.Result{Text: "review_grep requires a non-empty pattern", IsError: true}
				}
				if args.Path != "" {
					if err := checkPRReviewRepoPath(args.Path); err != nil {
						return tools.Result{Text: fmt.Sprintf("invalid path %q: %v", args.Path, err), IsError: true}
					}
					if policy.SecretPathSpelling(args.Path) {
						return tools.Result{Text: fmt.Sprintf("refused: path %q matches secret-path policy", args.Path), IsError: true}
					}
				}
				limit := args.MaxMatches
				if limit <= 0 {
					limit = 20
				} else if limit > maxReviewGrepMatches {
					limit = maxReviewGrepMatches
				}
				res, err := grepClient.Search(ctx, dcgrep.Request{
					Pattern:      args.Pattern,
					Path:         args.Path,
					FixedStrings: args.Literal,
					MaxResults:   limit,
				})
				if err != nil {
					return tools.Result{Text: fmt.Sprintf("dcgrep search failed: %v", err), IsError: true}
				}
				if res == nil || !res.OK {
					msg := "dcgrep search did not succeed"
					if res != nil && res.Error != "" {
						msg = "dcgrep search error: " + res.Error
					}
					return tools.Result{Text: msg, IsError: true}
				}
				var out strings.Builder
				kept := 0
				withheld := 0
				byteTruncated := false
				var body strings.Builder
				for _, m := range res.Matches {
					if policy.SecretPathSpelling(m.Path) {
						withheld++
						continue
					}
					line := fmt.Sprintf("%s:%d: %s\n", m.Path, m.LineNumber, strings.TrimRight(m.Line, "\r\n"))
					if body.Len()+len(line) > maxReviewGrepOutputBytes {
						byteTruncated = true
						body.WriteString("... (output truncated)\n")
						break
					}
					body.WriteString(line)
					kept++
				}
				if !d.atHead {
					out.WriteString("Note: this searched the checkout, which is not clean at the reviewed commit; read the lines with " + toolReviewSource + " before relying on them\n")
				}
				fmt.Fprintf(&out, "dcgrep matches=%d withheld_secret_paths=%d truncated=%t\n", kept, withheld, res.Truncated || byteTruncated)
				out.WriteString(body.String())
				scrubbed, scrubErr := scrubReviewToolOutput(ctx, out.String(), dcScrubber, scrubber)
				if scrubErr != nil {
					return tools.Result{Text: scrubErr.Error(), IsError: true}
				}
				return tools.Result{Text: scrubbed}
			}),
		}); err != nil {
			return nil, fmt.Errorf("register %s: %w", toolReviewGrep, err)
		}
	}

	if devmapClient != nil {
		if err := reg.Register(tools.Tool{
			Group:      tools.GroupNav,
			ReadOnly:   true,
			ThirdParty: true,
			Schema: llm.ToolSchema{
				Name:        toolReviewDevmapOutline,
				Description: "Inspect the symbol outline of a repository-relative file via DevMap (read-only).",
				InputSchema: []byte(jsontext.Value(`{
					"type": "object",
					"properties": {
						"path": {"type": "string", "description": "Repository-relative file path"}
					},
					"required": ["path"],
					"additionalProperties": false
				}`)),
			},
			Handler: meter.wrap(toolReviewDevmapOutline, func(ctx context.Context, call tools.Call) tools.Result {
				var args struct {
					Path string `json:"path"`
				}
				if err := json.Unmarshal(call.Arguments, &args); err != nil {
					return tools.Result{Text: fmt.Sprintf("invalid review_devmap_outline arguments: %v", err), IsError: true}
				}
				if err := checkPRReviewRepoPath(args.Path); err != nil {
					return tools.Result{Text: fmt.Sprintf("invalid path %q: %v", args.Path, err), IsError: true}
				}
				if policy.SecretPathSpelling(args.Path) {
					return tools.Result{Text: fmt.Sprintf("refused: path %q matches secret-path policy", args.Path), IsError: true}
				}
				adv, err := devmapClient.Advanced(ctx, mapclient.AdvancedQuery{
					Kind: mapclient.QuerySkeleton,
					File: args.Path,
				})
				if err != nil {
					return tools.Result{Text: "DevMap could not outline this file; read it with " + toolReviewSource, IsError: true}
				}
				adv.Data = withoutPRDevmapRepository(adv.Data)
				// An outline names other files (imports, includes) as well as
				// its own symbols: it is filtered by the same secret-path rule
				// as the impact answer before it can reach the provider.
				return formatPRReviewDevmapResult(ctx, toolReviewDevmapOutline, adv, d.index, dcScrubber, scrubber)
			}),
		}); err != nil {
			return nil, fmt.Errorf("register %s: %w", toolReviewDevmapOutline, err)
		}

		if err := reg.Register(tools.Tool{
			Group:      tools.GroupNav,
			ReadOnly:   true,
			ThirdParty: true,
			Schema: llm.ToolSchema{
				Name:        toolReviewSymbol,
				Description: "Find a symbol in the repository (DevMap) and see its code, every caller with the lines that call it, and what it calls. Use it to check a caller, callee or definition the diff does not show.",
				InputSchema: []byte(jsontext.Value(`{
					"type": "object",
					"properties": {
						"name": {"type": "string", "description": "Function, method or type name: Run, Loop.Run, or path/file.go::Loop.Run when several share a name"}
					},
					"required": ["name"],
					"additionalProperties": false
				}`)),
			},
			Handler: meter.wrap(toolReviewSymbol, d.runReviewSymbol),
		}); err != nil {
			return nil, fmt.Errorf("register %s: %w", toolReviewSymbol, err)
		}
	}

	// Alone it finds nothing: a review with neither index nor search keeps to
	// the diff and one step.
	if grepClient != nil || devmapClient != nil {
		if err := reg.Register(tools.Tool{
			Group:      tools.GroupNav,
			ReadOnly:   true,
			ThirdParty: true,
			Schema: llm.ToolSchema{
				Name:        toolReviewSource,
				Description: "Read lines of any repository file as of the reviewed head, up to 200 lines a call.",
				InputSchema: []byte(jsontext.Value(`{
					"type": "object",
					"properties": {
						"path": {"type": "string", "description": "Repository-relative file path"},
						"start_line": {"type": "integer", "description": "First line (default 1)"},
						"end_line": {"type": "integer", "description": "Last line"}
					},
					"required": ["path"],
					"additionalProperties": false
				}`)),
			},
			Handler: meter.wrap(toolReviewSource, d.runReviewSource),
		}); err != nil {
			return nil, fmt.Errorf("register %s: %w", toolReviewSource, err)
		}
	}

	return reg, nil
}

// isPRReviewToolAllowed reports whether toolName is in the read-only review
// tool allowlist.
func isPRReviewToolAllowed(toolName string) bool {
	return prReviewAllowedReadOnlyTools[toolName]
}
