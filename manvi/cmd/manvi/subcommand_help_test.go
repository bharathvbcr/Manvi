package main

import (
	"bytes"
	"strings"
	"testing"
)

// TestEveryCommandAnswersHelp. The usage text promises that '--help' after any
// command is a help request; most commands parsed it as an argument instead —
// 'check --help' evaluated a write to a file named --help, 'watch --help'
// started watching, and the rest refused it as an unknown option.
func TestEveryCommandAnswersHelp(t *testing.T) {
	for _, cmd := range []string{
		// tools is absent on purpose: hosts parse its stdout, so it refuses
		// --help like any other non---json argument (adv_b25_tools_test.go).
		"doctor", "gusset-check", "lease", "check", "allow", "tool",
		"providers", "agents", "budget", "tiers", "local", "pull", "push",
		"issues", "watch", "tui", "map", "probe", "logo", "version",
		"demo",
	} {
		for _, flag := range []string{"--help", "-h"} {
			var out, notes bytes.Buffer
			if err := run(&out, &notes, []string{cmd, flag}); err != nil {
				t.Errorf("manvi %s %s: %v", cmd, flag, err)
				continue
			}
			got := out.String()
			if !strings.Contains(got, "manvi "+cmd) {
				t.Errorf("manvi %s %s printed no usage for it:\n%s", cmd, flag, got)
			}
			if strings.Contains(got, "ALLOW") || strings.Contains(got, "posture") {
				t.Errorf("manvi %s %s ran the command instead of describing it:\n%s", cmd, flag, got)
			}
		}
	}
}
