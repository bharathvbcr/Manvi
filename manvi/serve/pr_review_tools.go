package serve

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const (
	toolReviewGrep          = "review_grep"
	toolReviewDevmapOutline = "review_devmap_outline"
	toolReviewDevmapImpact  = "review_devmap_impact"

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
	toolReviewDevmapImpact:  true,
}

// PRReviewGrepClient is the bounded lexical repository search boundary used by
// the read-only review_grep tool (implemented by *dcgrep.Client). It is the
// scan plane's ScanText, one DevCouncil search client, not a second one.
type PRReviewGrepClient = ScanText

// resolvePRReviewGrepClient resolves a read-only dcgrep client whose binary
// lies strictly outside the untrusted checkout root. Returns (client, status, reason).
func (m *PRReviewModule) resolvePRReviewGrepClient(root string) (PRReviewGrepClient, string, string) {
	if m.Deps.GrepClient != nil {
		c := m.Deps.GrepClient(root)
		if c == nil {
			return nil, PRCheckNotRun, "dcgrep client factory returned nil"
		}
		return c, PRCheckPassed, ""
	}
	bin := strings.TrimSpace(m.Deps.GrepBinary)
	if bin == "" {
		bin = strings.TrimSpace(os.Getenv("MANVI_GREP_BINARY"))
	}
	if bin == "" {
		return nil, PRCheckNotRun, "dcgrep binary is not configured (set MANVI_GREP_BINARY)"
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
	if statErr != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return nil, PRCheckNotRun, fmt.Sprintf("dcgrep binary %q is not executable", bin)
	}
	return dcgrep.New(bin, root), PRCheckPassed, ""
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
// to a reviewer persona.
func filterSecretPathsInDevmapJSON(raw []byte) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", nil
	}
	var doc any
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		return "", fmt.Errorf("invalid devmap JSON payload: %w", err)
	}
	filtered, _ := filterSecretPathsValue(doc)
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return "", fmt.Errorf("re-encode filtered devmap payload: %w", err)
	}
	return string(encoded), nil
}

func filterSecretPathsValue(v any) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		for _, k := range []string{"path", "file", "file_path", "Path", "File", "FilePath"} {
			if rawPath, ok := x[k].(string); ok && policy.SecretPathSpelling(rawPath) {
				return nil, false
			}
		}
		out := make(map[string]any, len(x))
		for k, val := range x {
			if policy.SecretPathSpelling(k) {
				continue
			}
			fv, keep := filterSecretPathsValue(val)
			if keep {
				out[k] = fv
			}
		}
		return out, true
	case []any:
		out := make([]any, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok && policy.SecretPathSpelling(s) {
				continue
			}
			fv, keep := filterSecretPathsValue(item)
			if keep {
				out = append(out, fv)
			}
		}
		return out, true
	case string:
		if policy.SecretPathSpelling(x) {
			return "[WITHHELD_SECRET_PATH]", true
		}
		return x, true
	default:
		return v, true
	}
}

