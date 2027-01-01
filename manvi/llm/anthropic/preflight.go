package anthropic

import (
	"encoding/json"
	"net/http"

	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// preflightStream is transport.PreflightStream. It is a variable only so a test
// can see the wait this adapter hands it: a pin on the constants alone leaves
// the adapter free to pass something else.
var preflightStream = transport.PreflightStream

// preflight judges the opening of a 200 streaming response.
//
// The streaming documentation says the API "may occasionally send errors in
// the event stream. For example, during periods of high usage, you may receive
// an overloaded_error, which would normally correspond to an HTTP 529 in a
// non-streaming context", and shows it as `event: error` with
// `{"type":"error","error":{"type":"overloaded_error",...}}`. A 529 is retried
// by the transport; the same condition in this form was a plain, permanent
// error. It is retried here for the same reason, and only while nothing but
// message_start and ping has arrived — the first content_block_* event ends the
// inspection, so an error after content has been emitted is never retried.
//
// The wait is the 15-minute first-token budget even though this is a hosted
// endpoint; see transport.FirstTokenBudget for why a shorter bound is not
// supported by anything measured here.
func preflight(resp *http.Response) (transport.StreamAccepted, *transport.Error) {
	return preflightStream(resp, Name, transport.FirstTokenBudget(transport.DefaultHostedStallTimeout), judgeFrame)
}

// judgeFrame classifies one opening frame.
func judgeFrame(frame string) (preamble bool, failure *transport.Error) {
	name, data := transport.FrameFields(frame)
	if name == "" && data == "" {
		return true, nil // a comment-only keep-alive
	}
	var ev struct {
		Type  string `json:"type"`
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	// An undecodable frame is not judged here: the decoder reports it, and
	// inspection stops because it cannot say whether content has begun.
	if json.Unmarshal([]byte(data), &ev) != nil {
		return false, nil //nolint:nilerr // the decoder reports it; see above
	}
	kind := ev.Type
	if kind == "" {
		kind = name
	}
	if kind == EventError || name == EventError || ev.Error != nil {
		if ev.Error != nil {
			return false, streamErrorFailure(ev.Error.Type, ev.Error.Message)
		}
		return false, streamErrorFailure("", "")
	}
	return kind == EventMessageStart || kind == EventPing, nil
}

// streamErrorFailure classifies an Anthropic SSE error frame into a typed
// in-stream *transport.Error. Used by both preflight and post-preflight stream
// decoding so transient overloads and permanent refusals (including
// context-length overflows) carry identical classification.
func streamErrorFailure(errType, errMsg string) *transport.Error {
	message := "unspecified"
	retryable := false
	if errType != "" || errMsg != "" {
		message = errType + ": " + errMsg
		retryable = retryableErrorType(errType)
	}
	return transport.StreamFailure(Name, "stream error: "+message, 0, retryable)
}

// retryableErrorType reports whether an in-stream error type is a transient
// service condition. overloaded_error is the documented 529 and api_error the
// documented 500, both of which the transport retries when they arrive as
// statuses. Every other type — invalid_request_error, authentication_error,
// permission_error, not_found_error, request_too_large, rate_limit_error — is
// treated as permanent: this is the narrow reading, and an unknown type fails
// closed rather than being retried.
func retryableErrorType(t string) bool { return t == "overloaded_error" || t == "api_error" }
