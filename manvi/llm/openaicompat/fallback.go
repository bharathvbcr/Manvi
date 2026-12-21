package openaicompat

import (
	"encoding/json"
	"fmt"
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

// extractFallbackToolCalls recovers tool calls a server left in the text.
//
// This path should never run. Every serving stack worth using parses tool calls
// itself and returns them in tool_calls; when this fires it means the server is
// not configured with a parser for the model it is serving, and the harness is
// compensating. That is worth saying out loud — the caller records the format —
// because a silent compensation hides a misconfigured server, and a silent
// *failure* to compensate is worse: the call surfaces as prose, the loop sees no
// tool calls, and a turn that did nothing reports success.
func extractFallbackToolCalls(rawText string, tools []llm.ToolSchema) (string, []llm.ToolCallBlock, []MalformedCall, FallbackFormat) {
	return extractFallbackToolCallsWithIDs(rawText, tools, nil, "")
}

// extractTaggedFallbackToolCallsWithIDs recovers only explicit <tool_call>
// blocks (Hermes JSON or Qwen XML) from rawText, skipping markdown fenced JSON.
func extractTaggedFallbackToolCallsWithIDs(rawText string, tools []llm.ToolSchema, idGen *callIDGenerator, stop llm.StopReason) (string, []llm.ToolCallBlock, []MalformedCall, FallbackFormat) {
	trimmed := strings.TrimSpace(rawText)
	if trimmed == "" {
		return rawText, nil, nil, FallbackNone
	}

	if cleaned, calls, malformed := extractTaggedCalls(trimmed, tools, idGen, stop); len(calls) > 0 || len(malformed) > 0 {
		format := FallbackNone
		var blocks []llm.ToolCallBlock
		if len(calls) > 0 {
			format = FallbackHermes
			for _, c := range calls {
				if c.xml {
					format = FallbackQwenXML
					break
				}
			}
			blocks = make([]llm.ToolCallBlock, 0, len(calls))
			for _, c := range calls {
				blocks = append(blocks, llm.ToolCallBlock{
					ID:        llm.CallID(idGen.next("fallback")),
					Name:      c.name,
					Arguments: c.args,
				})
			}
		}
		return cleaned, blocks, malformed, format
	}

	return rawText, nil, nil, FallbackNone
}

func extractFallbackToolCallsWithIDs(rawText string, tools []llm.ToolSchema, idGen *callIDGenerator, stop llm.StopReason) (string, []llm.ToolCallBlock, []MalformedCall, FallbackFormat) {
	trimmed := strings.TrimSpace(rawText)
	if trimmed == "" {
		return rawText, nil, nil, FallbackNone
	}

	if cleaned, blocks, malformed, format := extractTaggedFallbackToolCallsWithIDs(trimmed, tools, idGen, stop); len(blocks) > 0 || len(malformed) > 0 {
		return cleaned, blocks, malformed, format
	}

	if cleaned, calls, malformed := extractFencedCalls(trimmed, tools, idGen, stop); len(calls) > 0 || len(malformed) > 0 {
		format := FallbackNone
		if len(calls) > 0 {
			format = FallbackFencedJSON
		}
		return cleaned, calls, malformed, format
	}

	return rawText, nil, nil, FallbackNone
}

type parsedCall struct {
	name string
	args json.RawMessage
	xml  bool
}

// extractTaggedCalls walks every <tool_call>…</tool_call> block, accepting
// either the JSON body or the nested-XML body. Every block is walked rather
// than only the first, because a model that emits two calls in one message
// means both, and pairing the first opening tag with the last closing one — as
// the previous implementation did for fenced blocks — merges two calls into one
// malformed extraction.
//
// When tools are offered (len(tools) > 0), unterminated or unparseable
// <tool_call> blocks are reported as MalformedCall entries and stripped from
// the returned text so raw markup does not leak into prose and the agent loop
// can prompt the model to retry. When no tools are offered (chat-only mode),
// <tool_call> markup is left untouched as prose with zero calls and zero
// malformed entries.
func extractTaggedCalls(data string, tools []llm.ToolSchema, idGen *callIDGenerator, stop llm.StopReason) (string, []parsedCall, []MalformedCall) {
	const open, close = "<tool_call>", "</tool_call>"
	if !strings.Contains(data, open) {
		return data, nil, nil
	}

	var calls []parsedCall
	var malformed []MalformedCall
	var clean strings.Builder
	rest := data
	for {
		start := strings.Index(rest, open)
		if start < 0 {
			clean.WriteString(rest)
			break
		}
		clean.WriteString(rest[:start])
		body := rest[start+len(open):]
		end := findTaggedClose(body)
		if end < 0 {
			if len(tools) > 0 {
				trimmedBody := strings.TrimSpace(body)
				reason := "unterminated <tool_call> block with no body"
				if trimmedBody != "" {
					reason = fmt.Sprintf("unterminated <tool_call> block (%d bytes): %q",
						len(body), llm.TruncateForMessage(trimmedBody))
				}
				malformed = append(malformed, MalformedCall{
					ID:     llm.CallID(idGen.next("fallback")),
					Name:   llm.TruncateForMessage(extractBestEffortName(trimmedBody)),
					Reason: reason,
				})
				break
			}
			// Chat-only mode: leave prose quoting <tool_call> intact.
			clean.WriteString(open)
			clean.WriteString(body)
			break
		}
		payload := strings.TrimSpace(body[:end])
		rest = body[end+len(close):]

		parsed, failName, failReason, ok := parseCallPayload(payload, tools, stop)
		if ok {
			calls = append(calls, parsed...)
			continue
		}
		if len(tools) > 0 {
			reason := failReason
			if payload == "" {
				reason = "empty <tool_call> block"
			} else if reason != "" {
				reason = fmt.Sprintf("%s in <tool_call> block: %q", reason, llm.TruncateForMessage(payload))
			} else {
				reason = fmt.Sprintf("malformed <tool_call> block: %q", llm.TruncateForMessage(payload))
			}
			if failName == "" {
				failName = extractBestEffortName(payload)
			}
			malformed = append(malformed, MalformedCall{
				ID:     llm.CallID(idGen.next("fallback")),
				Name:   llm.TruncateForMessage(failName),
				Reason: reason,
			})
			continue
		}
		// Chat-only mode: leave unrecognised markup in the text verbatim.
		clean.WriteString(open)
		clean.WriteString(body[:end])
		clean.WriteString(close)
	}
	if len(calls) == 0 && len(malformed) == 0 {
		return data, nil, nil
	}
	return strings.TrimSpace(clean.String()), calls, malformed
}

// parseCallPayload reads one tool-call body in either supported spelling.
//
// It returns a slice because the XML spelling permits more than one
// <function=…> block inside a single <tool_call>, and a model that writes two
// means two.
//
// When len(tools) == 0 (chat-only mode), nothing is forwarded so prose quoting
// <tool_call> markup stays plain text. When len(tools) > 0, syntactically valid
// calls are returned even if the tool name is not in tools; Loop.runCall
// enforces the offered set and returns InactiveNote for registered inactive
// tools.
func parseCallPayload(payload string, tools []llm.ToolSchema, stop llm.StopReason) ([]parsedCall, string, string, bool) {
	if len(tools) == 0 {
		return nil, "", "", false
	}
	if strings.HasPrefix(payload, "<function=") {
		xml, failName, failReason, ok := parseXMLCalls(payload, tools)
		if !ok {
			return nil, failName, failReason, false
		}
		return xml, "", "", true
	}
	calls, failName, failReason, ok := parseJSONCalls(payload, stop)
	if !ok {
		return nil, failName, failReason, false
	}
	return calls, "", "", true
}

type jsonToolCallBody struct {
	Name       string          `json:"name"`
	Tool       string          `json:"tool"`
	Arguments  json.RawMessage `json:"arguments"`
	Parameters json.RawMessage `json:"parameters"`
}

func validateJSONToolCall(body jsonToolCallBody, stop llm.StopReason) (parsedCall, string, string, bool) {
	name := body.Name
	if name == "" {
		name = body.Tool
	}
	if name == "" {
		return parsedCall{}, "", "missing tool name", false
	}
	args := body.Arguments
	if len(args) == 0 || isJSONNull(args) {
		if len(body.Parameters) > 0 && !isJSONNull(body.Parameters) {
			args = body.Parameters
		} else {
			return parsedCall{name: name, args: json.RawMessage("{}")}, "", "", true
		}
	}
	rawArgs := args
	if stop != llm.StopMaxTokens {
		rawArgs = sanitizeJSONArguments(string(args))
	}
	object, ok := argumentsAsObject(rawArgs)
	if !ok {
		return parsedCall{}, name, "arguments are not a JSON object", false
	}
	return parsedCall{name: name, args: object}, "", "", true
}

// parseJSONCalls decodes either a single tool-call JSON object or a non-empty
// JSON array of tool-call objects. Non-strict inputs (single quotes, raw
// control characters, trailing commas, Python literals) are normalized once
// unless stop == llm.StopMaxTokens.
func parseJSONCalls(payload string, stop llm.StopReason) ([]parsedCall, string, string, bool) {
	candidate := strings.TrimSpace(payload)
	if candidate == "" {
		return nil, "", "malformed JSON", false
	}
	if !json.Valid([]byte(candidate)) {
		if stop == llm.StopMaxTokens {
			return nil, extractBestEffortName(payload), "malformed JSON", false
		}
		// Models emit single quotes, raw newlines, Python literals, and
		// trailing commas often enough that refusing them means dropping real
		// calls. Normalize, then insist the result is valid JSON — a payload
		// that still will not parse is not a call, and inventing one from it
		// would be worse than reporting none.
		candidate = strings.TrimSpace(repairJSONLiterals(candidate))
		if candidate == "" || !json.Valid([]byte(candidate)) {
			return nil, extractBestEffortName(payload), "malformed JSON", false
		}
	}

	if candidate[0] == '[' {
		var items []jsonToolCallBody
		if err := json.Unmarshal([]byte(candidate), &items); err != nil {
			return nil, extractBestEffortName(payload), "malformed JSON", false
		}
		if len(items) == 0 {
			return nil, "", "empty tool call array", false
		}
		calls := make([]parsedCall, 0, len(items))
		for _, item := range items {
			call, failName, failReason, ok := validateJSONToolCall(item, stop)
			if !ok {
				if failName == "" {
					failName = extractBestEffortName(payload)
				}
				return nil, failName, failReason, false
			}
			calls = append(calls, call)
		}
		return calls, "", "", true
	}

	if candidate[0] != '{' {
		return nil, extractBestEffortName(payload), "malformed JSON", false
	}

	var body jsonToolCallBody
	if err := json.Unmarshal([]byte(candidate), &body); err != nil {
		return nil, extractBestEffortName(payload), "malformed JSON", false
	}
	call, failName, failReason, ok := validateJSONToolCall(body, stop)
	if !ok {
		return nil, failName, failReason, false
	}
	return []parsedCall{call}, "", "", true
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// extractBestEffortName recovers a tool name from a truncated or malformed
// <tool_call> or fenced body so MalformedCall reports can name the tool when
// possible. Uses the shared lenient JSON string scanner to handle both double
// and single quotes across single-object and array payloads.
func extractBestEffortName(payload string) string {
	trimmed := strings.TrimSpace(payload)
	if idx := strings.Index(trimmed, "<function="); idx >= 0 {
		rest := trimmed[idx+len("<function="):]
		if end := strings.Index(rest, ">"); end >= 0 {
			return strings.TrimSpace(strings.TrimSuffix(rest[:end], "/"))
		}
		return ""
	}
	n := len(trimmed)
	toolFallback := ""
	for i := 0; i < n; {
		c := trimmed[i]
		if c != '"' && c != '\'' {
			i++
			continue
		}
		end, closed := scanLenientJSONString(trimmed, i)
		if !closed {
			break
		}
		key, ok := decodeLenientJSONString(trimmed[i:end])
		i = end
		if !ok || (key != "name" && key != "tool") {
			continue
		}
		j := i
		for j < n && isASCIIWhitespace(trimmed[j]) {
			j++
		}
		if j >= n || trimmed[j] != ':' {
			continue
		}
		j++
		for j < n && isASCIIWhitespace(trimmed[j]) {
			j++
		}
		if j >= n || (trimmed[j] != '"' && trimmed[j] != '\'') {
			continue
		}
		valEnd, valClosed := scanLenientJSONString(trimmed, j)
		if !valClosed {
			break
		}
		val, valOK := decodeLenientJSONString(trimmed[j:valEnd])
		i = valEnd
		if !valOK {
			continue
		}
		val = strings.TrimSpace(val)
		if val == "" {
			continue
		}
		if key == "name" {
			return val
		}
		if toolFallback == "" {
			toolFallback = val
		}
	}
	return toolFallback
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
// what they were trained on. sanitizeJSONArguments unwraps that once — once,
// not repeatedly, so a doubly-encoded payload stays a string and is refused
// here rather than chased.
func argumentsAsObject(args json.RawMessage) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(string(args))
	if trimmed == "" || trimmed[0] != '{' || !json.Valid([]byte(trimmed)) {
		return nil, false
	}
	return json.RawMessage(trimmed), true
}

// parseXMLCalls reads the nested-XML body Qwen3's template prescribes.
//
// Parameter values are strings on the wire, and are re-typed only when the text
// is unambiguously a JSON scalar or container. Guessing more than that would
// turn a path like "0755" into a number, and a filename like "null" into
// nothing at all.
//
// Every <function=…>…</function> block in the payload is read, and each one is
// bounded by its own closing tag. The previous shape took the first function
// name and then scanned for <parameter=> to the end of the whole payload,
// straight past the </function> that ended its block — so two calls in one
// <tool_call> merged into one. Not merely lossy: the second tool disappeared
// and *its* arguments were attached to the first, which is how a "target"
// written for delete_file arrived as an extra argument on read_file.
//
// A block that is not well formed rejects the entire payload rather than
// contributing what it managed to read. A <tool_call> is one thing the model
// asked for, and half-executing it — running the complete first call while
// dropping a truncated second — is a silent partial execution the model is
// never told about. Refused, the markup stays in the text as prose and the
// loop sees a turn that made no calls, which is recoverable.
func parseXMLCalls(payload string, tools []llm.ToolSchema) ([]parsedCall, string, string, bool) {
	const fOpen, fClose = "<function=", "</function>"

	var calls []parsedCall
	rest := payload
	for {
		start := strings.Index(rest, fOpen)
		if start < 0 {
			break
		}
		rest = rest[start+len(fOpen):]
		nameEnd := strings.Index(rest, ">")
		if nameEnd < 0 {
			return nil, "", "unclosed <function=...> tag", false
		}
		name := strings.TrimSpace(strings.TrimSuffix(rest[:nameEnd], "/"))
		if name == "" {
			return nil, "", "empty function name", false
		}
		rest = rest[nameEnd+1:]

		// The block's own body, so a following block's parameters cannot be
		// read as this one's. A missing closing tag is tolerated for the last
		// block — some templates omit it — but only when the parameters inside
		// it are themselves complete; an unterminated parameter is what a
		// response cut off at max_tokens looks like, and is refused below.
		body := rest
		if closeAt := strings.Index(rest, fClose); closeAt >= 0 {
			body, rest = rest[:closeAt], rest[closeAt+len(fClose):]
		} else {
			rest = ""
		}
		if strings.Contains(body, fOpen) {
			// A function block opening inside another one is not a spelling
			// any template produces, and guessing which of the two the
			// parameters belong to is exactly the merge this rewrite exists
			// to stop.
			return nil, name, "nested <function=...> tag", false
		}

		args, complete := xmlParameters(body, paramTypes(tools, name))
		if !complete {
			return nil, name, "unclosed <parameter=...> tag", false
		}
		calls = append(calls, parsedCall{name: name, args: args, xml: true})
	}
	if len(calls) == 0 {
		return nil, "", "no <function=...> block", false
	}
	return calls, "", "", true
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
		// The template puts the value on its own lines; strip at most one
		// framing newline from each edge so intentional leading blank lines
		// and trailing newlines in the value survive.
		value := trimSingleEdgeNewline(rest[:end])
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

// trimSingleEdgeNewline strips at most one leading newline (\r\n or \n) and at
// most one trailing newline (\r\n or \n) — the framing lines Qwen's XML
// template places around a parameter value — while preserving any extra leading
// blank lines or intentional trailing newlines inside the payload itself.
func trimSingleEdgeNewline(s string) string {
	if strings.HasPrefix(s, "\r\n") {
		s = s[2:]
	} else if strings.HasPrefix(s, "\n") {
		s = s[1:]
	}
	if strings.HasSuffix(s, "\r\n") {
		s = s[:len(s)-2]
	} else if strings.HasSuffix(s, "\n") {
		s = s[:len(s)-1]
	}
	return s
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
func extractFencedCalls(data string, tools []llm.ToolSchema, idGen *callIDGenerator, stop llm.StopReason) (string, []llm.ToolCallBlock, []MalformedCall) {
	var calls []llm.ToolCallBlock
	var malformed []MalformedCall
	var clean strings.Builder
	rest := data
	// proseAfterCall is set once anything other than another recovered call
	// (valid or malformed offered-tool fence) follows one.
	proseAfterCall := false
	for {
		start := strings.Index(rest, "```")
		if start < 0 {
			if (len(calls) > 0 || len(malformed) > 0) && strings.TrimSpace(rest) != "" {
				proseAfterCall = true
			}
			clean.WriteString(rest)
			break
		}
		body := rest[start+3:]
		end := findFencedClose(body, tools)
		if end < 0 {
			if len(tools) > 0 {
				inner := stripJSONFenceTag(body)
				if name := extractBestEffortName(inner); schemaOffers(tools, name) {
					if (len(calls) > 0 || len(malformed) > 0) && strings.TrimSpace(rest[:start]) != "" {
						proseAfterCall = true
					}
					clean.WriteString(rest[:start])
					reason := fmt.Sprintf("unterminated fenced tool call (%d bytes): %q",
						len(body), llm.TruncateForMessage(inner))
					malformed = append(malformed, MalformedCall{
						ID:     llm.CallID(idGen.next("fallback")),
						Name:   llm.TruncateForMessage(name),
						Reason: reason,
					})
					break
				}
			}
			if len(calls) > 0 || len(malformed) > 0 {
				proseAfterCall = true
			}
			clean.WriteString(rest)
			break
		}
		inner := stripJSONFenceTag(body[:end])
		after := body[end+3:]

		if (len(calls) > 0 || len(malformed) > 0) && strings.TrimSpace(rest[:start]) != "" {
			proseAfterCall = true
		}
		parsed, failName, failReason, ok := parseJSONCalls(inner, stop)
		switch {
		case ok && allSchemaOffered(tools, parsed):
			clean.WriteString(rest[:start])
			for _, c := range parsed {
				calls = append(calls, llm.ToolCallBlock{
					ID:        llm.CallID(idGen.next("fallback")),
					Name:      c.name,
					Arguments: c.args,
				})
			}
		case !ok && len(tools) > 0 && schemaOffers(tools, bestEffortFenceName(failName, inner)):
			reportedName := bestEffortFenceName(failName, inner)
			clean.WriteString(rest[:start])
			reason := failReason
			if reason != "" {
				reason = fmt.Sprintf("%s in fenced tool call: %q", reason, llm.TruncateForMessage(inner))
			} else {
				reason = fmt.Sprintf("malformed fenced tool call: %q", llm.TruncateForMessage(inner))
			}
			malformed = append(malformed, MalformedCall{
				ID:     llm.CallID(idGen.next("fallback")),
				Name:   llm.TruncateForMessage(reportedName),
				Reason: reason,
			})
		default:
			if len(calls) > 0 || len(malformed) > 0 {
				proseAfterCall = true
			}
			clean.WriteString(rest[:start+3+end+3])
		}
		rest = after
	}
	if (len(calls) == 0 && len(malformed) == 0) || proseAfterCall {
		return data, nil, nil
	}
	return strings.TrimSpace(clean.String()), calls, malformed
}

func allSchemaOffered(tools []llm.ToolSchema, calls []parsedCall) bool {
	if len(calls) == 0 {
		return false
	}
	for _, c := range calls {
		if !schemaOffers(tools, c.name) {
			return false
		}
	}
	return true
}

// stripJSONFenceTag removes an optional leading json, jsonc, or json5 markdown
// fence info tag (case-insensitively) and surrounding whitespace.
func stripJSONFenceTag(body string) string {
	inner := strings.TrimSpace(body)
	for _, tag := range []string{"jsonc", "json5", "json"} {
		if len(inner) >= len(tag) && strings.EqualFold(inner[:len(tag)], tag) {
			rest := inner[len(tag):]
			if rest == "" || rest[0] == '{' || rest[0] == '[' || isASCIIWhitespace(rest[0]) {
				return strings.TrimSpace(rest)
			}
		}
	}
	return inner
}

func bestEffortFenceName(parsedName, inner string) string {
	if parsedName != "" {
		return parsedName
	}
	return extractBestEffortName(inner)
}

// indexOutsideJSONString finds the first occurrence of delim in s that is not
// inside a double- or single-quoted JSON string literal. Backslash escapes are
// tracked by scanLenientJSONString so escaped quotes do not flip string state.
// Returns -1 if delim is not found outside a string.
func indexOutsideJSONString(s, delim string) int {
	if delim == "" {
		return 0
	}
	d0 := delim[0]
	n := len(s)
	dLen := len(delim)
	for i := 0; i < n; {
		c := s[i]
		if c == '"' || c == '\'' {
			end, closed := scanLenientJSONString(s, i)
			if !closed {
				return -1
			}
			i = end
			continue
		}
		if c == d0 && i+dLen <= n && s[i:i+dLen] == delim {
			return i
		}
		i++
	}
	return -1
}

// findTaggedClose locates the closing </tool_call> tag for a <tool_call> body.
// When the payload begins with '{' or '[' (after optional ASCII whitespace),
// closing tags inside double- or single-quoted JSON string literals are
// skipped. If no closing tag is found outside a string (e.g. a malformed block
// with an unclosed quote), it falls back to raw strings.Index so one broken
// block does not swallow a later call. Non-JSON payloads (such as Qwen XML
// <function=...>) use raw strings.Index.
func findTaggedClose(body string) int {
	const closeTag = "</tool_call>"
	trimmed := strings.TrimLeft(body, " \t\n\r")
	if isLenientJSONContainerStart(trimmed) {
		if end := indexOutsideJSONString(body, closeTag); end >= 0 {
			return end
		}
	}
	return strings.Index(body, closeTag)
}

// findFencedClose locates the closing triple backticks for a markdown fence
// body. When the body (after an optional json/jsonc/json5 info tag and
// whitespace) begins with '{' or '[', triple backticks inside double- or
// single-quoted JSON string literals are skipped. If none are found outside a
// string and the prefix before the first raw fence does not name an offered
// tool (e.g. a non-offered prose fence starting with '{' and an unclosed
// quote), it falls back to raw strings.Index so a later valid fenced call still
// parses. Non-JSON fences use raw strings.Index.
func findFencedClose(body string, tools []llm.ToolSchema) int {
	const fence = "```"
	if isLenientJSONContainerStart(stripJSONFenceTag(body)) {
		if end := indexOutsideJSONString(body, fence); end >= 0 {
			return end
		}
		rawEnd := strings.Index(body, fence)
		if rawEnd >= 0 && schemaOffers(tools, extractBestEffortName(stripJSONFenceTag(body[:rawEnd]))) {
			return -1
		}
		return rawEnd
	}
	return strings.Index(body, fence)
}
