// Package redact provides a fail-closed llm.Provider decorator that scrubs
// outbound prompts before they reach budget reservation or provider wire
// serialization.
//
// Security invariants:
//   - Every outbound llm.Request is deep-cloned before redaction so caller
//     slices and messages are never mutated.
//   - Both Manvi's credentials.Scrubber (known process credentials) and
//     DevCouncil's dc/redact.Scrubber (dcredact binary when configured +
//     pure-Go fallback) run on req.System, every llm.TextBlock,
//     llm.ToolCallBlock, llm.ReasoningBlock, and llm.ToolResultBlock
//     (recursively).
//   - Fail closed: if credentials.Scrubber returns credentials.Withheld or
//     DevCouncil's scrubber returns an error, Stream aborts before calling
//     Inner.Stream.
//   - Error strings returned by this package never echo prompt text, diff
//     fragments, subprocess stderr, or raw secret values.
package redact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

var (
	// ErrCredentialScrubberUnarmed is returned when Manvi's credentials.Scrubber
	// reports credentials.Withheld and refuses egress.
	ErrCredentialScrubberUnarmed = errors.New("redact: credential scrubber is unarmed; refusing egress")

	// ErrRedactionFailed is returned when DevCouncil egress redaction fails.
	// It intentionally omits prompt text, diff fragments, and subprocess output.
	ErrRedactionFailed = errors.New("redact: egress redaction failed")

	// ErrTextTooLarge is wrapped with ErrRedactionFailed when one string is
	// over what dcredact accepts, so a caller can say that and not guess.
	ErrTextTooLarge = errors.New("redact: text is over dcredact's size limit")

	// errInvalidJSON signals scrubToolCallArguments to fall back to raw byte
	// scrubbing when JSON decoding fails or exceeds nesting limits.
	errInvalidJSON = errors.New("redact: invalid json")
)

// CredentialCleaner removes known credential values from text and returns a
// string prefixed with credentials.Withheld when unarmed. *credentials.Scrubber
// implements this interface.
type CredentialCleaner interface {
	Clean(text string) string
}

// Provider wraps an inner llm.Provider and enforces fail-closed egress
// redaction on every Stream call.
//
// Place Provider outside budget.Provider so any redaction failure aborts before
// a budget reservation is created or retained.
type Provider struct {
	// Inner is the wrapped provider (typically *budget.Provider).
	Inner llm.Provider

	// DCRedact runs DevCouncil's egress scrubber (optional dcredact subprocess +
	// pure-Go fallback). When nil, a default &dcredact.Scrubber{} is used so
	// pattern-based fail-closed scrubbing still runs.
	DCRedact *dcredact.Scrubber

	// Credentials optionally scrubs known process credentials from outbound text
	// (typically *credentials.Scrubber). If non-nil and unarmed (returns
	// credentials.Withheld), Stream fails closed.
	Credentials CredentialCleaner

	// RearmCredentials is an optional callback invoked once per Stream call
	// before scrubbing so callers can re-arm Credentials with newly discovered
	// process secrets.
	RearmCredentials func()
}

type scrubResult struct {
	modified                bool
	signedReasoningModified bool
}

var (
	_ llm.Provider                   = (*Provider)(nil)
	_ llm.ReasoningReplayer          = (*Provider)(nil)
	_ llm.HostedFramer               = (*Provider)(nil)
	_ llm.TextOnlyToolHistory        = (*Provider)(nil)
	_ llm.RequestTextOnlyToolHistory = (*Provider)(nil)
	_ llm.RuntimeContextProber       = (*Provider)(nil)
	_ llm.ContextCapabilityProvider  = (*Provider)(nil)
	_ budget.MaxTokensReporter       = (*Provider)(nil)
	_ budget.SearchBounder           = (*Provider)(nil)
	_ budget.UnbilledRejector        = (*Provider)(nil)
	_ budget.Pricer                  = (*Provider)(nil)
	_ budget.CostReporter            = (*Provider)(nil)
	_ transport.AttemptGatedProvider = (*Provider)(nil)
)

// Name delegates to the inner provider.
func (p *Provider) Name() string {
	if p == nil || p.Inner == nil {
		return ""
	}
	return p.Inner.Name()
}

// Capability delegates to the inner provider.
func (p *Provider) Capability(model string) (llm.Capability, bool) {
	if p == nil || p.Inner == nil {
		return llm.Capability{}, false
	}
	return p.Inner.Capability(model)
}

