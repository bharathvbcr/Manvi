package serve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

type docWireFrame struct {
	ID     string          `json:"id"`
	Op     string          `json:"op"`
	Params json.RawMessage `json:"params"`
	OK     *bool           `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *Error          `json:"error"`
}

type docCodeBlock struct {
	Lang    string
	Content string
	Line    int
}

const (
	docPlaceholderRepoRoot = "/abs/repo"
	cmdServeSourcePath     = "../cmd/manvi/serve.go"
)

func extractMarkdownFencedBlocks(md, wantLang string) ([]docCodeBlock, error) {
	var blocks []docCodeBlock
	lines := strings.Split(md, "\n")
	inBlock := false
	blockLang := ""
	startLine := 0
	var buf strings.Builder
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inBlock {
			if strings.HasPrefix(trimmed, "```") {
				lang := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
				inBlock = true
				blockLang = lang
				startLine = i + 1
				buf.Reset()
			}
			continue
		}
		if trimmed == "```" {
			inBlock = false
			if wantLang == "" || blockLang == wantLang {
				blocks = append(blocks, docCodeBlock{
					Lang:    blockLang,
					Content: buf.String(),
					Line:    startLine,
				})
			}
			continue
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	if inBlock {
		return nil, fmt.Errorf("unterminated fenced code block starting at line %d", startLine)
	}
	return blocks, nil
}

func decodeDocJSONFrames(md string) ([]docWireFrame, error) {
	blocks, err := extractMarkdownFencedBlocks(md, "json")
	if err != nil {
		return nil, err
	}
	var frames []docWireFrame
	for _, b := range blocks {
		dec := json.NewDecoder(strings.NewReader(b.Content))
		for {
			var raw json.RawMessage
			err := dec.Decode(&raw)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", b.Line, err)
			}
			var frame docWireFrame
			if err := decodeStrictJSON(raw, &frame); err != nil {
				return nil, fmt.Errorf("line %d: frame envelope: %w", b.Line, err)
			}
			frames = append(frames, frame)
		}
	}
	return frames, nil
}

func newDocParamsValue(op string) (any, error) {
	switch op {
	case OpHello:
		return &HelloParams{}, nil
	case OpPolicyCheckFile:
		return &FileCheckParams{}, nil
	case OpPolicyCheckCommand:
		return &CommandCheckParams{}, nil
	case OpLocalScan:
		return &ScanParams{}, nil
	case OpChatPrepare:
		return &PrepareParams{}, nil
	case OpChatSettle:
		return &SettleParams{}, nil
	case OpChatForget:
		return &ForgetParams{}, nil
	case OpHarnessResolve:
		return &HarnessResolveParams{}, nil
	default:
		return nil, fmt.Errorf("unmapped documented request op %q", op)
	}
}

func newDocResultValue(op string) (any, error) {
	switch op {
	case OpHello:
		return &HelloResult{}, nil
	case OpPolicyCheckFile, OpPolicyCheckCommand:
		return &policy.Decision{}, nil
	case OpLocalScan:
		return &ScanResult{}, nil
	case OpChatPrepare:
		return &PrepareResult{}, nil
	case OpChatSettle:
		return &SettleResult{}, nil
	case OpChatForget:
		return &ForgetResult{}, nil
	case OpHarnessResolve:
		return &HarnessResolveResult{}, nil
	default:
		return nil, fmt.Errorf("unmapped documented response op %q", op)
	}
}

func replaceDocRepoRoot(raw json.RawMessage, repoRoot string) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	encodedPlaceholder, err := json.Marshal(docPlaceholderRepoRoot)
	if err != nil {
		return raw
	}
	encodedRoot, err := json.Marshal(repoRoot)
	if err != nil {
		return raw
	}
	return bytes.ReplaceAll(raw, encodedPlaceholder, encodedRoot)
}

func jsonKeyTypeMap(raw json.RawMessage) (map[string]string, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(obj))
	for k, v := range obj {
		switch v.(type) {
		case nil:
			out[k] = "null"
		case bool:
			out[k] = "bool"
		case float64:
			out[k] = "number"
		case string:
			out[k] = "string"
		case []any:
			out[k] = "array"
		case map[string]any:
			out[k] = "object"
		default:
			out[k] = reflect.TypeOf(v).String()
		}
	}
	return out, nil
}

func defaultDocServerOptions(t *testing.T) Options {
	t.Helper()
	return Options{
		HardRules:       true,
		HardRulesOrigin: "default",
		Posture:         PostureHost,
		Modules:         []Module{HarnessModule{Resolver: newTestResolver(t)}},
	}
}

