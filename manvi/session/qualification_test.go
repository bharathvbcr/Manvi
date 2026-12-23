package session

import "testing"

func TestClassifyQualification(t *testing.T) {
	off := []string{hardRulesDisabledCheck}
	for _, tc := range []struct {
		name                                string
		severity, demoted, widened, grantID string
		degraded                            []string
		want                                QualificationKind
	}{
		{name: "dev, chosen on the command line", severity: "soft", demoted: "policy.command.mode=advisory (harness.posture=dev/override)", want: QualificationPosture},
		{name: "dev, chosen in the environment", severity: "soft", demoted: "policy.command.mode=advisory (harness.posture=dev/env)", want: QualificationPosture},
		{name: "a gate mode set by itself", severity: "soft", demoted: "policy.file.mode=off (env)", want: QualificationPosture},
		{name: "two chosen demotions", severity: "soft", demoted: "policy.file.mode=off (env), policy.command.mode=off (override)", want: QualificationPosture},
		{name: "yolo, hard rule", severity: "hard", demoted: "policy.hard_rules=false (harness.posture=yolo)", degraded: off, want: QualificationHardRule},
		{name: "hard among several", severity: "soft, hard", demoted: "policy.command.mode=off (harness.posture=yolo/env)", want: QualificationHardRule},
		{name: "hard and a check missing", severity: "hard", demoted: "policy.hard_rules=false (harness.posture=yolo)", degraded: []string{hardRulesDisabledCheck, "secret_scan"}, want: QualificationHardRule},
		{name: "hard and a grant", severity: "hard", grantID: "G-1", want: QualificationHardRule},
		{name: "a check missing", severity: "soft", demoted: "policy.command.mode=off (env)", degraded: []string{"secret_scan"}, want: QualificationDegraded},
		{name: "a grant", severity: "soft", grantID: "G-1", degraded: off, want: QualificationGrant},
		{name: "a widening", widened: "scope", want: QualificationGrant},
		// Not the user's own choice, or not known to be: no kind, so it stays visible.
		{name: "yolo, soft rule", severity: "soft", demoted: "policy.command.mode=off (harness.posture=yolo/override)", degraded: off},
		{name: "yolo, nothing objected", degraded: off},
		{name: "dev chosen, hard rules switched off", severity: "soft", demoted: "policy.command.mode=advisory (harness.posture=dev/env)", degraded: off},
		{name: "dev by default", severity: "soft", demoted: "policy.command.mode=advisory (harness.posture=dev/default)"},
		{name: "dev from a file the repository may hold", severity: "soft", demoted: "policy.command.mode=advisory (harness.posture=dev/config)"},
		{name: "one chosen, one by default", severity: "soft", demoted: "policy.file.mode=off (env), policy.command.mode=advisory (harness.posture=dev/default)"},
		{name: "a host action", severity: "soft", demoted: "host action: landing"},
		{name: "nothing known"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyQualification(tc.severity, tc.demoted, tc.widened, tc.grantID, false, tc.degraded); got != tc.want {
				t.Errorf("kind = %q, want %q", got, tc.want)
			}
		})
	}
}
