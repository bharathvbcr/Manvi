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
//   - Responses always ignore unknown fields, and requests ignore unknown
//     fields by default within protocol 1 so hosts and harness can upgrade
//     independently. Narrow security-sensitive exceptions (such as
//     harness.resolve and the nested harness object in
//     work.runs.managed.prepare) fail closed on unknown fields, are advertised
//     in hello.strict_ops, and are published in contracts/serve.ops.schema.json.
package serve

import "encoding/json"

// ProtocolVersion is the wire contract's version.
//
// It is major-only on purpose: additive changes (a new op, a new result field)
// do not move it, because hosts ignore unknown response fields. It moves when
// an existing field changes meaning, which is the only case a host cannot
// absorb silently — and the case where continuing to talk is worse than
// refusing to.
//
// MinProtocolVersion and MaxProtocolVersion bound the inclusive range of
// protocol versions this harness can negotiate during hello.
const (
	MinProtocolVersion = 1
	MaxProtocolVersion = 1
	ProtocolVersion    = MaxProtocolVersion
)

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

// Request is one call from the host.
type Request struct {
	// ID correlates the response with this call. The host chooses it; the
	// harness only echoes it. An empty ID is refused, because a response the
	// host cannot route is indistinguishable from a hang.
	ID string `json:"id"`
	// Op names the operation. See the Op* constants.
	Op string `json:"op"`
	// Params is the operation's argument object, decoded by the handler.
	Params json.RawMessage `json:"params,omitempty"`
}

