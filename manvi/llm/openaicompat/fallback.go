package openaicompat

import (
	"encoding/json"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// schemaOffers reports whether name is one of the tools the request offered.
//
// The offered schemas are the only authority on what exists to be called, and
// this is the check that makes the fallback parser safe. That parser runs on
// every assistant message that carried no structured tool_calls — which is
// every ordinary prose answer, not just a misconfigured server — and it reads
// any JSON object with a "name" key as a call. Unchecked, a fenced
// package.json in an explanation becomes an executable call whose fence is
// deleted from the answer, and a model discussing this harness's own tool
// format names a real tool with real arguments nobody asked for.
//
// This replaced a name check that validated only the *shape* of the string and
// was never called from anywhere. Shape was the wrong question: "rm_rf" is a
// well-formed name for a tool that does not exist. A name that was not offered
// is prose, and is left in the text as prose.
func schemaOffers(tools []llm.ToolSchema, name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

// FallbackFormat names how a tool call was recovered from plain text.
type FallbackFormat string

const (
	// FallbackNone means the server parsed the call itself and delivered it in
	// the tool_calls field, which is the healthy case.
	FallbackNone FallbackFormat = ""
	// FallbackHermes is <tool_call>{"name":…,"arguments":{…}}</tool_call>.
	FallbackHermes FallbackFormat = "hermes-json"
	// FallbackQwenXML is the nested-XML form Qwen3's chat template mandates:
	//
	//	<tool_call>
	//	<function=name>
	//	<parameter=key>
	//	value
	//	</parameter>
	//	</function>
	//	</tool_call>
	FallbackQwenXML FallbackFormat = "qwen-xml"
	// FallbackFencedJSON is a markdown-fenced JSON object naming a tool.
	FallbackFencedJSON FallbackFormat = "fenced-json"
)

// fallbackCandidate is one raw tool call extracted from <tool_call> markup
// before llm.SettleCall judges its completeness.
type fallbackCandidate struct {
	ID        llm.CallID
	Name      string
	Arguments string
	Closed    bool
	XML       bool
	Repaired  bool
	ParseErr  string
}

// fallbackResult is the settled output of text-fallback extraction.
type fallbackResult struct {
	text      string
	calls     []llm.ToolCallBlock
	malformed []MalformedCall
	format    FallbackFormat
	repaired  bool
}

// settleFallbackToolCalls recovers and settles tool calls a server left in the
// text. Tagged <tool_call> candidates pass through llm.SettleCall with
// FramingRequired and llm.RefuseDuplicateIDs so text fallback shares the exact
// completeness contract of structured wire calls. Markdown-fenced JSON remains
// gated on schemaOffers with zero malformed emission so prose examples never
// trigger retries.
func settleFallbackToolCalls(rawText string, tools []llm.ToolSchema, stop llm.StopReason) fallbackResult {
	if len(tools) == 0 {
		return fallbackResult{text: rawText}
	}
	trimmed := strings.TrimSpace(rawText)
	if trimmed == "" {
		return fallbackResult{text: rawText}
	}

	if cleaned, candidates := extractTaggedCalls(trimmed, tools, stop); len(candidates) > 0 {
		format := FallbackHermes
		repaired := false
		ids := make([]llm.CallID, len(candidates))
		settlements := make([]llm.CallSettlement, len(candidates))
		for i := range candidates {
			c := &candidates[i]
			if c.XML {
				format = FallbackQwenXML
			}
			if c.Repaired {
				repaired = true
			}
			if c.ID == "" {
				c.ID = llm.CallID(synthesizeCallID("fallback"))
			}
			ids[i] = c.ID
			settlements[i] = llm.SettleCall(llm.CallEvidence{
				ID:        c.ID,
				Name:      c.Name,
				Arguments: c.Arguments,
				Closed:    c.Closed,
				Framing:   llm.FramingRequired,
				Stop:      stop,
			})
		}
		llm.RefuseDuplicateIDs(ids, settlements)

		res := fallbackResult{
			text:     cleaned,
			format:   format,
			repaired: repaired,
		}
		for i, c := range candidates {
			settled := settlements[i]
			if settled.Verdict != llm.CallComplete {
				reason := settled.Reason
				if settled.Verdict == llm.CallUnusable {
					reason = "the tool call " + reason
				}
				res.malformed = append(res.malformed, MalformedCall{
					ID: c.ID, Name: c.Name, Reason: reason,
				})
				continue
			}
			res.calls = append(res.calls, llm.ToolCallBlock{
				ID:        c.ID,
				Name:      c.Name,
				Arguments: settled.Arguments,
			})
		}
		return res
	}

	if cleaned, calls := extractFencedCalls(trimmed, tools); len(calls) > 0 {
		return fallbackResult{
			text:   cleaned,
			calls:  calls,
			format: FallbackFencedJSON,
		}
	}

	return fallbackResult{text: rawText}
}

// extractFallbackToolCalls recovers tool calls a server left in the text.
//
// This path should never run. Every serving stack worth using parses tool calls
// itself and returns them in tool_calls; when this fires it means the server is
// not configured with a parser for the model it is serving, and the harness is
// compensating. That is worth saying out loud — the caller records the format —
// because a silent compensation hides a misconfigured server, and a silent
// *failure* to compensate is worse: the call surfaces as prose, the loop sees no
// tool calls, and a turn that did nothing reports success.
func extractFallbackToolCalls(rawText string, tools []llm.ToolSchema) (string, []llm.ToolCallBlock, FallbackFormat) {
	res := settleFallbackToolCalls(rawText, tools, llm.StopEndTurn)
	if len(res.calls) == 0 {
		return rawText, nil, FallbackNone
	}
	return res.text, res.calls, res.format
}

// extractTaggedCalls walks every <tool_call>…</tool_call> block, extracting
// raw call candidates in either JSON or nested-XML spelling without filtering
// by offered schemas or settling completeness. Every candidate is returned so
// llm.SettleCall decides whether it is complete, cut by output limit, or
// unusable.
func extractTaggedCalls(data string, tools []llm.ToolSchema, stop llm.StopReason) (string, []fallbackCandidate) {
	const open, close = "<tool_call>", "</tool_call>"
	if len(tools) == 0 || !strings.Contains(data, open) {
		return data, nil
	}

	var candidates []fallbackCandidate
	var clean strings.Builder
	rest := data
	for {
		start := strings.Index(rest, open)
		if start < 0 {
			clean.WriteString(rest)
			break
		}
		body := rest[start+len(open):]
		end := strings.Index(body, close)
		if end < 0 {
			trimmedBody := strings.TrimSpace(body)
			if !looksLikeTruncatedCallBody(trimmedBody) {
				// Ordinary prose mentioning <tool_call> (e.g. "a <tool_call> block").
				clean.WriteString(rest[:start])
				clean.WriteString(open)
				clean.WriteString(body)
				break
			}
			// Unterminated <tool_call>: strip the truncated markup and emit
			// unclosed candidate(s) so llm.SettleCall reports the cut.
			clean.WriteString(rest[:start])
			if strings.HasPrefix(trimmedBody, "<function=") {
				candidates = append(candidates, parseXMLCandidates(trimmedBody, tools, false)...)
			} else if strings.HasPrefix(trimmedBody, "{") {
				cand := parseTruncatedJSONCandidate(trimmedBody)
				candidates = append(candidates, cand)
			} else {
				candidates = append(candidates, fallbackCandidate{
					Arguments: trimmedBody,
					Closed:    false,
					XML:       strings.HasPrefix(trimmedBody, "<"),
					ParseErr:  "unterminated <tool_call> block",
				})
			}
			break
		}
		clean.WriteString(rest[:start])
		payload := strings.TrimSpace(body[:end])
		rest = body[end+len(close):]

		if strings.HasPrefix(payload, "<function=") {
			candidates = append(candidates, parseXMLCandidates(payload, tools, true)...)
		} else {
			cand := parseJSONCandidate(payload, stop)
			cand.Closed = true
			candidates = append(candidates, cand)
		}
	}
	if len(candidates) == 0 {
		return data, nil
	}
	return strings.TrimSpace(clean.String()), candidates
}

// looksLikeTruncatedCallBody distinguishes an unterminated <tool_call> payload
// (empty at EOF, JSON object prefix, or Qwen XML <function= prefix) from
// ordinary prose that merely mentions the <tool_call> tag.
func looksLikeTruncatedCallBody(trimmed string) bool {
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "<function") {
		return true
	}
	return strings.HasPrefix("<function=", trimmed)
}

// parseJSONCandidate extracts a raw call candidate from a closed <tool_call>
// JSON payload. Explicit JSON null in "arguments" or "parameters" normalizes
// to "{}". Repair via repairJSONLiterals / sanitizeJSONArgumentsReport is
// skipped when stop == llm.StopMaxTokens, matching structured wire settlement.
func parseJSONCandidate(payload string, stop llm.StopReason) fallbackCandidate {
	var body struct {
		Name       string          `json:"name"`
		Tool       string          `json:"tool"`
		Arguments  json.RawMessage `json:"arguments"`
		Parameters json.RawMessage `json:"parameters"`
	}
	repaired := false
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		if stop != llm.StopMaxTokens {
			repairedPayload := repairJSONLiterals(payload)
			if err2 := json.Unmarshal([]byte(repairedPayload), &body); err2 == nil {
				repaired = true
			} else {
				cand := parseTruncatedJSONCandidate(payload)
				cand.ParseErr = err.Error()
				// Ensure SettleCall sees invalid arguments even if best-effort
				// slicing happened to land on valid or empty bytes.
				if strings.TrimSpace(cand.Arguments) == "" || json.Valid([]byte(strings.TrimSpace(cand.Arguments))) {
					cand.Arguments = payload
				}
				return cand
			}
		} else {
			cand := parseTruncatedJSONCandidate(payload)
			cand.ParseErr = err.Error()
			if strings.TrimSpace(cand.Arguments) == "" || json.Valid([]byte(strings.TrimSpace(cand.Arguments))) {
				cand.Arguments = payload
			}
			return cand
		}
	}

	name := body.Name
	if name == "" {
		name = body.Tool
	}
	args := body.Arguments
	if len(args) == 0 {
		args = body.Parameters
	}
	trimmedArgs := strings.TrimSpace(string(args))
	if trimmedArgs == "" || trimmedArgs == "null" {
		return fallbackCandidate{
			Name:      name,
			Arguments: "{}",
			Repaired:  repaired,
		}
	}

	switch trimmedArgs[0] {
	case '{':
		if json.Valid([]byte(trimmedArgs)) {
			return fallbackCandidate{
				Name:      name,
				Arguments: trimmedArgs,
				Repaired:  repaired,
			}
		}
		if stop != llm.StopMaxTokens {
			sanitized, didRepair := sanitizeJSONArgumentsReport(trimmedArgs)
			if didRepair {
				repaired = true
			}
			return fallbackCandidate{
				Name:      name,
				Arguments: string(sanitized),
				Repaired:  repaired,
			}
		}
		return fallbackCandidate{
			Name:      name,
			Arguments: trimmedArgs,
			Repaired:  repaired,
		}
	case '"':
		var inner string
		if json.Unmarshal([]byte(trimmedArgs), &inner) == nil {
			innerTrimmed := strings.TrimSpace(inner)
			if innerTrimmed == "" {
				return fallbackCandidate{
					Name:      name,
					Arguments: "{}",
					Repaired:  repaired,
				}
			}
			if stop != llm.StopMaxTokens {
				sanitized, didRepair := sanitizeJSONArgumentsReport(inner)
				unwrapped := strings.TrimSpace(string(sanitized))
				if strings.HasPrefix(unwrapped, "{") && json.Valid([]byte(unwrapped)) {
					if didRepair {
						repaired = true
					}
					return fallbackCandidate{
						Name:      name,
						Arguments: unwrapped,
						Repaired:  repaired,
					}
				}
			} else if strings.HasPrefix(innerTrimmed, "{") && json.Valid([]byte(innerTrimmed)) {
				return fallbackCandidate{
					Name:      name,
					Arguments: innerTrimmed,
					Repaired:  repaired,
				}
			}
		}
	}

	// Non-object JSON (scalar, array, non-object string): pass verbatim so
	// llm.SettleCall rejects it as CallUnusable.
	return fallbackCandidate{
		Name:      name,
		Arguments: trimmedArgs,
		Repaired:  repaired,
	}
}