// CapabilityContext delegates to the inner provider, honouring ctx when supported.
func (p *Provider) CapabilityContext(ctx context.Context, model string) (llm.Capability, bool) {
	if p == nil || p.Inner == nil {
		return llm.Capability{}, false
	}
	return llm.CapabilityFor(ctx, p.Inner, model)
}

// ReplayableOn forwards llm.ReasoningReplayer to the inner provider.
func (p *Provider) ReplayableOn(fromModel, toModel string) bool {
	if p != nil {
		if r, ok := p.Inner.(llm.ReasoningReplayer); ok {
			return r.ReplayableOn(fromModel, toModel)
		}
	}
	return fromModel == toModel
}

// HostedFrame forwards llm.HostedFramer to the inner provider.
func (p *Provider) HostedFrame(req llm.Request) string {
	if p == nil {
		return ""
	}
	return llm.HostedFrameOf(p.Inner, req)
}

// RequiresTextOnlyToolHistory forwards llm.TextOnlyToolHistory to the inner
// provider, so wrapping a completion-only local adapter for egress scrubbing
// never changes how PrepareHistoryFor lowers tool calls and results.
func (p *Provider) RequiresTextOnlyToolHistory(ctx context.Context, model string) bool {
	if p == nil {
		return false
	}
	return llm.RequiresTextOnlyToolHistory(ctx, p.Inner, model)
}

// RequiresTextOnlyToolHistoryForRequest forwards llm.RequestTextOnlyToolHistory
// to the inner provider so egress scrubbing never changes request-scoped
// history lowering.
func (p *Provider) RequiresTextOnlyToolHistoryForRequest(ctx context.Context, req llm.Request) bool {
	if p == nil {
		return false
	}
	return llm.RequiresTextOnlyToolHistoryForRequest(ctx, p.Inner, req)
}

// ProbeRuntimeContext forwards llm.RuntimeContextProber to the inner provider.
func (p *Provider) ProbeRuntimeContext(ctx context.Context, model string) (int, bool) {
	if p == nil || p.Inner == nil {
		return 0, false
	}
	if prober, ok := p.Inner.(llm.RuntimeContextProber); ok {
		return prober.ProbeRuntimeContext(ctx, model)
	}
	return 0, false
}

// AppliedMaxTokens forwards budget.MaxTokensReporter to the inner provider.
func (p *Provider) AppliedMaxTokens(req llm.Request) int {
	if p == nil || p.Inner == nil {
		return 0
	}
	if r, ok := p.Inner.(budget.MaxTokensReporter); ok {
		return r.AppliedMaxTokens(req)
	}
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	if cap, ok := p.Inner.Capability(req.Model); ok {
		return cap.MaxOutputTokens
	}
	return 0
}

// MaxSearches forwards budget.SearchBounder to the inner provider.
func (p *Provider) MaxSearches(req llm.Request) int {
	if p != nil {
		if b, ok := p.Inner.(budget.SearchBounder); ok {
			return b.MaxSearches(req)
		}
	}
	return 0
}

// RejectionUnbilled forwards budget.UnbilledRejector to the inner provider.
func (p *Provider) RejectionUnbilled(status int) bool {
	if p != nil {
		if r, ok := p.Inner.(budget.UnbilledRejector); ok {
			return r.RejectionUnbilled(status)
		}
	}
	return false
}

// PriceOf forwards budget.Pricer to the inner provider.
func (p *Provider) PriceOf(model string) (budget.Prices, bool) {
	if p != nil {
		if pr, ok := p.Inner.(budget.Pricer); ok {
			return pr.PriceOf(model)
		}
	}
	return budget.Prices{}, false
}

// SettledCost forwards budget.CostReporter to the inner provider.
func (p *Provider) SettledCost(model string, u llm.Usage) (int64, bool) {
	if p != nil {
		if cr, ok := p.Inner.(budget.CostReporter); ok {
			return cr.SettledCost(model, u)
		}
	}
	return 0, false
}

// AttemptGateSupported forwards transport.AttemptGatedProvider to the inner provider.
func (p *Provider) AttemptGateSupported() bool {
	if p != nil {
		if g, ok := p.Inner.(transport.AttemptGatedProvider); ok {
			return g.AttemptGateSupported()
		}
	}
	return false
}