// Response is the single terminal line for a request.
type Response struct {
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// Error is a failure the host can branch on.
//
// Code is the part a host should switch on and Message the part it should
// show. They are separate because the host renders in a GUI: a message that
// has to be pattern-matched to be understood forces the host to depend on
// wording, and wording is the thing most likely to be improved later.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Retryable reports whether reissuing the identical request could
	// plausibly succeed. It is stated rather than inferred from the code so
	// that a host does not have to maintain its own list of which transport
	// failures are transient — that list is exactly the thing that goes stale.
	Retryable bool `json:"retryable,omitempty"`
	// Reason is an optional machine-readable snake_case sub-reason that
	// distinguishes specific refusal causes sharing a canonical error code
	// (such as E_BUSY, E_CLOSED, E_DEPENDENCY, or E_BUDGET_REFUSED) without
	// parsing Message.
	Reason string `json:"reason,omitempty"`
	// RetryAfterMs is an optional advisory backoff in milliseconds for
	// retryable refusals. Non-retryable refusals omit this field.
	RetryAfterMs int `json:"retry_after_ms,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Machine-readable sub-reasons populated in Error.Reason for E_BUSY, E_CLOSED,
// E_DEPENDENCY, and E_BUDGET_REFUSED refusals.
const (
	// E_BUSY sub-reasons.
	ReasonLaneQueueFull         = "lane_queue_full"
	ReasonHostPressureSevere    = "host_pressure_severe"
	ReasonHostSensorUnavailable = "host_sensor_unavailable"
	ReasonMemguardPressure      = "memguard_pressure"
	ReasonMemguardSwap          = "memguard_swap"
	ReasonSessionCapReached     = "session_cap_reached"
	ReasonMaviCapReached        = "mavi_cap_reached"
	ReasonAssistCapReached      = "assist_cap_reached"
	ReasonQueuePaused           = "queue_paused"
	ReasonScanRootBusy          = "scan_root_busy"
	ReasonScanCapReached        = "scan_cap_reached"
	ReasonVerifyCapReached      = "verify_cap_reached"

	// E_DEPENDENCY sub-reasons.
	ReasonMemguardSchemaMismatch = "memguard_schema_mismatch"

	// E_CLOSED sub-reasons.
	ReasonRunnerClosed        = "runner_closed"
	ReasonPressureHoldExpired = "pressure_hold_expired"

	// E_BUDGET_REFUSED sub-reasons.
	ReasonBudgetKeyUnavailable    = "budget_key_unavailable"
	ReasonBudgetKeyUnconfigured   = "budget_key_unconfigured"
	ReasonBudgetEnvelopeMissing   = "budget_envelope_missing"
	ReasonBudgetEnvelopeExpired   = "budget_envelope_expired"
	ReasonBudgetEnvelopeInvalid   = "budget_envelope_invalid"
	ReasonBudgetTaskMismatch      = "budget_task_mismatch"
	ReasonBudgetSpawnCeiling      = "budget_spawn_ceiling"
	ReasonBudgetVerifyCeiling     = "budget_verification_ceiling"
	ReasonBudgetUSDCeiling        = "budget_usd_ceiling"
	ReasonBudgetCreditAuthFailed  = "budget_credit_auth_failed"
	ReasonBudgetCreditDenied      = "budget_credit_denied"
	ReasonBudgetCreditUSDCeiling  = "budget_credit_usd_ceiling"
	ReasonBudgetAttenuationFailed = "budget_attenuation_failed"
)

// Bounded advisory backoff hints (milliseconds) attached to retryable E_BUSY
// refusals.
const (
	retryAfterLaneBusyMs   = 250
	retryAfterAssistCapMs  = 1000
	retryAfterSessionCapMs = 2000
	retryAfterScanCapMs    = 2000
	retryAfterPressureMs   = 5000
)

// Error codes. A host may encounter a code it does not know — the set grows —
// so an unrecognised code must be handled as a generic failure rather than as
// a protocol violation.
const (
	// ErrBadRequest is a malformed line, an unknown op, or params that do not
	// decode. It is never retryable: the same bytes fail the same way.
	ErrBadRequest = "E_BAD_REQUEST"
	// ErrUnreachable is a server the harness could not reach.
	ErrUnreachable = "E_UNREACHABLE"
	// ErrNotServed is a model the server answered about and does not serve.
	// Distinct from ErrUnreachable because the remedies differ: one is a
	// process to start, the other a model to pull or a name to correct.
	ErrNotServed = "E_NOT_SERVED"
	// ErrTooLarge is a request line past the wire cap. The session survives
	// it; the remedy is a smaller request — fewer messages, or compaction.
	ErrTooLarge = "E_TOO_LARGE"
	// ErrInternal is a defect in the harness rather than in the request.
	ErrInternal = "E_INTERNAL"
	// ErrDependency means a configured local service was unavailable or its
	// advertised contract was incompatible with this build.
	ErrDependency = "E_DEPENDENCY"
	// ErrBusy means the target lane, capacity cap, host/memory pressure gate,
	// or paused queue refused the request. Callers should inspect Retryable,
	// Reason, and RetryAfterMs to decide whether to back off and retry or take
	// a remedial action (such as resuming a paused continuation queue).
	ErrBusy = "E_BUSY"
	// ErrControllerBusy means a socket-served `manvi serve` already has a
	// controlling client and this connection is not it. Retryable: the slot frees
	// when that client disconnects, and serve.takeover replaces it on purpose.
	ErrControllerBusy = "E_CONTROLLER_BUSY"
	// ErrCancelled means the host cancelled this request with serve.cancel
	// before it finished.
	ErrCancelled = "E_CANCELLED"
	// ErrSignatureInvalid means cryptographic verification (such as an org
	// policy bundle Ed25519 signature or SHA-256 digest) failed. Never retryable
	// with the same bytes; enforcement fails closed.
	ErrSignatureInvalid = "E_SIGNATURE_INVALID"
	// ErrClosed means the target workbench worker or subsystem has been closed
	// and will not accept further work.
	ErrClosed = "E_CLOSED"
	// ErrNotFound means the requested workbench record or resource does not exist.
	ErrNotFound = "E_NOT_FOUND"
	// ErrRequestConflict means an idempotency key or request_id was reused with
	// conflicting parameters.
	ErrRequestConflict = "E_REQUEST_CONFLICT"
	// ErrRevisionConflict means the target record's revision changed since the
	// caller read it (optimistic concurrency conflict).
	ErrRevisionConflict = "E_REVISION_CONFLICT"
	// ErrUnavailable means a required workbench resource or backing service is
	// transiently unavailable. Retryable.
	ErrUnavailable = "E_UNAVAILABLE"
	// ErrUnreadableRemainder means a paged workbench listing could not read the
	// remaining records needed to complete the operation.
	ErrUnreadableRemainder = "E_UNREADABLE_REMAINDER"
	// ErrBudgetRefused means a capability budget envelope or credit
	// authorization refused the operation.
	ErrBudgetRefused = "E_BUDGET_REFUSED"
	// ErrStoreError means a backing profile store read or write failed.
	ErrStoreError = "E_STORE_ERROR"
)

// Operations.
const (
	// OpHello negotiates the protocol version and reports what the harness can
	// do. A host should call it first and refuse to proceed on a major
	// mismatch, because the alternative is discovering the mismatch as a
	// mis-decoded policy decision.
	OpHello = "hello"
	// OpPolicyCheckFile evaluates one file write against the write gate.
	OpPolicyCheckFile = "policy.check.file"
	// OpPolicyCheckCommand evaluates one shell command against the command gate.
	OpPolicyCheckCommand = "policy.check.command"
	// OpGovernanceStatus reports the server's authoritative governance summary
	// (posture tier, strictness, weakened flags, degraded checks, active grants).
	OpGovernanceStatus = "governance.status"
	// OpPolicyBundleVerifyAndApply verifies an org-signed policy bundle against
	// a host-supplied pinned Ed25519 verifying key and applies its rules in
	// memory for this serve session (GAP-LABS-BUNDLE-01).
	OpPolicyBundleVerifyAndApply = "policy.bundle.verify_and_apply"
	// OpCapabilityProbe reports a model's discovered dimensions and their
	// provenance.
	OpCapabilityProbe = "capability.probe"
	// OpLocalScan lists the model servers running on this machine.
	OpLocalScan = "local.scan"
	// OpChatPrepare plans what to shorten before a request goes out.
	OpChatPrepare = "chat.prepare"
	// OpChatSettle reads a finished reply: reasoning, tool calls the server
	// did not parse, and truncation.
	OpChatSettle = "chat.settle"
	// OpChatForget drops a conversation's chat state.
	OpChatForget = "chat.forget"
	// OpScanGaps claims a repository gap scan and answers at once; OpScanGet
	// reads its proposals and coverage; OpScanCancel stops it.
	OpScanGaps   = "work.scan.gaps"
	OpScanGet    = "work.scan.get"
	OpScanCancel = "work.scan.cancel"
	// OpServeStatus, OpServeState, OpServeStopAll and OpServeTakeover belong to
	// a server that outlives its host (`manvi serve --listen`): who it is and
	// what it is running, a unified runtime state snapshot, an explicit stop of
	// every managed job, and the one rule by which a second client replaces the
	// first. See control.go and socket.go.
	OpServeStatus   = "serve.status"
	OpServeState    = "serve.state"
	OpServeStopAll  = "serve.stop_all"
	OpServeTakeover = "serve.takeover"
	// OpServeCancel cancels an in-flight or queued lane request by its wire id.
	OpServeCancel = "serve.cancel"
	// OpHostResourcesStatus returns the embedded host resource steward's cached
	// CPU load, memory, swap, free disk space, tier, and missing-sensor snapshot
	// inline without blocking the read loop.
	OpHostResourcesStatus = "host.resources.status"
	// OpHostResourcesDirectives returns the embedded host resource steward's
	// active tier, directive codes, and concurrency throttle hints inline.
	OpHostResourcesDirectives = "host.resources.directives"
	// OpSessionScheduleCreate persists and registers a scheduled session wake-up
	// in sessions.sqlite and wakes the daemon timer loop.
	OpSessionScheduleCreate = "session.schedule.create"
	// OpSessionScheduleList returns scheduled session wake-ups from sessions.sqlite.
	OpSessionScheduleList = "session.schedule.list"
	// OpSessionScheduleCancel cancels a pending or active scheduled session wake-up
	// atomically in sessions.sqlite and in the daemon timer loop.
	OpSessionScheduleCancel = "session.schedule.cancel"
	// OpSessionApprovalsList returns approval requests currently parked by
	// unattended scheduled session turns awaiting an attached operator.
	OpSessionApprovalsList = "session.approvals.list"
	// OpSessionApprovalsDecide delivers an operator's allow/deny decision to a
	// parked scheduled session approval request.
	OpSessionApprovalsDecide = "session.approvals.decide"
)

// ServeCancelParams is serve.cancel's request.
type ServeCancelParams struct {
	// ID is the wire id of the in-flight or queued lane request to cancel.
	ID string `json:"id"`
}

// ServeCancelResult is serve.cancel's answer.
type ServeCancelResult struct {
	// ID echoes the requested wire id.
	ID string `json:"id"`
	// Cancelled reports whether a matching lane request was found and cancelled.
	Cancelled bool `json:"cancelled"`
}

// HelloParams is what the host declares about itself.
type HelloParams struct {
	// Protocol is the version the host was built against. Required and positive.
	Protocol int `json:"protocol"`
	// MinProtocol and MaxProtocol optionally declare the inclusive protocol
	// version range the host supports for version negotiation. When omitted,
	// only Protocol is negotiated.
	MinProtocol int `json:"min_protocol,omitempty"`
	MaxProtocol int `json:"max_protocol,omitempty"`
	// Host names the calling program, for diagnostics only.
	Host string `json:"host,omitempty"`
	// BudgetAuthority declares that the host serves budget.* reverse RPCs on
	// this channel for pre-flight spend authorization and settlement.
	BudgetAuthority bool `json:"budget_authority,omitempty"`
}

// HelloResult is what the harness declares back.
type HelloResult struct {
	Protocol int `json:"protocol"`
	// MinProtocol and MaxProtocol advertise the inclusive protocol version
	// range this harness supports. Optional so hosts built before negotiation
	// ignore them and newer hosts can detect older builds that omit them.
	MinProtocol int `json:"min_protocol,omitempty"`
	MaxProtocol int `json:"max_protocol,omitempty"`
	// Ops lists the operations this build serves, so a host can degrade
	// gracefully rather than discovering an unimplemented op mid-turn.
	Ops []string `json:"ops"`
	// Posture names how taskless policy decisions are resolved. See Posture.
	Posture string `json:"posture"`
	// HardRules reports whether the hard policy rungs (credential paths,
	// restricted paths, repository boundary, git safety) are enforced by this
	// server process. Detached socket clients cannot see the startup stderr
	// warning when hard rules are disabled, so hello states it on the wire.
	// Pointer with omitempty keeps explicit false on the wire while remaining
	// optional in protocol 1.
	HardRules *bool `json:"hard_rules,omitempty"`
	// HardRulesOrigin records where HardRules came from (for example "default",
	// "env", or a yolo posture origin from flags.EffectiveHardRules). Empty when
	// an in-process embedder did not supply an origin.
	HardRulesOrigin string `json:"hard_rules_origin,omitempty"`
	// AllowNeighbors reports whether policy.scope.allow_neighbors is enabled.
	// Pointer with omitempty keeps explicit false on the wire while remaining
	// optional in protocol 1.
	AllowNeighbors *bool `json:"allow_neighbors,omitempty"`
	// AllowSameDir reports whether policy.scope.allow_same_dir is enabled.
	// Pointer with omitempty keeps explicit false on the wire while remaining
	// optional in protocol 1.
	AllowSameDir *bool `json:"allow_same_dir,omitempty"`
	// CommandAllowlistDefault reports how policy.check.command handles unlisted
	// commands when enforce_allowlist is not set: "demote" under PostureHost and
	// "enforce" under PostureDevCouncil.
	CommandAllowlistDefault string `json:"command_allowlist_default,omitempty"`
	// ContractPackageVersion is the pinned @bharathvbcr/shared-contracts
	// package version embedded in this binary at build time. Absent on older
	// builds that predate versioned contract handshakes.
	ContractPackageVersion string `json:"contract_package_version,omitempty"`
	// ContractManifestDigest is the SHA-256 digest of the pinned shared
	// contracts manifest embedded in this binary at build time. Absent on
	// older builds that predate versioned contract handshakes.
	ContractManifestDigest string `json:"contract_manifest_digest,omitempty"`
	// BudgetRPC reports whether this serve process supports routing hosted
	// provider budget checks over the host RPC channel.
	BudgetRPC bool `json:"budget_rpc,omitempty"`
	// BudgetAuthorityEnforced is the effective host budget authority after this
	// hello was applied, not an echo of the request: true when the process was
	// started with host budget RPC enabled or any hello has claimed
	// budget_authority. It is sticky for the life of the process, so a host
	// that did not claim authority but reads true here must answer budget.*
	// reverse RPCs or its spend is refused. BudgetRPC is capability only.
	BudgetAuthorityEnforced bool `json:"budget_authority_enforced" contract:"optional"`
	// Governance is the authoritative cross-surface governance summary matching
	// tui.Status.StrictSummary, emitted so graphical and terminal surfaces
	// report identical posture tiers, non-strict warnings, and grant counts.
	Governance *GovernanceSummary `json:"governance,omitempty"`
	// ActivePolicyBundle reports metadata for the verified org policy bundle
	// currently active in this serve session, if any. Absent when no bundle is
	// applied (including immediately after attach or detach).
	ActivePolicyBundle *PolicyBundleSummary `json:"active_policy_bundle,omitempty"`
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
	// ManagedCapabilities lists optional supervisor, budget-pool, and host
	// resource steward capabilities supported by this build's managed runner
	// (e.g. "progress_supervisor", "budget_pool", "stall_telemetry",
	// "turn_and_budget_caps", "mavi_session", "mavi_fingerprint",
	// "host_resource_steward").
	// Absent on older builds that predate unified supervision.
	ManagedCapabilities []string `json:"managed_capabilities,omitempty"`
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
	// AssistCallerClasses lists the caller_class values work.assist.complete
	// accepts (e.g. "interactive", "background"). Absent means a build that
	// predates caller_class and rejects unknown fields on work.assist.complete.
	AssistCallerClasses []string `json:"assist_caller_classes,omitempty"`
	// StrictOps lists the served operations that reject unknown top-level
	// request fields instead of ignoring them under protocol 1, populated from
	// the router's registered metadata. Absent means a build that predates this
	// field (or a server with no strict operations configured); hosts must not
	// infer leniency when absent from an older binary.
	StrictOps []string `json:"strict_ops,omitempty"`
	// ContractDigest is the lowercase hex SHA-256 digest of
	// contracts/serve.ops.schema.json compiled into this build. Hosts compare it
	// against their own compiled copy to catch field-level contract drift at
	// handshake time rather than silently mis-decoding responses. Absent on
	// older builds that predate contract digest reporting.
	ContractDigest string `json:"contract_digest,omitempty"`
}

// OpLimit is one op's lane and server-side deadline.
type OpLimit struct {
	Lane       string `json:"lane"`
	DeadlineMS int64  `json:"deadline_ms"`
}

// GovernanceStatusParams configures a read-only governance.status query.
type GovernanceStatusParams struct {
	// Root optionally names the repository root to query active grants for.
	Root string `json:"root,omitempty"`
}

// GovernanceSummary is the authoritative cross-surface governance contract
// emitted by `manvi serve` (in both `hello` and `governance.status`) and
// matching `tui.Status.StrictSummary`.
type GovernanceSummary struct {
	// PostureTier is the canonical enforcement tier: "strict", "dev", or "yolo".
	PostureTier string `json:"posture_tier"`
	// ServePosture is the serve-plane posture: "host" or "devcouncil".
	ServePosture string `json:"serve_posture"`
	// StrictRun is true only when no posture relaxation, weakened flag,
	// degraded check, or active override grant applies.
	StrictRun bool `json:"strict_run"`
	// NonStrictReasons lists the canonical human-readable clauses explaining
	// why StrictRun is false, matching tui.Status.StrictSummary verbatim.
	NonStrictReasons []string `json:"non_strict_reasons"`
	// WeakenedFlags lists safety flags sitting off their safest defaults.
	WeakenedFlags []string `json:"weakened_flags"`
	// DegradedChecks lists checks that could not run in this session.
	DegradedChecks []string `json:"degraded_checks"`
	// ActiveGrantCount is the number of active override grants.
	ActiveGrantCount int `json:"active_grant_count"`
	// ActivePolicyBundle reports metadata for the verified org policy bundle
	// currently active in this serve session, if any. Absent when no bundle is
	// applied.
	ActivePolicyBundle *PolicyBundleSummary `json:"active_policy_bundle,omitempty"`
}