// parseTruncatedJSONCandidate performs best-effort extraction of tool Name and
// raw Arguments from a truncated or broken JSON <tool_call> payload so
// llm.SettleCall can report the tool name and byte count accurately.
func parseTruncatedJSONCandidate(payload string) fallbackCandidate {
	name := extractPartialJSONString(payload, "name")
	if name == "" {
		name = extractPartialJSONString(payload, "tool")
	}
	args := extractPartialJSONField(payload, "arguments")
	if args == "" {
		args = extractPartialJSONField(payload, "parameters")
	}
	return fallbackCandidate{
		Name:      name,
		Arguments: args,
		Closed:    false,
		ParseErr:  "incomplete JSON tool call",
	}
}

// extractPartialJSONString finds a complete JSON string value for key in a
// possibly truncated JSON object.
func extractPartialJSONString(payload, key string) string {
	needle := `"` + key + `"`
	idx := strings.Index(payload, needle)
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(payload[idx+len(needle):])
	if !strings.HasPrefix(rest, ":") {
		return ""
	}
	rest = strings.TrimSpace(rest[1:])
	if !strings.HasPrefix(rest, `"`) {
		return ""
	}
	dec := json.NewDecoder(strings.NewReader(rest))
	var val string
	if err := dec.Decode(&val); err != nil {
		return ""
	}
	return val
}