func validateDocWireMarkdown(t *testing.T, md, repoRoot string) error {
	t.Helper()
	frames, err := decodeDocJSONFrames(md)
	if err != nil {
		return err
	}
	if len(frames) == 0 {
		return errors.New("no JSON frames found in markdown")
	}

	reqOpByID := map[string]string{}
	var requests []Request
	respByID := map[string]docWireFrame{}

	for i, frame := range frames {
		if frame.ID == "" {
			return fmt.Errorf("json frame #%d has empty id", i)
		}
		if frame.Op != "" {
			paramsTarget, err := newDocParamsValue(frame.Op)
			if err != nil {
				return fmt.Errorf("request %q: %w", frame.ID, err)
			}
			if len(bytes.TrimSpace(frame.Params)) > 0 {
				if err := decodeStrictJSON(frame.Params, paramsTarget); err != nil {
					return fmt.Errorf("request %q (%s) params strict decode: %w", frame.ID, frame.Op, err)
				}
			}
			reqOpByID[frame.ID] = frame.Op
			requests = append(requests, Request{
				ID:     frame.ID,
				Op:     frame.Op,
				Params: replaceDocRepoRoot(frame.Params, repoRoot),
			})
			continue
		}
		if frame.OK == nil || !*frame.OK {
			continue
		}
		op, ok := reqOpByID[frame.ID]
		if !ok {
			return fmt.Errorf("response %q has no preceding request", frame.ID)
		}
		resTarget, err := newDocResultValue(op)
		if err != nil {
			return fmt.Errorf("response %q: %w", frame.ID, err)
		}
		if err := decodeStrictJSON(frame.Result, resTarget); err != nil {
			return fmt.Errorf("response %q (%s) result strict decode: %w", frame.ID, op, err)
		}
		respByID[frame.ID] = frame
	}

	// Replay every documented request in order on a single in-process Server so
	// stateful sequences like chat.prepare -> chat.forget execute realistically.
	var in strings.Builder
	for _, req := range requests {
		encoded, err := json.Marshal(req)
		if err != nil {
			return fmt.Errorf("marshal request %q: %w", req.ID, err)
		}
		in.Write(encoded)
		in.WriteByte('\n')
	}

	liveResps := runLines(t, defaultDocServerOptions(t), in.String())
	liveByID := make(map[string]Response, len(liveResps))
	for _, r := range liveResps {
		liveByID[r.ID] = r
	}

	for _, req := range requests {
		live, ok := liveByID[req.ID]
		if !ok {
			return fmt.Errorf("no live response for request %q (%s)", req.ID, req.Op)
		}
		if !live.OK {
			return fmt.Errorf("request %q (%s) failed against live server: %+v", req.ID, req.Op, live.Error)
		}
		liveTarget, err := newDocResultValue(req.Op)
		if err != nil {
			return err
		}
		if err := decodeStrictJSON(live.Result, liveTarget); err != nil {
			return fmt.Errorf("live response %q (%s) strict decode: %w", req.ID, req.Op, err)
		}

		docResp, hasDocResp := respByID[req.ID]
		if !hasDocResp {
			continue
		}
		if err := compareDocAndLiveResponse(req.Op, req.ID, docResp.Result, live.Result); err != nil {
			return err
		}
	}
	return nil
}

