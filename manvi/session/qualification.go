package session

import "strings"

// QualificationKind classifies why an allowed tool call or turn summary was
// qualified (allowed, but not on the rules alone).
type QualificationKind string

const (
	// QualificationPosture marks a standing posture demotion (such as dev
	// advisory mode or yolo hard-rules-disabled) with no grant and no
	// unexpected degraded checks.
	QualificationPosture QualificationKind = "posture"
	// QualificationGrant marks a call allowed via an explicit human or agent
	// grant override (or runtime scope widening).
	QualificationGrant QualificationKind = "grant"
	// QualificationDegraded marks a call where an unexpected check could not
	// run (any degraded note other than the standing yolo hard-rules-disabled
	// marker).
	QualificationDegraded QualificationKind = "degraded"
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

// ClassifyQualification determines the semantic QualificationKind for a
// qualified call from its policy qualification fields. Unexpected degraded
// checks take precedence over grants/widenings, which take precedence over
// standing posture demotions.
func ClassifyQualification(demoted, widened, grantID string, hasGrants bool, degraded []string) QualificationKind {
	if len(degraded) > 0 && !IsOnlyHardRulesDisabled(degraded) {
		return QualificationDegraded
	}
	if grantID != "" || hasGrants || widened != "" {
		return QualificationGrant
	}
	if demoted != "" || IsOnlyHardRulesDisabled(degraded) {
		return QualificationPosture
	}
	return ""
}