// extractPartialJSONField returns the raw tail after `"key":` in a possibly
// truncated JSON object.
func extractPartialJSONField(payload, key string) string {
	needle := `"` + key + `"`
	idx := strings.Index(payload, needle)
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(payload[idx+len(needle):])
	if !strings.HasPrefix(rest, ":") {
		return ""
	}
	return strings.TrimSpace(rest[1:])
}

func parseJSONCall(payload string) (string, json.RawMessage, bool) {
	var body struct {
		Name       string          `json:"name"`
		Tool       string          `json:"tool"`
		Arguments  json.RawMessage `json:"arguments"`
		Parameters json.RawMessage `json:"parameters"`
	}
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		// Models emit Python literals and trailing commas often enough that
		// refusing them means dropping real calls. Repair, then insist the
		// result is valid JSON — a payload that still will not parse is not a
		// call, and inventing one from it would be worse than reporting none.
		if err := json.Unmarshal([]byte(repairJSONLiterals(payload)), &body); err != nil {
			return "", nil, false
		}
	}
	name := body.Name
	if name == "" {
		name = body.Tool
	}
	if name == "" {
		return "", nil, false
	}
	args := body.Arguments
	if len(args) == 0 {
		args = body.Parameters
	}
	if len(args) == 0 || strings.TrimSpace(string(args)) == "null" {
		return name, json.RawMessage("{}"), true
	}
	object, ok := argumentsAsObject(sanitizeJSONArguments(string(args)))
	if !ok {
		return "", nil, false
	}
	return name, object, true
}