// Stream deep-clones req, scrubs req.System, every llm.TextBlock,
// llm.ToolCallBlock, llm.ReasoningBlock, and llm.ToolResultBlock fail-closed,
// and only then delegates to Inner.Stream.
func (p *Provider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if ctx == nil {
		return nil, errors.New("redact: context required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p == nil || p.Inner == nil {
		return nil, errors.New("redact: inner provider required")
	}

	if p.RearmCredentials != nil {
		p.RearmCredentials()
	}

	cloned, err := cloneRequest(req)
	if err != nil {
		return nil, errors.New("redact: unable to clone request")
	}

	dcScrubber := p.DCRedact
	if dcScrubber == nil {
		dcScrubber = &dcredact.Scrubber{}
	}

	scrubbedAny := false
	scrub := func(text string) (string, error) {
		scrubbedAny = true
		return p.scrubText(ctx, dcScrubber, text)
	}

	if cloned.System != "" {
		cleaned, err := scrub(cloned.System)
		if err != nil {
			return nil, err
		}
		cloned.System = cleaned
	}

	for i := range cloned.Messages {
		res, err := scrubBlocks(cloned.Messages[i].Content, scrub)
		if err != nil {
			return nil, err
		}
		if res.signedReasoningModified {
			cloned.Messages[i], _ = llm.DropSignedReasoning(cloned.Messages[i])
		}
		if res.modified && cloned.Messages[i].Role == llm.RoleAssistant && cloned.Messages[i].Provenance != nil {
			cloned.Messages[i].Provenance.ReplayState = nil
		}
	}

	// Even if the request carried no text payloads, probe the scrubbers once so
	// an unarmed credential scrubber or misconfigured dcredact binary still fails
	// closed before any network call or budget reservation.
	if !scrubbedAny {
		if _, err := p.scrubText(ctx, dcScrubber, ""); err != nil {
			return nil, err
		}
	}

	return p.Inner.Stream(ctx, cloned)
}

// ScrubText returns text as Stream would send it: through the same
// credential cleaner and DevCouncil scrubber, failing closed the same way. A
// caller that must match what the model quotes back against what it was sent
// uses this, rather than a second redaction that could disagree.
func (p *Provider) ScrubText(ctx context.Context, text string) (string, error) {
	if ctx == nil {
		return "", errors.New("redact: context required")
	}
	if p == nil {
		return "", errors.New("redact: provider required")
	}
	dcScrubber := p.DCRedact
	if dcScrubber == nil {
		dcScrubber = &dcredact.Scrubber{}
	}
	return p.scrubText(ctx, dcScrubber, text)
}

// ScrubToolOutput scrubs a tool result string through creds (operator
// credentials) first and then through dcScrubber plus Manvi's supplemental
// secret-assignment patterns so repository secrets are redacted before reaching
// session logs or model context. It fails closed to credentials.Withheld if
// creds is unarmed or dcScrubber returns an error, never echoing raw secret
// values.
func ScrubToolOutput(ctx context.Context, text string, creds CredentialCleaner, dcScrubber *dcredact.Scrubber) string {
	if ctx == nil {
		ctx = context.Background()
	}
	if dcScrubber == nil {
		dcScrubber = &dcredact.Scrubber{}
	}
	p := &Provider{
		DCRedact:    dcScrubber,
		Credentials: creds,
	}
	cleaned, err := p.scrubText(ctx, dcScrubber, text)
	if err != nil {
		return credentials.Withheld
	}
	return cleaned
}

var (
	// Supplemental contextual secret-assignment patterns for common *_secret
	// environment variables (such as API_SECRET=... in .env files) that
	// DevCouncil's pure-Go fallback list omits when the dcredact binary is
	// absent. Each is compiled on first use, not at every start of manvi.
	supplementalSecretQuotedRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)((?:^|[^A-Za-z0-9_])["']?(?:[A-Za-z0-9_.-]*[_-])?(?:api_secret|app_secret|auth_secret|webhook_secret|signing_secret|session_secret|jwt_secret|token_secret|shared_secret|cookie_secret|db_secret)["']?\s*[:=]\s*["'])([^"'\r\n\\]+)(["'])`)
	})
	supplementalSecretUnquotedRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)((?:^|[^A-Za-z0-9_])(?:[A-Za-z0-9_.-]*[_-])?(?:api_secret|app_secret|auth_secret|webhook_secret|signing_secret|session_secret|jwt_secret|token_secret|shared_secret|cookie_secret|db_secret)\s*[:=]\s*)([^\s"'` + "`" + `\\;,)\r\n}]+)`)
	})
)

func isInertSecretAssignmentValue(val string) bool {
	v := strings.TrimSpace(val)
	if v == "" || strings.HasPrefix(v, "[REDACTED") || strings.HasPrefix(v, "$") || strings.HasPrefix(v, "${") {
		return true
	}
	switch strings.ToLower(v) {
	case "true", "false", "null", "none", "nil", "0", "1", "redacted", "changeme", "example", "placeholder":
		return true
	}
	return false
}

func scrubSupplementalSecrets(text string) string {
	out := replaceSubmatchGroup(text, supplementalSecretQuotedRe(), 2, "[REDACTED:credential]")
	out = replaceSubmatchGroup(out, supplementalSecretUnquotedRe(), 2, "[REDACTED:credential]")
	return out
}

func replaceSubmatchGroup(text string, re *regexp.Regexp, valueGroup int, marker string) string {
	matches := re.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text
	}
	var b strings.Builder
	last := 0
	changed := false
	for _, idx := range matches {
		start, end := idx[2*valueGroup], idx[2*valueGroup+1]
		if start < 0 || end < 0 || start < last {
			continue
		}
		if isInertSecretAssignmentValue(text[start:end]) {
			continue
		}
		if !changed {
			b.Grow(len(text))
			changed = true
		}
		b.WriteString(text[last:start])
		b.WriteString(marker)
		last = end
	}
	if !changed {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

func (p *Provider) scrubText(ctx context.Context, dcScrubber *dcredact.Scrubber, text string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	current := text
	if p.Credentials != nil {
		cleaned := p.Credentials.Clean(current)
		if strings.HasPrefix(cleaned, credentials.Withheld) {
			return "", ErrCredentialScrubberUnarmed
		}
		current = cleaned
	}
	if dcScrubber.Client != nil && len(current) > dcredact.MaxTextBytes {
		return "", fmt.Errorf("%w: %w", ErrRedactionFailed, ErrTextTooLarge)
	}
	scrubbed, err := dcScrubber.Scrub(ctx, current)
	if err == nil {
		scrubbed = scrubSupplementalSecrets(scrubbed)
		scrubbed, err = p.scrubEncoded(ctx, dcScrubber, scrubbed)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", fmt.Errorf("%w: %w", ErrRedactionFailed, ctx.Err())
		}
		if errors.Is(err, dcredact.ErrNoBinary) {
			return "", fmt.Errorf("%w: %w", ErrRedactionFailed, dcredact.ErrNoBinary)
		}
		// Never wrap raw subprocess stderr or echo prompt text in returned errors.
		return "", ErrRedactionFailed
	}
	return scrubbed, nil
}

// jsonEscapes are the escapes a JSON encoder writes.
var jsonEscapes = []struct {
	escape string
	plain  byte
}{
	{`\"`, '"'}, {`\n`, '\n'}, {`\r`, '\r'}, {`\t`, '\t'}, {`\/`, '/'},
	{`\u0026`, '&'}, {`\u003c`, '<'}, {`\u003e`, '>'},
}