// buildPRReviewToolRegistry builds a fresh, strictly read-only tools.Registry
// exposing only bounded dcgrep and DevMap tools for a reviewer persona. No
// write, edit, delete, or shell-mutation tools are ever registered. Every tool
// enforces policy.SecretPathSpelling and dcredact scrubbing before egress.
func buildPRReviewToolRegistry(b *bus.Bus, grepClient PRReviewGrepClient, devmapClient DevmapClient, dcScrubber *dcredact.Scrubber, scrubber redact.CredentialCleaner) (*tools.Registry, error) {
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
			Handler: func(ctx context.Context, call tools.Call) tools.Result {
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
				if limit <= 0 || limit > maxReviewGrepMatches {
					limit = 20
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
				var body strings.Builder
				for _, m := range res.Matches {
					if policy.SecretPathSpelling(m.Path) {
						withheld++
						continue
					}
					line := fmt.Sprintf("%s:%d: %s\n", m.Path, m.LineNumber, strings.TrimRight(m.Line, "\r\n"))
					if body.Len()+len(line) > maxReviewGrepOutputBytes {
						body.WriteString("... (output truncated)\n")
						break
					}
					body.WriteString(line)
					kept++
				}
				fmt.Fprintf(&out, "dcgrep matches=%d withheld_secret_paths=%d truncated=%t\n", kept, withheld, res.Truncated)
				out.WriteString(body.String())
				scrubbed, scrubErr := scrubReviewToolOutput(ctx, out.String(), dcScrubber, scrubber)
				if scrubErr != nil {
					return tools.Result{Text: scrubErr.Error(), IsError: true}
				}
				return tools.Result{Text: scrubbed}
			},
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
			Handler: func(ctx context.Context, call tools.Call) tools.Result {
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
					return tools.Result{Text: fmt.Sprintf("devmap outline failed: %v", err), IsError: true}
				}
				// An outline names other files (imports, includes) as well as
				// its own symbols: it is filtered by the same secret-path rule
				// as the impact answer before it can reach the provider.
				out, filterErr := filterSecretPathsInDevmapJSON(adv.Data)
				if filterErr != nil {
					return tools.Result{Text: fmt.Sprintf("devmap outline filtering failed: %v", filterErr), IsError: true}
				}
				if len(out) > maxReviewDevmapBytes {
					out = out[:maxReviewDevmapBytes] + "\n... (truncated)"
				}
				scrubbed, scrubErr := scrubReviewToolOutput(ctx, out, dcScrubber, scrubber)
				if scrubErr != nil {
					return tools.Result{Text: scrubErr.Error(), IsError: true}
				}
				return tools.Result{Text: scrubbed}
			},
		}); err != nil {
			return nil, fmt.Errorf("register %s: %w", toolReviewDevmapOutline, err)
		}

		if err := reg.Register(tools.Tool{
			Group:      tools.GroupNav,
			ReadOnly:   true,
			ThirdParty: true,
			Schema: llm.ToolSchema{
				Name:        toolReviewDevmapImpact,
				Description: "Inspect DevMap call-graph blast impact since a commit SHA (read-only).",
				InputSchema: []byte(jsontext.Value(`{
					"type": "object",
					"properties": {
						"since": {"type": "string", "description": "40-hex base commit SHA"},
						"depth": {"type": "integer", "description": "Call-graph traversal depth (1-3, default 2)"}
					},
					"required": ["since"],
					"additionalProperties": false
				}`)),
			},
			Handler: func(ctx context.Context, call tools.Call) tools.Result {
				var args struct {
					Since string `json:"since"`
					Depth int    `json:"depth,omitempty"`
				}
				if err := json.Unmarshal(call.Arguments, &args); err != nil {
					return tools.Result{Text: fmt.Sprintf("invalid review_devmap_impact arguments: %v", err), IsError: true}
				}
				if !isPRReviewSHA40(args.Since) {
					return tools.Result{Text: "since must be a 40-hex commit SHA", IsError: true}
				}
				depth := args.Depth
				if depth <= 0 || depth > 3 {
					depth = 2
				}
				adv, err := devmapClient.Advanced(ctx, mapclient.AdvancedQuery{
					Kind:  mapclient.QueryBlast,
					Since: args.Since,
					Depth: depth,
				})
				if err != nil {
					return tools.Result{Text: fmt.Sprintf("devmap blast failed: %v", err), IsError: true}
				}
				filtered, filterErr := filterSecretPathsInDevmapJSON(adv.Data)
				if filterErr != nil {
					return tools.Result{Text: fmt.Sprintf("devmap blast filtering failed: %v", filterErr), IsError: true}
				}
				out := filtered
				if len(out) > maxReviewDevmapBytes {
					out = out[:maxReviewDevmapBytes] + "\n... (truncated)"
				}
				scrubbed, scrubErr := scrubReviewToolOutput(ctx, out, dcScrubber, scrubber)
				if scrubErr != nil {
					return tools.Result{Text: scrubErr.Error(), IsError: true}
				}
				return tools.Result{Text: scrubbed}
			},
		}); err != nil {
			return nil, fmt.Errorf("register %s: %w", toolReviewDevmapImpact, err)
		}
	}

	return reg, nil
}

// isPRReviewToolAllowed reports whether toolName is in the read-only review
// tool allowlist.
func isPRReviewToolAllowed(toolName string) bool {
	return prReviewAllowedReadOnlyTools[toolName]
}