func compareDocAndLiveResponse(op, id string, docRaw, liveRaw json.RawMessage) error {
	docTypes, err := jsonKeyTypeMap(docRaw)
	if err != nil {
		return fmt.Errorf("%s (%s) doc result key map: %w", op, id, err)
	}
	liveTypes, err := jsonKeyTypeMap(liveRaw)
	if err != nil {
		return fmt.Errorf("%s (%s) live result key map: %w", op, id, err)
	}

	// Every key in the live response must appear in the documented response with
	// the same JSON value type, except for optional fields that only populate in
	// non-default states. For hello, policy, chat.settle, and chat.forget we
	// check full structural/value parity below.
	for k, liveTyp := range liveTypes {
		docTyp, ok := docTypes[k]
		if !ok {
			return fmt.Errorf("%s (%s) documented response is missing live key %q (type %s)", op, id, k, liveTyp)
		}
		if docTyp != liveTyp {
			return fmt.Errorf("%s (%s) key %q type mismatch: doc=%s live=%s", op, id, k, docTyp, liveTyp)
		}
	}

	switch op {
	case OpHello:
		var docVal, liveVal HelloResult
		if err := decodeStrictJSON(docRaw, &docVal); err != nil {
			return err
		}
		if err := decodeStrictJSON(liveRaw, &liveVal); err != nil {
			return err
		}
		if !reflect.DeepEqual(docVal, liveVal) {
			return fmt.Errorf("hello (%s) documented result does not match live server:\n doc:  %+v\n live: %+v", id, docVal, liveVal)
		}
	case OpPolicyCheckFile, OpPolicyCheckCommand:
		var docVal, liveVal policy.Decision
		if err := decodeStrictJSON(docRaw, &docVal); err != nil {
			return err
		}
		if err := decodeStrictJSON(liveRaw, &liveVal); err != nil {
			return err
		}
		if docVal.Action != liveVal.Action ||
			docVal.Rule != liveVal.Rule ||
			docVal.Severity != liveVal.Severity ||
			docVal.Target != liveVal.Target ||
			docVal.TaskID != liveVal.TaskID ||
			docVal.Demoted != liveVal.Demoted {
			return fmt.Errorf("%s (%s) documented decision does not match live runtime output:\n doc:  %+v\n live: %+v", op, id, docVal, liveVal)
		}
	case OpChatSettle:
		var docVal, liveVal SettleResult
		if err := decodeStrictJSON(docRaw, &docVal); err != nil {
			return err
		}
		if err := decodeStrictJSON(liveRaw, &liveVal); err != nil {
			return err
		}
		if !reflect.DeepEqual(docVal, liveVal) {
			return fmt.Errorf("chat.settle (%s) documented result does not match live server:\n doc:  %+v\n live: %+v", id, docVal, liveVal)
		}
	case OpChatForget:
		var docVal, liveVal ForgetResult
		if err := decodeStrictJSON(docRaw, &docVal); err != nil {
			return err
		}
		if err := decodeStrictJSON(liveRaw, &liveVal); err != nil {
			return err
		}
		if docVal != liveVal {
			return fmt.Errorf("chat.forget (%s) documented result %+v != live %+v", id, docVal, liveVal)
		}
	}
	return nil
}

func compileGoDocSnippet(t *testing.T, snippet string) error {
	t.Helper()
	var src strings.Builder
	if strings.Contains(snippet, "package ") {
		src.WriteString(snippet)
	} else {
		src.WriteString("package main\n\n")
		src.WriteString("import (\n")
		src.WriteString("\t\"context\"\n")
		src.WriteString("\t\"io\"\n")
		src.WriteString("\t\"github.com/bharathvbcr/Manvi/manvi/serve\"\n")
		src.WriteString(")\n\n")
		src.WriteString("func _docSnippet(ctx context.Context, stdin io.Reader, stdout io.Writer, binary string, hostModule serve.Module) error {\n")
		src.WriteString(snippet)
		if !strings.HasSuffix(snippet, "\n") {
			src.WriteByte('\n')
		}
		if strings.Contains(snippet, "err :=") {
			src.WriteString("\treturn err\n")
		} else {
			src.WriteString("\treturn nil\n")
		}
		src.WriteString("}\n\n")
		src.WriteString("func main() {}\n")
	}

	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "doc_snippet.go")
	if err := os.WriteFile(tmpFile, []byte(src.String()), 0o600); err != nil {
		return fmt.Errorf("write temp snippet: %w", err)
	}
	modDir, err := filepath.Abs("..")
	if err != nil {
		return fmt.Errorf("resolve module dir: %w", err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", os.DevNull, tmpFile) //nolint:gosec // G204: literal go; tmpFile is a path under t.TempDir()
	cmd.Dir = modDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go build failed: %w\n%s", err, string(out))
	}
	return nil
}

// TestServeHostPlaneDocWireExamplesReplayAndMatch parses every fenced JSON
// request and response block in docs/SERVE_HOST_PLANE.md, strictly decodes them
// into the live wire structs, replays every request against an in-process
// serve.Server, and verifies that documented responses match runtime behavior.
func TestServeHostPlaneDocWireExamplesReplayAndMatch(t *testing.T) {
	rawDoc, err := os.ReadFile(serveHostPlaneDocPath)
	if err != nil {
		t.Fatalf("read %s: %v", serveHostPlaneDocPath, err)
	}
	repoRoot := scanRepo(t, map[string]string{
		".devcouncil/harness/team.json": goodSpec,
		".agents/skills/alpha/SKILL.md": "---\nname: alpha\ndescription: Does alpha things\n---\nbody",
	})

	if err := validateDocWireMarkdown(t, string(rawDoc), repoRoot); err != nil {
		t.Fatalf("%s wire examples failed validation: %v", serveHostPlaneDocPath, err)
	}

	t.Run("RejectsUnknownRequestField", func(t *testing.T) {
		bad := "```json\n" +
			`{"id":"bad-1","op":"policy.check.file","params":{"root":"/abs/repo","path":"src/a.go","bogus_field":true}}` +
			"\n```\n"
		if err := validateDocWireMarkdown(t, bad, repoRoot); err == nil {
			t.Fatal("expected unknown request field to fail validation")
		}
	})

	t.Run("RejectsFabricatedResponseField", func(t *testing.T) {
		bad := "```json\n" +
			`{"id":"bad-2","op":"policy.check.file","params":{"root":"/abs/repo","path":"src/a.go","scope":{"task_id":"T-1","planned_files":["src/a.go"]}}}` +
			"\n```\n\n```json\n" +
			`{"id":"bad-2","ok":true,"result":{"action":"allow","rule":"","severity":"none","reason":"ok","target":"src/a.go","task_id":"T-1","outcome":"fabricated"}}` +
			"\n```\n"
		if err := validateDocWireMarkdown(t, bad, repoRoot); err == nil {
			t.Fatal("expected fabricated response field to fail validation")
		}
	})
}

