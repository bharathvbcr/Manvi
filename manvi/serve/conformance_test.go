package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const conformanceCasesPath = "../../contracts/serve.conformance.cases.json"

type conformanceSuite struct {
	Version  int               `json:"version"`
	Protocol int               `json:"protocol"`
	Cases    []conformanceCase `json:"cases"`
}

type conformanceCase struct {
	Name             string                `json:"name"`
	Category         string                `json:"category"`
	Op               string                `json:"op"`
	RequiresOp       string                `json:"requires_op,omitempty"`
	NegativeParams   bool                  `json:"negative_params,omitempty"`
	Requests         []json.RawMessage     `json:"requests,omitempty"`
	RawLines         []string              `json:"raw_lines,omitempty"`
	Expect           []conformanceExpected `json:"expect"`
	ExpectWhenAbsent []conformanceExpected `json:"expect_when_absent,omitempty"`
}

type conformanceExpected struct {
	ID              string         `json:"id"`
	OK              bool           `json:"ok"`
	ErrorCode       string         `json:"error_code,omitempty"`
	ResultSchemaOp  string         `json:"result_schema_op,omitempty"`
	ResultEquals    map[string]any `json:"result_equals,omitempty"`
	ResultHasFields []string       `json:"result_has_fields,omitempty"`
}

// TestServeBlackBoxConformance builds the real `manvi` CLI binary and runs
// contracts/serve.conformance.cases.json against a live `manvi serve` process,
// validating every response envelope and result against contracts/serve.ops.schema.json.
func TestServeBlackBoxConformance(t *testing.T) {
	rawCases, err := os.ReadFile(conformanceCasesPath)
	if err != nil {
		t.Fatalf("read %s: %v", conformanceCasesPath, err)
	}
	var suite conformanceSuite
	if err := json.Unmarshal(rawCases, &suite); err != nil {
		t.Fatalf("parse %s: %v", conformanceCasesPath, err)
	}
	if suite.Protocol != ProtocolVersion {
		t.Fatalf("conformance suite protocol = %d, want %d", suite.Protocol, ProtocolVersion)
	}

	contract := loadCommittedContract(t)
	binPath := filepath.Join(t.TempDir(), "manvi-conformance")
	build := exec.Command("go", "build", "-o", binPath, "../cmd/manvi")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build ../cmd/manvi failed: %v\n%s", err, out)
	}

	// Verify `manvi version --json` exposes structured serve_capabilities.
	verOut, err := exec.Command(binPath, "version", "--json").Output()
	if err != nil {
		t.Fatalf("manvi version --json failed: %v", err)
	}
	var ver struct {
		ServeCapabilities *ServeCapabilities `json:"serve_capabilities"`
	}
	if err := json.Unmarshal(verOut, &ver); err != nil {
		t.Fatalf("decode manvi version --json: %v", err)
	}
	if ver.ServeCapabilities == nil || !ver.ServeCapabilities.SocketListen {
		t.Fatalf("manvi version --json missing serve_capabilities.socket_listen=true: %s", verOut)
	}

	tempRoot := t.TempDir()
	runLive := func(lines []string) []Response {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binPath, "serve")
		cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("manvi serve failed: %v\nstderr: %s", err, stderr.String())
		}
		var resps []Response
		for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var r Response
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("invalid NDJSON response line %q: %v", line, err)
			}
			resps = append(resps, r)
		}
		return resps
	}

	// Discover advertised ops from live hello.
	helloResps := runLive([]string{`{"id":"discover","op":"hello","params":{"protocol":1,"host":"go-conformance"}}`})
	if len(helloResps) != 1 || !helloResps[0].OK {
		t.Fatalf("initial hello failed: %+v", helloResps)
	}
	var hello HelloResult
	if err := json.Unmarshal(helloResps[0].Result, &hello); err != nil {
		t.Fatalf("decode hello result: %v", err)
	}
	if hello.Capabilities == nil || !hello.Capabilities.SocketListen {
		t.Fatalf("hello result missing capabilities.socket_listen=true: %+v", hello)
	}
	advertised := map[string]bool{}
	for _, op := range hello.Ops {
		advertised[op] = true
	}

	// Verify every always op is covered by at least one conformance case.
	coveredAlways := map[string]bool{}
	for _, tc := range suite.Cases {
		if tc.Category == "always" {
			coveredAlways[tc.Op] = true
		}
	}
	for _, op := range contract.Ops.Always {
		if !coveredAlways[op] {
			t.Errorf("always op %q has no conformance case in %s", op, conformanceCasesPath)
		}
	}

	for _, tc := range suite.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			hasOp := tc.RequiresOp == "" || advertised[tc.RequiresOp]
			expects := tc.Expect
			if !hasOp && len(tc.ExpectWhenAbsent) > 0 {
				expects = tc.ExpectWhenAbsent
			}
			var lines []string
			if len(tc.RawLines) > 0 {
				lines = tc.RawLines
			} else {
				for _, req := range tc.Requests {
					var compacted bytes.Buffer
					if err := json.Compact(&compacted, req); err != nil {
						t.Fatalf("compact request: %v", err)
					}
					lines = append(lines, strings.ReplaceAll(compacted.String(), "{{TEMP_ROOT}}", tempRoot))
				}
			}
			resps := runLive(lines)
			if len(resps) != len(expects) {
				t.Fatalf("got %d responses, want %d", len(resps), len(expects))
			}
			for i, exp := range expects {
				resp := resps[i]
				if resp.ID != exp.ID {
					t.Errorf("[%d] id = %q, want %q", i, resp.ID, exp.ID)
				}
				if resp.OK != exp.OK {
					t.Errorf("[%d] ok = %t, want %t (err=%+v)", i, resp.OK, exp.OK, resp.Error)
					continue
				}
				if !exp.OK {
					if resp.Error == nil {
						t.Errorf("[%d] ok=false but error is nil", i)
					} else if exp.ErrorCode != "" && resp.Error.Code != exp.ErrorCode {
						t.Errorf("[%d] error.code = %q, want %q", i, resp.Error.Code, exp.ErrorCode)
					}
					continue
				}
				if exp.ResultSchemaOp != "" {
					opSpec, ok := contract.Operations[exp.ResultSchemaOp]
					if !ok {
						t.Errorf("[%d] contract missing operations.%s", i, exp.ResultSchemaOp)
					} else if schemaMap, ok := opSpec.Result.(map[string]any); ok {
						var val any
						if err := json.Unmarshal(resp.Result, &val); err != nil {
							t.Errorf("[%d] unmarshal result: %v", i, err)
						} else {
							var viols []string
							checkJSONSchema(exp.ResultSchemaOp+".result", schemaMap, contract.Defs, val, &viols)
							if len(viols) > 0 {
								t.Errorf("[%d] schema violations: %v", i, viols)
							}
						}
					}
				}
				var obj map[string]any
				_ = json.Unmarshal(resp.Result, &obj)
				for k, wantV := range exp.ResultEquals {
					gotJSON, _ := json.Marshal(obj[k])
					wantJSON, _ := json.Marshal(wantV)
					if !bytes.Equal(gotJSON, wantJSON) {
						t.Errorf("[%d] result.%s = %s, want %s", i, k, gotJSON, wantJSON)
					}
				}
				for _, f := range exp.ResultHasFields {
					if _, present := obj[f]; !present {
						t.Errorf("[%d] result missing expected field %q", i, f)
					}
				}
			}
		})
	}
}
