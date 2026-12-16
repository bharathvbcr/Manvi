package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm/local"
)

func TestLocalBaseURLClass(t *testing.T) {
	cases := map[string]string{
		"http://127.0.0.1:8000/v1":    baseURLClassLoopback,
		"http://127.4.5.6:11434":      baseURLClassLoopback,
		"http://localhost:1234/v1":    baseURLClassLoopback,
		"http://LOCALHOST:1234/v1":    baseURLClassLoopback,
		"http://[::1]:8000/v1":        baseURLClassLoopback,
		"http://192.168.1.20:8000/v1": baseURLClassRemote,
		"http://10.0.0.5:11434":       baseURLClassRemote,
		"https://gpu.example.com/v1":  baseURLClassRemote,
		"http://127.0.0.1.nip.io/v1":  baseURLClassRemote,
		"http://[::2]:8000/v1":        baseURLClassRemote,
		"127.0.0.1:8000/v1":           baseURLClassRemote, // no scheme: host unparseable
		"":                            baseURLClassRemote,
		"://bad":                      baseURLClassRemote,
	}
	for in, want := range cases {
		if got := localBaseURLClass(in); got != want {
			t.Errorf("localBaseURLClass(%q) = %q, want %q", in, got, want)
		}
	}
	if err := checkLocalBaseURL("http://gpu.example.com/v1", false); !errors.Is(err, errRemoteBaseURLRefused) {
		t.Errorf("remote without opt-in: err = %v, want errRemoteBaseURLRefused", err)
	}
	if err := checkLocalBaseURL("http://gpu.example.com/v1", true); err != nil {
		t.Errorf("remote with --allow-remote-base-url: %v", err)
	}
	if err := checkLocalBaseURL("http://127.0.0.1:8000/v1", false); err != nil {
		t.Errorf("loopback: %v", err)
	}
}

// A --provider local run against a non-loopback --base-url is refused before
// any residency probe contacts that host.
func TestRunRefusesRemoteLocalBaseURL(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	tmp := t.TempDir()
	var outBuf, notesBuf bytes.Buffer
	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "results"),
		WorkDir:          filepath.Join(tmp, "work"),
		Provider:         local.Name,
		Model:            "qwen2.5-coder:7b",
		BaseURL:          "http://203.0.113.7:8000/v1", // TEST-NET-3, never routed
		Tasks:            []string{"binsearch"},
		Repeat:           1,
		Timeout:          time.Minute,
		AllowUncontained: true,
		Out:              &outBuf,
		Notes:            &notesBuf,
	})
	if !errors.Is(err, errRemoteBaseURLRefused) {
		t.Fatalf("Run err = %v, want errRemoteBaseURLRefused", err)
	}
}

func TestStampLocalEndpointRecordsRuntimeAndClass(t *testing.T) {
	p := map[string]any{}
	stampLocalEndpoint(p, resolvedLocalEndpoint{BaseURL: "http://127.0.0.1:8000/v1", Runtime: local.RuntimeVLLM})
	if p["local_runtime"] != string(local.RuntimeVLLM) || p["local_base_url_class"] != baseURLClassLoopback {
		t.Errorf("loopback stamp = %v", p)
	}
	p = map[string]any{}
	stampLocalEndpoint(p, resolvedLocalEndpoint{BaseURL: "http://gpu.example.com/v1", Runtime: local.RuntimeOllama})
	if p["local_runtime"] != string(local.RuntimeOllama) || p["local_base_url_class"] != baseURLClassRemote {
		t.Errorf("remote stamp = %v", p)
	}
	p = map[string]any{}
	stampLocalEndpoint(p, resolvedLocalEndpoint{})
	if len(p) != 0 {
		t.Errorf("non-local run stamped %v", p)
	}
}