// argumentsAsObject insists that a recovered call's arguments are a JSON
// object, which is the only shape a tool can be invoked with.
//
// The value used to be passed through verbatim, so a model writing
// {"name":"read_file","arguments":"not an object"} produced a tool call whose
// Arguments was a JSON *string*. Nothing here objected; the failure surfaced
// far away, in whichever consumer unmarshalled a ToolCallBlock into a map,
// with nothing left pointing back at the response that caused it. A call that
// cannot be invoked is not a call, and saying so here leaves the model's text
// intact as prose instead.
//
// The one non-object spelling that is still a call is a JSON-encoded object
// *string*: OpenAI's own wire spells tool arguments that way, and models copy
// what they were trained on. That is unwrapped once — once, not repeatedly, so
// a doubly-encoded payload is refused rather than chased.
func argumentsAsObject(args json.RawMessage) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(string(args))
	if trimmed == "" {
		return nil, false
	}
	switch trimmed[0] {
	case '{':
		if json.Valid([]byte(trimmed)) {
			return json.RawMessage(trimmed), true
		}
	case '"':
		var inner string
		if json.Unmarshal([]byte(trimmed), &inner) != nil {
			return nil, false
		}
		unwrapped := strings.TrimSpace(string(sanitizeJSONArguments(inner)))
		if strings.HasPrefix(unwrapped, "{") && json.Valid([]byte(unwrapped)) {
			return json.RawMessage(unwrapped), true
		}
	}
	return nil, false
}

