// Package serve exposes the harness's local-LLM and policy planes to a host
// process over stdio, so a host that is not written in Go can use them without
// a cgo boundary or a second implementation.
//
// The wire is NDJSON: one JSON object per line, in both directions. It is the
// shape the harness already uses to reach dcstore, dcverify and devmap —
// single JSON objects per call — and it carries exactly two kinds of line:
//
//	{"id":"7","op":"policy.check.file","params":{…}}   host → harness  (request)
//	{"id":"7","ok":true,"result":{…}}                  harness → host  (response)
//
// There is deliberately no streaming line. The chat plane is advisory and does
// not make the model call (see chat.go): the host owns the HTTP request and
// therefore owns the token stream, so nothing here has partial output to
// forward. An earlier draft of this package described a third "event" line and
// shipped the type for it; nothing ever emitted one, and a documented
// capability that does not exist is worse than an absent one — a host would
// have written a decoder branch it could never exercise. Both are gone.
//
// Every line carries the id of the request it belongs to, so a host may have
// several calls outstanding. Exactly one line is written per request and it is
// the response, so a host that has seen it can free the correlation entry.
//
// Two properties of this protocol are load-bearing, and both exist because the
// host is a GUI that must stay responsive:
//
//   - Errors are values, not stream terminations. A failed request is a line
//     with ok:false, and the connection stays up. A sidecar that exited on a
//     bad request would take every other in-flight call down with it.
//   - Unknown fields are ignored rather than refused, in both directions. The
//     host and the harness are versioned and shipped separately, so a newer
//     harness must not break an older host by adding a result field.
package serve

// maxTokenCount bounds every token count a host may state.
//
// The published windows of the largest models are single-digit millions, so
// 2^24 leaves better than an order of magnitude of headroom over anything that
// can be served. It exists because the numbers on this wire are arithmetic
// inputs, not opaque values: a window near math.MaxInt64 overflows the budget
// arithmetic downstream, and an overflowed budget does not look wrong — it
// reports a plausible-looking token count that is simply not 70% of the
// threshold it claims to be under. A ceiling here is what keeps that number
// from having to be trusted.
//
// Crossing it is refused rather than clamped. A silently clamped window is a
// plan for a model the host does not have, delivered as if it were a plan for
// the one it does; the host has no way to tell the two apart, which is exactly
// the confusion the whole capability plane exists to remove.
const maxTokenCount = 1 << 24

// checkTokenCount refuses a token count the arithmetic cannot honour.
func checkTokenCount(field string, value int) *Error {
	if value < 0 {
		return badRequest(
			"%s is negative (%d); a negative count subtracts in the wrong direction "+
				"and would raise the compaction threshold above the window it is meant to fit inside",
			field, value)
	}
	if value > maxTokenCount {
		return badRequest(
			"%s is %d, past the %d-token ceiling this wire accepts; "+
				"it is refused rather than clamped, because a plan computed for a window "+
				"the model does not have is indistinguishable from one that fits",
			field, value, maxTokenCount)
	}
	return nil
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// HelloParams is what the host declares about itself.
type HelloParams struct {
	// Protocol is the version the host was built against.
	Protocol int `json:"protocol"`
	// Host names the calling program, for diagnostics only.
	Host string `json:"host,omitempty"`
}

// HelloResult is what the harness declares back.
type HelloResult struct {
	Protocol int `json:"protocol"`
	// Ops lists the operations this build serves, so a host can degrade
	// gracefully rather than discovering an unimplemented op mid-turn.
	Ops []string `json:"ops"`
	// Posture names how taskless policy decisions are resolved. See Posture.
	Posture string `json:"posture"`
	// ManagedProviders names the coding agents this build has a managed
	// adapter for. Ops alone cannot answer that: `work.runs.managed.prepare`
	// is registered whenever a ManagedRunner exists, so a codex-only build and
	// a codex+claude build advertise exactly the same operation and are
	// indistinguishable on the wire. A host that could not tell them apart
	// offers the lane, takes the repository's run slot, and only then dies on
	// a refusal phrased for whichever providers that build happened to know.
	//
	// Absent is not empty. A build that predates this field omits the key, and
	// a host must read that as "this harness did not say" — never as "it has
	// no adapters" — because a check that could not run must not report what a
	// check that ran would have. The key is present whenever a managed lane
	// exists at all, and `ManagedProviders` is never an empty slice, so absent
	// and "said none" do not collide in practice.
	ManagedProviders []string `json:"managed_providers,omitempty"`
	// OpLimits says, per served op, which lane runs it and how long the server
	// lets one request take, so a host sizes its client timeouts from the
	// server instead of a table of its own that drifts. A host's timeout should
	// be DeadlineMS plus a margin for the wire. Absent means this harness did
	// not say (a build that predates the field): the host keeps its own table
	// and should say so. An op answered inline has Lane "inline" and no
	// deadline (DeadlineMS 0): the server never holds it.
	OpLimits map[string]OpLimit `json:"op_limits,omitempty"`
	// WithholdsProviderCredentials and WithheldProviderEnv repeat, from the
	// running process, what `manvi version --json` promised before it
	// started: which provider credentials no child of this harness inherits
	// (see childenv.Capability). Absent means a build that predates them,
	// which does not withhold them.
	WithholdsProviderCredentials bool     `json:"withholds_provider_credentials"`
	WithheldProviderEnv          []string `json:"withheld_provider_env"`
}

// OpLimit is one op's lane and server-side deadline.
type OpLimit struct {
	Lane       string `json:"lane"`
	DeadlineMS int64  `json:"deadline_ms"`
}
