package agent

import (
	"encoding/json"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// unreadableVerdict stands for a verify/report that names no verdict or cannot
// be decoded. It is no verdict this package defines, so every reader treats it
// as unverified: SensorNone would say that no check was owed.
const unreadableVerdict SensorVerdict = "unreadable"

// RecordedOutcome is as much of a finished turn's Outcome as its log events say:
// the last end-of-turn verdict and how often the turn was sent back, the tool
// calls that could not be read, what the adapter compensated for, and whether
// history overflowed. Everything else is left zero, which here means "not
// recorded" and not "did not happen".
//
// It exists for a session opened again later, whose Outcome went with the
// process that ran it.
func RecordedOutcome(turn []session.Event) Outcome {
	var out Outcome
	for _, e := range turn {
		switch e.Type {
		case session.VerifyReport:
			var d session.VerifyReportData
			if err := json.Unmarshal(e.Data, &d); err != nil || d.Verdict == "" {
				out.Sensor = unreadableVerdict
				continue
			}
			out.Sensor, out.Bounces = SensorVerdict(d.Verdict), d.Bounce
		case session.MalformedToolCall:
			out.Malformed++
		case session.MalformedRecovery:
			var d session.MalformedRecoveryData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				continue
			}
			switch d.Action {
			case malformedActionExhausted:
				out.MalformedExhausted, out.MalformedExhaustedReason = true, d.Reason
				// A call refused for its arguments leaves no record of its own.
				out.Malformed = max(out.Malformed, d.Total)
			case malformedActionNarrow:
				out.ToolSurfaceNarrowed = true
			}
		case session.DecodingCompensated:
			var d session.DecodingData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				continue
			}
			out.Decoding = mergeDecoding(out.Decoding, llm.DecodingReport{
				FallbackFormat:          d.FallbackFormat,
				ReasoningReclassified:   d.ReasoningReclassified,
				PrefillDisproved:        d.PrefillDisproved,
				ArgumentsRepaired:       d.ArgumentsRepaired,
				DuplicateIDsRefused:     d.DuplicateIDsRefused,
				ConstrainedToolsSkipped: d.ConstrainedToolsSkipped,
				ResponseFormatOmitted:   d.ResponseFormatOmitted,
				UnknownKinds:            d.UnknownKinds,
				UnknownKindsMore:        d.UnknownKindsMore,
			})
		case session.ContextOverflow:
			out.ContextOverflowed = true
		}
	}
	return out
}
