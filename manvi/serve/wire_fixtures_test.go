package serve

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type wireFixtureExpectation struct {
	ID            string         `json:"id"`
	OK            bool           `json:"ok"`
	ResultFields  []string       `json:"result_fields,omitempty"`
	ResultEquals  map[string]any `json:"result_equals,omitempty"`
	ErrorCode     string         `json:"error_code,omitempty"`
	ErrorContains string         `json:"error_contains,omitempty"`
	Retryable     *bool          `json:"retryable,omitempty"`
}

// TestServeReplayNDJSONWireFixtures replays every *.requests.ndjson fixture
// under testdata/wire/ against serve.Server, verifies each response envelope
// structure against its paired *.expected.ndjson file, checks that every
// returned error code is declared in contracts/serve.ops.schema.json, and
// confirms all ops.always operations are covered.
func TestServeReplayNDJSONWireFixtures(t *testing.T) {
	rawContract, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatalf("read contract %s: %v", contractPath, err)
	}
	var contract struct {
		Ops struct {
			Always []string `json:"always"`
		} `json:"ops"`
		Errors []string `json:"errors"`
	}
	if err := json.Unmarshal(rawContract, &contract); err != nil {
		t.Fatalf("unmarshal contract: %v", err)
	}
	declaredErrors := make(map[string]struct{}, len(contract.Errors))
	for _, code := range contract.Errors {
		declaredErrors[code] = struct{}{}
	}

	reqFiles, err := filepath.Glob(filepath.Join("testdata", "wire", "*.requests.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	if len(reqFiles) == 0 {
		t.Fatal("no *.requests.ndjson fixtures found under testdata/wire/")
	}
	slices.Sort(reqFiles)

	exercisedOps := map[string]bool{}
	seenSuccess := 0
	seenErrorCodes := map[string]bool{}

	for _, reqPath := range reqFiles {
		name := strings.TrimSuffix(filepath.Base(reqPath), ".requests.ndjson")
		expPath := strings.TrimSuffix(reqPath, ".requests.ndjson") + ".expected.ndjson"

		t.Run(name, func(t *testing.T) {
			reqBytes, err := os.ReadFile(reqPath)
			if err != nil {
				t.Fatalf("read %s: %v", reqPath, err)
			}
			expBytes, err := os.ReadFile(expPath)
			if err != nil {
				t.Fatalf("read %s: %v", expPath, err)
			}

			workDir := t.TempDir()
			reqText, err := substituteFixtureWorkDir(string(reqBytes), workDir)
			if err != nil {
				t.Fatalf("substitute workdir: %v", err)
			}
			for _, line := range nonEmptyLines(reqText) {
				var parsed struct {
					Op string `json:"op"`
				}
				if json.Unmarshal([]byte(line), &parsed) == nil && parsed.Op != "" {
					exercisedOps[parsed.Op] = true
				}
			}

			var out bytes.Buffer
			srv := New(&out, Options{HardRules: true})
			if err := srv.Serve(t.Context(), strings.NewReader(reqText)); err != nil {
				t.Fatalf("Serve(%s): %v", reqPath, err)
			}

			expLines := nonEmptyLines(string(expBytes))
			gotLines := nonEmptyLines(out.String())
			if len(gotLines) != len(expLines) {
				t.Fatalf("response line count = %d, want %d\noutput:\n%s", len(gotLines), len(expLines), out.String())
			}

			// Because lane-backed ops (capability.probe, local.scan) can complete
			// concurrently with inline ops, index responses by id while preserving
			// order for id-less malformed JSON responses.
			gotByID := map[string]string{}
			var idless []string
			for _, line := range gotLines {
				var env struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal([]byte(line), &env); err != nil {
					t.Fatalf("response line is not valid JSON: %q (%v)", line, err)
				}
				if env.ID == "" {
					idless = append(idless, line)
				} else {
					if _, dup := gotByID[env.ID]; dup {
						t.Fatalf("duplicate response id %q", env.ID)
					}
					gotByID[env.ID] = line
				}
			}

			idlessIdx := 0
			for i, expLine := range expLines {
				var exp wireFixtureExpectation
				if err := json.Unmarshal([]byte(expLine), &exp); err != nil {
					t.Fatalf("%s line %d: unmarshal expectation: %v", expPath, i+1, err)
				}
				var gotLine string
				if exp.ID == "" {
					if idlessIdx >= len(idless) {
						t.Fatalf("%s line %d: missing id-less response", expPath, i+1)
					}
					gotLine = idless[idlessIdx]
					idlessIdx++
				} else {
					var ok bool
					gotLine, ok = gotByID[exp.ID]
					if !ok {
						t.Fatalf("%s line %d: missing response for id %q", expPath, i+1, exp.ID)
					}
				}

				var rawObj map[string]json.RawMessage
				if err := json.Unmarshal([]byte(gotLine), &rawObj); err != nil {
					t.Fatalf("id %q: response is not JSON object: %s", exp.ID, gotLine)
				}
				var resp Response
				if err := json.Unmarshal([]byte(gotLine), &resp); err != nil {
					t.Fatalf("id %q: unmarshal Response: %v", exp.ID, err)
				}
				if resp.ID != exp.ID {
					t.Errorf("line %d: id = %q, want %q", i+1, resp.ID, exp.ID)
				}
				if resp.OK != exp.OK {
					t.Errorf("id %q: ok = %v, want %v (line: %s)", exp.ID, resp.OK, exp.OK, gotLine)
					continue
				}
				if resp.OK {
					seenSuccess++
					if resp.Error != nil {
						t.Errorf("id %q: ok:true response must not include error: %s", exp.ID, gotLine)
					}
					if len(resp.Result) == 0 {
						t.Errorf("id %q: ok:true response missing result: %s", exp.ID, gotLine)
						continue
					}
					var resMap map[string]any
					if err := json.Unmarshal(resp.Result, &resMap); err != nil {
						t.Errorf("id %q: result is not JSON object: %s", exp.ID, string(resp.Result))
						continue
					}
					for _, field := range exp.ResultFields {
						if _, ok := resMap[field]; !ok {
							t.Errorf("id %q: result missing required field %q in %s", exp.ID, field, string(resp.Result))
						}
					}
					for k, wantVal := range exp.ResultEquals {
						gotVal, ok := resMap[k]
						if !ok || !reflect.DeepEqual(gotVal, wantVal) {
							t.Errorf("id %q: result[%q] = %#v, want %#v", exp.ID, k, gotVal, wantVal)
						}
					}
				} else {
					if len(resp.Result) != 0 {
						t.Errorf("id %q: ok:false response must not include result: %s", exp.ID, gotLine)
					}
					if resp.Error == nil {
						t.Errorf("id %q: ok:false response missing error object: %s", exp.ID, gotLine)
						continue
					}
					if resp.Error.Code == "" || resp.Error.Message == "" {
						t.Errorf("id %q: error code and message must be non-empty: %+v", exp.ID, resp.Error)
					}
					if _, declared := declaredErrors[resp.Error.Code]; !declared {
						t.Errorf("id %q: error.code %q is not declared in contracts/serve.ops.schema.json", exp.ID, resp.Error.Code)
					}
					seenErrorCodes[resp.Error.Code] = true
					if exp.ErrorCode != "" && resp.Error.Code != exp.ErrorCode {
						t.Errorf("id %q: error.code = %q, want %q", exp.ID, resp.Error.Code, exp.ErrorCode)
					}
					if exp.ErrorContains != "" && !strings.Contains(strings.ToLower(resp.Error.Message), strings.ToLower(exp.ErrorContains)) {
						t.Errorf("id %q: error.message %q does not contain %q", exp.ID, resp.Error.Message, exp.ErrorContains)
					}
					if exp.Retryable != nil && resp.Error.Retryable != *exp.Retryable {
						t.Errorf("id %q: error.retryable = %v, want %v", exp.ID, resp.Error.Retryable, *exp.Retryable)
					}
				}
			}
		})
	}

	if seenSuccess == 0 {
		t.Error("wire fixtures exercised zero success envelopes")
	}
	if len(seenErrorCodes) < 3 {
		t.Errorf("wire fixtures exercised only %d distinct error codes (%v), want at least 3", len(seenErrorCodes), seenErrorCodes)
	}
	for _, op := range contract.Ops.Always {
		if !exercisedOps[op] {
			t.Errorf("wire fixtures under testdata/wire/ did not exercise ops.always entry %q", op)
		}
	}
}