// TestServeHostPlaneDocGoSnippetsCompile extracts every fenced go code block
// from docs/SERVE_HOST_PLANE.md and compiles it against manvi/serve.
func TestServeHostPlaneDocGoSnippetsCompile(t *testing.T) {
	rawDoc, err := os.ReadFile(serveHostPlaneDocPath)
	if err != nil {
		t.Fatalf("read %s: %v", serveHostPlaneDocPath, err)
	}
	blocks, err := extractMarkdownFencedBlocks(string(rawDoc), "go")
	if err != nil {
		t.Fatalf("extract go blocks from %s: %v", serveHostPlaneDocPath, err)
	}
	if len(blocks) == 0 {
		t.Fatalf("expected at least one fenced go block in %s", serveHostPlaneDocPath)
	}
	for i, b := range blocks {
		if err := compileGoDocSnippet(t, b.Content); err != nil {
			t.Fatalf("go block #%d (line %d) in %s failed to compile: %v", i+1, b.Line, serveHostPlaneDocPath, err)
		}
	}

	t.Run("RejectsInvalidServeField", func(t *testing.T) {
		bad := "srv := serve.New(stdout, serve.Options{\n\tHardRules: true,\n\tNonexistentField: true,\n})\nerr := srv.Serve(ctx, stdin)\n"
		if err := compileGoDocSnippet(t, bad); err == nil {
			t.Fatal("expected invalid serve.Options field to fail compilation")
		}
	})
}

// TestServeHostPlaneDocHelloOpsMatchDefaultServer verifies that the hello.ops
// list documented in docs/SERVE_HOST_PLANE.md matches the operations served by
// a default manvi serve instance (builtin ops + HarnessModule from cmd/manvi/serve.go).
func TestServeHostPlaneDocHelloOpsMatchDefaultServer(t *testing.T) {
	cmdSrc, err := os.ReadFile(cmdServeSourcePath)
	if err != nil {
		t.Fatalf("read %s: %v", cmdServeSourcePath, err)
	}
	if !strings.Contains(string(cmdSrc), "serve.HarnessModule{") {
		t.Fatalf("%s no longer registers serve.HarnessModule by default; update TestServeHostPlaneDocHelloOpsMatchDefaultServer", cmdServeSourcePath)
	}

	rawDoc, err := os.ReadFile(serveHostPlaneDocPath)
	if err != nil {
		t.Fatalf("read %s: %v", serveHostPlaneDocPath, err)
	}
	frames, err := decodeDocJSONFrames(string(rawDoc))
	if err != nil {
		t.Fatalf("decode json frames in %s: %v", serveHostPlaneDocPath, err)
	}

	helloReqID := ""
	var docHello HelloResult
	foundHello := false
	for _, f := range frames {
		if f.Op == OpHello {
			helloReqID = f.ID
			continue
		}
		if f.OK != nil && *f.OK && f.ID == helloReqID && helloReqID != "" {
			if err := decodeStrictJSON(f.Result, &docHello); err != nil {
				t.Fatalf("decode documented hello result: %v", err)
			}
			foundHello = true
			break
		}
	}
	if !foundHello {
		t.Fatalf("no documented hello response found in %s", serveHostPlaneDocPath)
	}

	rawParams, err := json.Marshal(HelloParams{Protocol: ProtocolVersion, Host: "doc-contract-test"})
	if err != nil {
		t.Fatal(err)
	}
	resp := roundTrip(t, defaultDocServerOptions(t), Request{ID: "hello-check", Op: OpHello, Params: rawParams})[0]
	if !resp.OK {
		t.Fatalf("live hello failed: %+v", resp.Error)
	}
	var liveHello HelloResult
	if err := decodeStrictJSON(resp.Result, &liveHello); err != nil {
		t.Fatalf("decode live hello result: %v", err)
	}
	if !slices.Equal(docHello.Ops, liveHello.Ops) {
		t.Fatalf("documented hello.ops does not match default serve.Server ops:\n doc:  %v\n live: %v", docHello.Ops, liveHello.Ops)
	}
}
