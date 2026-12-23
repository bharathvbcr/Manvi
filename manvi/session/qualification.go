package session

import (
	"slices"
	"strings"
)

// QualificationKind classifies why an allowed tool call or turn summary was
// qualified (allowed, but not on the rules alone).
type QualificationKind string

const (
	// QualificationPosture marks a call allowed by a relaxed mode the user chose
	// themselves, with no grant, no hard rule and no unexpected degraded checks.
	QualificationPosture QualificationKind = "posture"
	// QualificationGrant marks a call allowed via an explicit human or agent
	// grant override (or runtime scope widening).
	QualificationGrant QualificationKind = "grant"
	// QualificationDegraded marks a call where an unexpected check could not
	// run (any degraded note other than the standing yolo hard-rules-disabled
	// marker).
	QualificationDegraded QualificationKind = "degraded"
	// QualificationHardRule marks a call a hard rule objected to and a mode let
	// through. No grant can clear such a rule, so it is never routine.
	QualificationHardRule QualificationKind = "hard_rule"
)

const hardRulesDisabledCheck = "policy.hard_rules.disabled"

// IsOnlyHardRulesDisabled reports whether degraded consists solely of the
// standing yolo-posture hard-rules-disabled marker.
func IsOnlyHardRulesDisabled(degraded []string) bool {
	if len(degraded) == 0 {
		return false
	}
	for _, item := range degraded {
		if strings.TrimSpace(item) != hardRulesDisabledCheck {
			return false
		}
	}
	return true
}

// IsHardRule reports whether severity names a hard rule. A call with several
// targets lists the severity of each.
func IsHardRule(severity string) bool {
	return slices.Contains(strings.Split(severity, ", "), "hard")
}

// chosenModeSuffixes end a demotion whose mode the user picked. "default" is
// nobody's choice, and "config" is the repository's own file. Yolo is always
// chosen: it is not the default, and that file may only tighten the rules.
var chosenModeSuffixes = []string{"(env)", "(override)", "/env)", "/override)", "(harness.posture=yolo)"}

func isChosenMode(demoted string) bool {
	for part := range strings.SplitSeq(demoted, ", ") {
		if !slices.ContainsFunc(chosenModeSuffixes, func(suffix string) bool { return strings.HasSuffix(part, suffix) }) {
			return false
		}
	}
	return true
}

// ClassifyQualification determines the semantic QualificationKind for a
// qualified call from its policy qualification fields. A hard rule comes first,
// then unexpected degraded checks, then grants and widenings, then a mode the
// user chose. Anything else has no kind, and faces must keep showing it.
func ClassifyQualification(severity, demoted, widened, grantID string, hasGrants bool, degraded []string) QualificationKind {
	hardRulesOff := IsOnlyHardRulesDisabled(degraded)
	switch {
	case IsHardRule(severity):
		return QualificationHardRule
	case len(degraded) > 0 && !hardRulesOff:
		return QualificationDegraded
	case grantID != "" || hasGrants || widened != "":
		return QualificationGrant
	case demoted != "" && isChosenMode(demoted), demoted == "" && hardRulesOff:
		return QualificationPosture
	}
	return ""
}