// parseXMLCandidates reads every <function=…>…</function> block in a Qwen3
// nested-XML <tool_call> payload and emits a fallbackCandidate for each one.
// Incomplete or malformed function blocks are emitted with Closed: false and
// raw non-JSON Arguments so llm.SettleCall reports them as CutByLimit or
// Unusable rather than silently dropping them.
func parseXMLCandidates(payload string, tools []llm.ToolSchema, outerClosed bool) []fallbackCandidate {
	const fOpen, fClose = "<function=", "</function>"

	var candidates []fallbackCandidate
	rest := payload
	for {
		start := strings.Index(rest, fOpen)
		if start < 0 {
			break
		}
		rest = rest[start+len(fOpen):]
		nameEnd := strings.Index(rest, ">")
		if nameEnd < 0 {
			candidates = append(candidates, fallbackCandidate{
				Name:      strings.TrimSpace(rest),
				Arguments: rest,
				Closed:    false,
				XML:       true,
				ParseErr:  "unterminated <function= tag",
			})
			break
		}
		name := strings.TrimSpace(strings.TrimSuffix(rest[:nameEnd], "/"))
		rest = rest[nameEnd+1:]

		body := rest
		if closeAt := strings.Index(rest, fClose); closeAt >= 0 {
			body, rest = rest[:closeAt], rest[closeAt+len(fClose):]
		} else {
			rest = ""
		}
		if strings.Contains(body, fOpen) {
			candidates = append(candidates, fallbackCandidate{
				Name:      name,
				Arguments: body,
				Closed:    false,
				XML:       true,
				ParseErr:  "nested <function=> inside unclosed function block",
			})
			break
		}

		args, complete := xmlParameters(body, paramTypes(tools, name))
		if !complete {
			candidates = append(candidates, fallbackCandidate{
				Name:      name,
				Arguments: body,
				Closed:    false,
				XML:       true,
				ParseErr:  "unterminated XML parameter",
			})
			continue
		}
		candidates = append(candidates, fallbackCandidate{
			Name:      name,
			Arguments: string(args),
			Closed:    outerClosed,
			XML:       true,
		})
	}
	return candidates
}