// unescapeJSON is text with those escapes undone, and where in text each byte
// of the result came from; the last entry is len(text). An escaped backslash is
// kept as it is, so that what follows it is not read as an escape.
func unescapeJSON(text string) (string, []int) {
	plain := make([]byte, 0, len(text))
	from := make([]int, 0, len(text)+1)
next:
	for i := 0; i < len(text); {
		if text[i] == '\\' {
			if i+1 < len(text) && text[i+1] == '\\' {
				plain, from = append(plain, '\\', '\\'), append(from, i, i+1)
				i += 2
				continue
			}
			for _, e := range jsonEscapes {
				if strings.HasPrefix(text[i:], e.escape) {
					plain, from = append(plain, e.plain), append(from, i)
					i += len(e.escape)
					continue next
				}
			}
		}
		plain, from = append(plain, text[i]), append(from, i)
		i++
	}
	return string(plain), append(from, len(text))
}

// scrubEncoded also scrubs text with its JSON escapes undone, since it may hold
// JSON, a tool result among them. The text is returned as given unless that
// removes something, and then only those places change where they can be found
// again.
func (p *Provider) scrubEncoded(ctx context.Context, dcScrubber *dcredact.Scrubber, text string) (string, error) {
	plain, from := unescapeJSON(text)
	if plain == text {
		return text, nil
	}
	current := plain
	if p.Credentials != nil {
		current = p.Credentials.Clean(current)
		if strings.HasPrefix(current, credentials.Withheld) {
			return "", ErrCredentialScrubberUnarmed
		}
	}
	again, err := dcScrubber.Scrub(ctx, current)
	if err != nil {
		return text, err
	}
	again = scrubSupplementalSecrets(again)
	if again == plain {
		return text, nil
	}
	return inPlace(text, plain, again, from), nil
}

