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

// raceOptionsEnv is where the race runtime reads its options, space-separated,
// the last of a name winning. noExitSleep is the one Use sets.
const (
	raceOptionsEnv = "GORACE"
	noExitSleep    = "atexit_sleep_ms=0"
)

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
//
// A binary built with -race sleeps for a second as it exits, so that goroutines
// still running can report a race. The stand-in has none, and a job asks it
// several times over, so under -race those seconds alone outlasted the time a
// test gives the job. The programs a test starts are told not to sleep; the race
// runtime of the test itself read its options long before.
func Use(t testing.TB) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(dcredact.BinaryEnv, self)
	t.Setenv(raceOptionsEnv, strings.TrimSpace(os.Getenv(raceOptionsEnv)+" "+noExitSleep))
}
