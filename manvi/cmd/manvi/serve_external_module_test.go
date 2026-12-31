package main

import (
	"io"
	"strings"
	"testing"
)

func TestServeModuleFlagValidation(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"missing value", []string{"--module"}, "--module"},
		{"relative path", []string{"--module", "relative/jarvis.json"}, "absolute"},
		{"nul byte", []string{"--module", "/tmp/jarvis\x00.json"}, "absolute"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := serveCommand(io.Discard, nil, tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("args=%v: got %v, want error containing %q", tc.args, err, tc.want)
			}
		})
	}
}