// inPlace puts into text the places where redacted differs from plain, its
// unescaped form, so that the rest keeps its escapes and its lines. When the
// result would not read back as redacted, redacted is returned whole.
func inPlace(text, plain, redacted string, from []int) string {
	before, after := strings.SplitAfter(plain, "\n"), strings.SplitAfter(redacted, "\n")
	var out strings.Builder
	copied, at := 0, 0
	for i, j := 0, 0; i < len(before) || j < len(after); {
		if i < len(before) && j < len(after) && before[i] == after[j] {
			at += len(before[i])
			i, j = i+1, j+1
			continue
		}
		// One match may span lines, so the two need not stay in step.
		di, dj := nextShared(before[i:], after[j:])
		was, now := strings.Join(before[i:i+di], ""), strings.Join(after[j:j+dj], "")
		head, tail := 0, 0
		for head < min(len(was), len(now)) && was[head] == now[head] {
			head++
		}
		for tail < min(len(was), len(now))-head && was[len(was)-1-tail] == now[len(now)-1-tail] {
			tail++
		}
		out.WriteString(text[copied:from[at+head]])
		out.WriteString(now[head : len(now)-tail])
		copied = from[at+len(was)-tail]
		at += len(was)
		i, j = i+di, j+dj
	}
	out.WriteString(text[copied:])
	if back, _ := unescapeJSON(out.String()); back != redacted {
		return redacted
	}
	return out.String()
}

// maxLinesApart bounds how far nextShared looks, above the length of a key.
const maxLinesApart = 2048

// nextShared is how many lines of before and of after to pass to reach a place
// where both hold the same two lines, or all of them when there is none near.
func nextShared(before, after []string) (int, int) {
	for far := 1; far <= maxLinesApart; far++ {
		for i := max(0, far-len(after)+1); i <= min(far, len(before)-1); i++ {
			j := far - i
			if before[i] == after[j] && (i+1 == len(before) || j+1 == len(after) || before[i+1] == after[j+1]) {
				return i, j
			}
		}
	}
	return len(before), len(after)
}

func scrubBlocks(blocks []llm.ContentBlock, scrub func(string) (string, error)) (scrubResult, error) {
	var res scrubResult
	for i, block := range blocks {
		switch b := block.(type) {
		case llm.TextBlock:
			cleaned, err := scrub(b.Text)
			if err != nil {
				return scrubResult{}, err
			}
			if cleaned != b.Text {
				b.Text = cleaned
				blocks[i] = b
				res.modified = true
			}
		case llm.ToolCallBlock:
			if len(bytes.TrimSpace(b.Arguments)) == 0 {
				continue
			}
			cleaned, changed, err := scrubToolCallArguments(b.Arguments, scrub)
			if err != nil {
				return scrubResult{}, err
			}
			if changed {
				b.Arguments = cleaned
				blocks[i] = b
				res.modified = true
			}
		case llm.ReasoningBlock:
			if b.Text == "" {
				continue
			}
			cleaned, err := scrub(b.Text)
			if err != nil {
				return scrubResult{}, err
			}
			if cleaned != b.Text {
				b.Text = cleaned
				blocks[i] = b
				res.modified = true
				if b.Signature != "" && !b.Redacted {
					res.signedReasoningModified = true
				}
			}
		case llm.ToolResultBlock:
			nested, err := scrubBlocks(b.Content, scrub)
			if err != nil {
				return scrubResult{}, err
			}
			if nested.modified {
				blocks[i] = b
				res.modified = true
			}
			if nested.signedReasoningModified {
				res.signedReasoningModified = true
			}
		}
	}
	return res, nil
}

func scrubToolCallArguments(raw json.RawMessage, scrub func(string) (string, error)) (json.RawMessage, bool, error) {
	cleaned, changed, err := scrubJSONValue(raw, scrub, 0)
	if err == nil {
		return cleaned, changed, nil
	}
	if !errors.Is(err, errInvalidJSON) {
		return nil, false, err
	}
	// Fall back to scrubbing raw bytes when JSON decoding fails so malformed
	// payloads cannot leak secrets.
	rawStr := string(raw)
	scrubbed, scrubErr := scrub(rawStr)
	if scrubErr != nil {
		return nil, false, scrubErr
	}
	if scrubbed == rawStr {
		return raw, false, nil
	}
	return json.RawMessage(scrubbed), true, nil
}

