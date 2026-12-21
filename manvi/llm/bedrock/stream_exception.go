package bedrock

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// maxExceptionText bounds how much of an exception frame's payload is quoted
// in the error; Bedrock's are a one-line JSON message.
const maxExceptionText = 2 << 10

// transientStreamExceptions maps the exception types Bedrock sends inside an
// accepted stream that a fresh attempt can succeed past, to the status the same
// condition carries as an HTTP response. AWS documents each as transient and
// to be retried with backoff: capacity (503), throttling (429), an internal
// error (500), and a failure while the model streamed. Any other type
// (validationException, an unknown or missing type) is the request's own
// fault and stays fatal.
var transientStreamExceptions = map[string]int{
	"serviceUnavailableException": http.StatusServiceUnavailable,
	"throttlingException":         http.StatusTooManyRequests,
	"internalServerException":     http.StatusInternalServerError,
	"modelStreamErrorException":   0,
}

// streamException types an exception frame from a Converse or InvokeModel
// response stream through transport.StreamFailure, as every other adapter
// types its in-stream failures. That is what the agent loop reads to retry a
// step before its message is committed; a plain error ended the turn on the
// first passing 503.
func streamException(api string, headers map[string]string, payload []byte) *transport.Error {
	exType := headers[":exception-type"]
	if exType == "" {
		exType = "unknownException"
	}
	text := strings.TrimSpace(string(payload))
	if len(text) > maxExceptionText {
		text = text[:maxExceptionText] + "…"
	}
	status, retryable := transientStreamExceptions[exType]
	return transport.StreamFailure(Name, fmt.Sprintf("%s exception %s: %s", api, exType, text), status, retryable)
}
