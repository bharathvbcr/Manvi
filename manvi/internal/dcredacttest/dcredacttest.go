// Package dcredacttest lets a test binary stand in for dcredact, so a test of a
// model off this machine needs no installed program or interpreter.
//
// The stand-in answers as dcredact does and changes nothing: what a test then
// sees removed was removed by the built-in patterns.
package dcredacttest

import (
	"encoding/json/v2"
	"io"
	"os"
	"strings"
	"testing"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
)

// FailOnEnv, when set, makes the stand-in fail on text holding its value.
const FailOnEnv = "DCREDACTTEST_FAIL_ON"

// Answer is called first by a package's TestMain. When the binary was started
// as dcredact it replies to the one request on stdin and exits.
func Answer() {
	if len(os.Args) != 2 || os.Args[1] != "redact" {
		return
	}
	var request struct {
		Text string `json:"text"`
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 2*dcredact.MaxTextBytes))
	if err == nil {
		err = json.Unmarshal(raw, &request)
	}
	if marker := os.Getenv(FailOnEnv); marker != "" && strings.Contains(request.Text, marker) {
		os.Exit(1)
	}
	if err == nil {
		err = json.MarshalWrite(os.Stdout, map[string]any{
			"ok": true, "id": dcredact.ComponentID, "component": dcredact.Identity,
			"schema_version": dcredact.SchemaVersion, "redaction_ran": true, "text": request.Text,
			"redacted_lines": 0, "redacted_spans": 0, "kinds": []string{},
			"input_bytes": len(request.Text), "output_bytes": len(request.Text),
		})
	}
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// Use names this test binary as dcredact for the rest of the test.
func Use(t testing.TB) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(dcredact.BinaryEnv, self)
	// The stand-in is this test binary run again. Built with -race, a process
	// waits a second before it exits unless told not to, which a suggestion that
	// asks for several redactions does not have time for.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
}