func scrubJSONValue(raw json.RawMessage, scrub func(string) (string, error), depth int) (json.RawMessage, bool, error) {
	const maxJSONScrubDepth = 128
	if depth > maxJSONScrubDepth {
		return nil, false, errInvalidJSON
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false, errInvalidJSON
	}
	switch trimmed[0] {
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, false, errInvalidJSON
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		slices.Sort(keys)

		type keyMove struct {
			oldKey, newKey string
			value          json.RawMessage
		}
		var moves []keyMove
		changed := false
		for _, k := range keys {
			valOut, valChanged, err := scrubJSONValue(obj[k], scrub, depth+1)
			if err != nil {
				return nil, false, err
			}
			if valChanged {
				obj[k] = valOut
				changed = true
			}
			newKey, err := scrub(k)
			if err != nil {
				return nil, false, err
			}
			if newKey != k {
				moves = append(moves, keyMove{oldKey: k, newKey: newKey})
				changed = true
			}
		}
		if !changed {
			return raw, false, nil
		}
		if len(moves) > 0 {
			for i := range moves {
				moves[i].value = obj[moves[i].oldKey]
				delete(obj, moves[i].oldKey)
			}
			next := make(map[string]int)
			for _, m := range moves {
				candidate := m.newKey
				if _, taken := obj[candidate]; taken {
					n := max(next[m.newKey], 2)
					for {
						candidate = fmt.Sprintf("%s#%d", m.newKey, n)
						n++
						if _, taken := obj[candidate]; !taken {
							break
						}
					}
					next[m.newKey] = n
				}
				obj[candidate] = m.value
			}
		}
		out, err := json.Marshal(obj)
		if err != nil {
			return nil, false, ErrRedactionFailed
		}
		return out, true, nil
	case '[':
		var values []json.RawMessage
		if err := json.Unmarshal(trimmed, &values); err != nil {
			return nil, false, errInvalidJSON
		}
		changed := false
		for i, v := range values {
			out, elemChanged, err := scrubJSONValue(v, scrub, depth+1)
			if err != nil {
				return nil, false, err
			}
			if elemChanged {
				values[i] = out
				changed = true
			}
		}
		if !changed {
			return raw, false, nil
		}
		out, err := json.Marshal(values)
		if err != nil {
			return nil, false, ErrRedactionFailed
		}
		return out, true, nil
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, false, errInvalidJSON
		}
		cleaned, err := scrub(s)
		if err != nil {
			return nil, false, err
		}
		if cleaned == s {
			return raw, false, nil
		}
		out, err := json.Marshal(cleaned)
		if err != nil {
			return nil, false, ErrRedactionFailed
		}
		return out, true, nil
	default:
		if !json.Valid(trimmed) {
			return nil, false, errInvalidJSON
		}
		return raw, false, nil
	}
}

func cloneRequest(req llm.Request) (llm.Request, error) {
	cloned := req
	msgs, err := llm.CloneMessages(req.Messages)
	if err != nil {
		return llm.Request{}, err
	}
	cloned.Messages = msgs
	if req.Stop != nil {
		cloned.Stop = slices.Clone(req.Stop)
	}
	if req.Tools != nil {
		tools := make([]llm.ToolSchema, len(req.Tools))
		for i, t := range req.Tools {
			tools[i] = llm.ToolSchema{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: cloneRawJSON(t.InputSchema),
			}
		}
		cloned.Tools = tools
	}
	cloned.Temperature = cloneFloatPtr(req.Temperature)
	cloned.TopP = cloneFloatPtr(req.TopP)
	cloned.TopK = cloneIntPtr(req.TopK)
	cloned.MinP = cloneFloatPtr(req.MinP)
	cloned.RepetitionPenalty = cloneFloatPtr(req.RepetitionPenalty)
	cloned.PresencePenalty = cloneFloatPtr(req.PresencePenalty)
	cloned.FrequencyPenalty = cloneFloatPtr(req.FrequencyPenalty)
	cloned.Seed = cloneIntPtr(req.Seed)
	if req.ResponseFormat != nil {
		rf := *req.ResponseFormat
		if req.ResponseFormat.JSONSchema != nil {
			js := *req.ResponseFormat.JSONSchema
			js.Schema = cloneRawJSON(req.ResponseFormat.JSONSchema.Schema)
			rf.JSONSchema = &js
		}
		cloned.ResponseFormat = &rf
	}
	return cloned, nil
}

func cloneRawJSON(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}