// xmlParameters reads the <parameter=key>value</parameter> pairs of one
// function block.
//
// Finding where a value *ends* is the whole difficulty. The grammar has no
// escaping, so a value is free to contain the literal "</parameter>" — and it
// routinely does, because the values are file contents and this harness's own
// fixtures are full of tool-call markup. Taking the first "</parameter>", as
// this used to, truncated such a value silently: write_file received "prefix "
// where the model wrote "prefix </parameter> suffix", and the short file was
// written to disk with no error raised anywhere.
//
// The value therefore ends at the *last* "</parameter>" before the next
// "<parameter=" (or before the end of the block, for the final parameter).
// That is exact for both shapes that matter: successive parameters still close
// at their own tag, and an embedded closing tag stays inside the value it
// belongs to. It is still a heuristic — a value containing a literal
// "<parameter=" cuts short — but that spelling has no plausible source, where
// XML content does.
//
// The second return reports that every parameter it opened was also closed. A
// parameter left open is a response truncated mid-value, and the caller refuses
// the whole call rather than dispatching a tool with the arguments that
// happened to arrive first.
func xmlParameters(body string, types map[string]string) (json.RawMessage, bool) {
	const pOpen, pClose = "<parameter=", "</parameter>"

	args := map[string]json.RawMessage{}
	rest := body
	for {
		start := strings.Index(rest, pOpen)
		if start < 0 {
			break
		}
		rest = rest[start+len(pOpen):]
		keyEnd := strings.Index(rest, ">")
		if keyEnd < 0 {
			return nil, false
		}
		key := strings.TrimSpace(rest[:keyEnd])
		rest = rest[keyEnd+1:]

		region := rest
		if next := strings.Index(rest, pOpen); next >= 0 {
			region = rest[:next]
		}
		end := strings.LastIndex(region, pClose)
		if end < 0 {
			return nil, false
		}
		// The template puts the value on its own lines; the surrounding
		// newlines are framing, not content.
		value := strings.Trim(rest[:end], "\n")
		rest = rest[end+len(pClose):]
		if key == "" {
			continue
		}
		args[key] = typedParam(value, types[key])
	}

	encoded, err := json.Marshal(args)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

// paramTypes maps a tool's parameter names to their declared JSON Schema type.
//
// The declared schema is the only authority on what a value means. Guessing
// from the text cannot work: "0755" is a file mode, "1.10" is a version, and
// "null" is a plausible filename, yet each reads as a number or a literal. The
// nested-XML form the template prescribes carries no types at all, so without
// the schema every one of those is a coin flip that produces a wrong value
// which looks like a right one.
func paramTypes(tools []llm.ToolSchema, toolName string) map[string]string {
	for _, t := range tools {
		if t.Name != toolName {
			continue
		}
		var schema struct {
			Properties map[string]struct {
				Type any `json:"type"`
			} `json:"properties"`
		}
		if json.Unmarshal(t.InputSchema, &schema) != nil {
			return nil
		}
		out := make(map[string]string, len(schema.Properties))
		for name, prop := range schema.Properties {
			switch v := prop.Type.(type) {
			case string:
				out[name] = v
			case []any:
				// A union such as ["string","null"]: take the first concrete
				// type, which is what a caller would most likely mean.
				for _, entry := range v {
					if str, ok := entry.(string); ok && str != "null" {
						out[name] = str
						break
					}
				}
			}
		}
		return out
	}
	return nil
}

// typedParam encodes one XML parameter value according to its declared type.
//
// An undeclared parameter stays a string. That is the conservative answer: a
// string reaching a schema that wanted a number is a validation error the model
// is told about and can correct, whereas a number reaching a schema that wanted
// a string is accepted and silently wrong.
func typedParam(value, declared string) json.RawMessage {
	trimmed := strings.TrimSpace(value)
	asString := func() json.RawMessage {
		encoded, err := json.Marshal(value)
		if err != nil {
			return json.RawMessage(`""`)
		}
		return encoded
	}

	switch declared {
	case "number", "integer":
		if trimmed == "" {
			return asString()
		}
		var n json.Number
		if json.Unmarshal([]byte(trimmed), &n) == nil {
			return json.RawMessage(trimmed)
		}
		return asString()
	case "boolean":
		switch strings.ToLower(trimmed) {
		case "true":
			return json.RawMessage("true")
		case "false":
			return json.RawMessage("false")
		}
		return asString()
	case "object", "array":
		// json.Valid is not the question. It is true of every scalar, so a
		// parameter declared "object" whose text was "123" came back as the
		// number 123, and one declared "array" whose text was "true" came back
		// as the boolean true — schema-driven coercion emitting precisely the
		// kind the schema said it was not. The opening byte is what separates a
		// container from a scalar, and it has to agree with the declaration
		// before the text is passed through as JSON.
		open := byte('{')
		if declared == "array" {
			open = '['
		}
		if trimmed != "" && trimmed[0] == open && json.Valid([]byte(trimmed)) {
			return json.RawMessage(trimmed)
		}
		return asString()
	default:
		return asString()
	}
}

// extractFencedCalls reads a markdown-fenced JSON object that names a tool.
//
// Each fence is considered on its own, and only a fence naming an offered tool
// becomes a call. An earlier version required a "devcouncil_" prefix here while
// accepting anything in the tagged path, so the same call was recovered or
// dropped depending on how the model happened to wrap it; the offered set is
// now the single authority for both spellings.
//
// A fence is also only a call when nothing follows it. A model that calls a
// tool through the text channel ends its turn with the call; a model that
// explains the shape of a call goes on to explain it, and the fence it showed is
// an example. Both are the same bytes, so position is the only evidence there
// is, and the rule fails closed: a fence followed by prose, or by a fence that
// is not itself a call, makes the whole message prose and recovers nothing. The
// <tag> form, which no explanation produces by accident, has no such rule.
func extractFencedCalls(data string, tools []llm.ToolSchema) (string, []llm.ToolCallBlock) {
	var calls []llm.ToolCallBlock
	var clean strings.Builder
	rest := data
	// proseAfterCall is set once anything other than another recovered call
	// follows a recovered call.
	proseAfterCall := false
	for {
		start := strings.Index(rest, "```")
		if start < 0 {
			if len(calls) > 0 && strings.TrimSpace(rest) != "" {
				proseAfterCall = true
			}
			clean.WriteString(rest)
			break
		}
		body := rest[start+3:]
		end := strings.Index(body, "```")
		if end < 0 {
			if len(calls) > 0 {
				proseAfterCall = true
			}
			clean.WriteString(rest)
			break
		}
		inner := strings.TrimSpace(body[:end])
		after := body[end+3:]
		inner = strings.TrimPrefix(inner, "json")
		inner = strings.TrimSpace(inner)

		if len(calls) > 0 && strings.TrimSpace(rest[:start]) != "" {
			proseAfterCall = true
		}
		if name, args, ok := parseJSONCall(inner); ok && schemaOffers(tools, name) {
			clean.WriteString(rest[:start])
			calls = append(calls, llm.ToolCallBlock{
				ID:        llm.CallID(synthesizeCallID("fallback")),
				Name:      name,
				Arguments: args,
			})
		} else {
			if len(calls) > 0 {
				proseAfterCall = true
			}
			clean.WriteString(rest[:start+3+end+3])
		}
		rest = after
	}
	if len(calls) == 0 || proseAfterCall {
		return data, nil
	}
	return strings.TrimSpace(clean.String()), calls
}
