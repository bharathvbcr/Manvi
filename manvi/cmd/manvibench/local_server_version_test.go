package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm/local"
)

// TestResolveLocalServerVersionRefusesAContradictedReport: an operator-supplied
// version is for a server that reports none. When the server does report one,
// a different flag value must not overwrite the measured version in the stamp.
func TestResolveLocalServerVersionRefusesAContradictedReport(t *testing.T) {
	_, err := resolveLocalServerVersion(local.RuntimeVLLM, "http://127.0.0.1:8000/v1", "0.8.2", "0.9.0", false)
	if err == nil {
		t.Fatal("resolveLocalServerVersion accepted --local-server-version 0.9.0 over a reported 0.8.2")
	}
	for _, want := range []string{"--local-server-version", "0.9.0", "0.8.2"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}

	got, err := resolveLocalServerVersion(local.RuntimeVLLM, "http://127.0.0.1:8000/v1", "0.8.2", " 0.8.2 ", false)
	if err != nil || got != "0.8.2" {
		t.Fatalf("matching flag and report = (%q, %v), want (0.8.2, nil)", got, err)
	}
	got, err = resolveLocalServerVersion(local.RuntimeLlamaCPP, "http://127.0.0.1:8080/v1", "", "b6000", false)
	if err != nil || got != "b6000" {
		t.Fatalf("flag with no report = (%q, %v), want (b6000, nil)", got, err)
	}
	got, err = resolveLocalServerVersion(local.RuntimeOllama, "http://127.0.0.1:11434/v1", "0.6.1", "", false)
	if err != nil || got != "0.6.1" {
		t.Fatalf("report with no flag = (%q, %v), want (0.6.1, nil)", got, err)
	}
	if _, err := resolveLocalServerVersion(local.RuntimeLlamaCPP, "http://127.0.0.1:8080/v1", "", "", false); !errors.Is(err, errLocalServerVersionRequired) {
		t.Fatalf("no report and no flag: err = %v, want errLocalServerVersionRequired", err)
	}
}