func substituteFixtureWorkDir(raw, workDir string) (string, error) {
	encoded, err := json.Marshal(workDir)
	if err != nil {
		return "", err
	}
	// Strip surrounding JSON quotes so the JSON-escaped path can be substituted
	// inside `"{{WORKDIR}}"` without breaking on Windows backslashes.
	escaped := string(encoded[1 : len(encoded)-1])
	return strings.ReplaceAll(raw, "{{WORKDIR}}", escaped), nil
}

func TestSubstituteFixtureWorkDirEscapesWindowsPaths(t *testing.T) {
	winPath := `C:\Users\runneradmin\AppData\Local\Temp\TestServeReplayNDJSONWireFixtures123\001`
	line := `{"id":"fx-file-ok","op":"policy.check.file","params":{"root":"{{WORKDIR}}","path":"hello.txt","op":"write"}}`
	got, err := substituteFixtureWorkDir(line, winPath)
	if err != nil {
		t.Fatalf("substituteFixtureWorkDir: %v", err)
	}
	var parsed struct {
		Params struct {
			Root string `json:"root"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("substituted line is not valid JSON (%v): %s", err, got)
	}
	if parsed.Params.Root != winPath {
		t.Fatalf("params.root = %q, want %q", parsed.Params.Root, winPath)
	}
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}
