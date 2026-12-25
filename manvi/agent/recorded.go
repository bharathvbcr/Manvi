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
// calls that could not be read, what the adapter compensated for, whether
// history overflowed, and, in a log that records it, how the turn ended.
// Everything else is left zero, which here means "not recorded" and not "did not
// happen".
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
		case session.StepStart:
			out.Steps++
		case session.TurnEnd:
			var d session.TurnEndData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				continue // no payload, or RecordedFailure reports it
			}
			out.StopReason, out.FinalTruncated, out.FinalEmpty = d.StopReason, d.FinalTruncated, d.FinalEmpty
			out.TruncatedBySteps, out.WroteTruncated, out.BouncesExhausted = d.TruncatedBySteps, d.WroteTruncated, d.BouncesExhausted
		}
	}
	return out
}

// RecordedFailure is why a finished turn did not run to its end, as a class (see
// session.TurnEndData), or the zero value when it did. unknown is true when the
// log predates that record and shows only that the turn's last request got no
// response.
func RecordedFailure(turn []session.Event) (end session.TurnEndData, unknown bool) {
	for _, e := range turn {
		switch e.Type {
		case session.StepEnd:
			var d session.StepEndData
			unknown = len(e.Data) > 0 && json.Unmarshal(e.Data, &d) == nil && d.NoResponse
		case session.TurnEnd:
			var d session.TurnEndData
			if len(e.Data) == 0 {
				continue
			}
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return session.TurnEndData{Failure: session.TurnFailedOther}, false
			}
			return session.TurnEndData{Failure: d.Failure, HTTPStatus: d.HTTPStatus}, false
		}
	}
	return session.TurnEndData{}, unknown
}
