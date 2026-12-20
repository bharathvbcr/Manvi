package serve

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

const (
	// BudgetEnvelopeEnv is the environment variable carrying the signed capability budget envelope.
	BudgetEnvelopeEnv = "WAYLODE_BUDGET_ENVELOPE"
	// LegacyBudgetEnvelopeEnv is the legacy GITPULSE_* alias for BudgetEnvelopeEnv.
	LegacyBudgetEnvelopeEnv = "GITPULSE_BUDGET_ENVELOPE"
	// BudgetEnvelopePrefix prefixes every signed budget envelope so it can be scrubbed unconditionally.
	BudgetEnvelopePrefix = "gpbe_"
	// BudgetKeyFile is the per-profile 256-bit HMAC key filename inside the config dir.
	BudgetKeyFile = "budget-envelope.key"
	// BudgetKeyPathEnv overrides the path to the per-profile HMAC key file.
	BudgetKeyPathEnv = "WAYLODE_BUDGET_KEY_PATH"
	// BudgetConsumptionEvidenceType is the dc-store evidence row type for durable consumption records.
	BudgetConsumptionEvidenceType = "waylode.budget.consumption"
	// OpHostBudgetAuthorizeCredit is the reverse RPC op sent to the desktop host
	// to authorize metered spend against gitpulse-relay.
	OpHostBudgetAuthorizeCredit = "budget.authorize_credit"

	budgetHMACDomainPrefix     = "waylode-budget-envelope-v1:"
	budgetEnvelopeVersion      = 1
	maxBudgetEnvelopeBytes     = 4096
	maxBudgetRootTaskIDBytes   = 128
	minScrubBudgetEnvelopeBody = 16
)

// BudgetEnvelopeClaims mirrors GitPulse's Rust BudgetEnvelopeClaims wire contract.
type BudgetEnvelopeClaims struct {
	V                      uint32 `json:"v"`
	RootTaskID             string `json:"root_task_id"`
	RemainingDepth         uint32 `json:"remaining_depth"`
	RemainingSpawns        uint32 `json:"remaining_spawns"`
	RemainingVerifications uint32 `json:"remaining_verifications"`
	USDCeilingNano         uint64 `json:"usd_ceiling_nano"`
	ExpiresAtMs            uint64 `json:"expires_at_ms"`
	Issuer                 string `json:"issuer"`
}

type budgetConsumptionRecord struct {
	V            uint32 `json:"v"`
	RootTaskID   string `json:"root_task_id"`
	Kind         string `json:"kind"`
	RequestID    string `json:"request_id"`
	Delta        uint32 `json:"delta"`
	SpendNano    uint64 `json:"spend_nano,omitempty"`
	RecordedAtMs uint64 `json:"recorded_at_ms"`
}

// ConsumedBudget summarizes durable consumption records read from dc-store.
type ConsumedBudget struct {
	Spawns             uint32
	Verifications      uint32
	SpendNano          uint64
	SeenSpawnRequests  map[string]struct{}
	SeenVerifyRequests map[string]struct{}
	SeenSpendRequests  map[string]struct{}
}

// RelayCreditAuthRequest describes a spend authorization check forwarded to a
// configured fail-closed relay credit authorizer.
type RelayCreditAuthRequest struct {
	RootTaskID        string
	Kind              string // "spawn" | "verification"
	RequestID         string
	ConsumedSpendNano uint64
	EstimatedCostNano uint64
	USDCeilingNano    uint64
}

// RelayCreditAuthResult is the fail-closed decision from a RelayCreditAuthorizer.
type RelayCreditAuthResult struct {
	Allowed                  bool
	AuthorizedUSDCeilingNano uint64
	ReasonCode               string
	Message                  string
}

// RelayCreditAuthorizer verifies metered credit availability with `gitpulse-relay`
// (or a test double) before authorizing a budgeted spawn or verification.
type RelayCreditAuthorizer interface {
	AuthorizeSpend(ctx context.Context, req RelayCreditAuthRequest) (RelayCreditAuthResult, error)
}

// BudgetAuthorizeCreditParams is the wire parameter shape for the
// budget.authorize_credit reverse RPC sent from Manvi to the desktop host.
type BudgetAuthorizeCreditParams struct {
	RootTaskID        string `json:"root_task_id"`
	Kind              string `json:"kind"`
	RequestID         string `json:"request_id"`
	ConsumedSpendNano uint64 `json:"consumed_spend_nano"`
	EstimatedCostNano uint64 `json:"estimated_cost_nano"`
	USDCeilingNano    uint64 `json:"usd_ceiling_nano"`
}

// BudgetAuthorizeCreditResult is the wire result shape returned by the desktop
// host for the budget.authorize_credit reverse RPC.
type BudgetAuthorizeCreditResult struct {
	Allowed                  bool   `json:"allowed"`
	AuthorizedUSDCeilingNano uint64 `json:"authorized_usd_ceiling_nano"`
	ReasonCode               string `json:"reason_code,omitempty"`
	Message                  string `json:"message,omitempty"`
}

// HostRelayCreditAuthorizer is the production RelayCreditAuthorizer that
// delegates credit authorization to the controlling desktop host over the
// reverse RPC channel (`budget.authorize_credit`). Manvi holds no billing
// credentials; the host enforces consent and talks to gitpulse-relay.
type HostRelayCreditAuthorizer struct {
	rpc     *HostRPC
	timeout time.Duration
}

// NewHostRelayCreditAuthorizer constructs a fail-closed HostRelayCreditAuthorizer.
// A non-positive timeout defaults to budget.DefaultHostRPCTimeout.
func NewHostRelayCreditAuthorizer(rpc *HostRPC, timeout time.Duration) *HostRelayCreditAuthorizer {
	if timeout <= 0 {
		timeout = budget.DefaultHostRPCTimeout
	}
	return &HostRelayCreditAuthorizer{
		rpc:     rpc,
		timeout: timeout,
	}
}

// AuthorizeSpend sends a `budget.authorize_credit` reverse RPC over HostRPC.Call
// and fails closed on nil RPC, disconnected host stream, timeout, or RPC error.
func (a *HostRelayCreditAuthorizer) AuthorizeSpend(ctx context.Context, req RelayCreditAuthRequest) (RelayCreditAuthResult, error) {
	if a == nil || a.rpc == nil {
		return RelayCreditAuthResult{}, ErrHostUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	var res BudgetAuthorizeCreditResult
	err := a.rpc.Call(callCtx, OpHostBudgetAuthorizeCredit, BudgetAuthorizeCreditParams{
		RootTaskID:        req.RootTaskID,
		Kind:              req.Kind,
		RequestID:         req.RequestID,
		ConsumedSpendNano: req.ConsumedSpendNano,
		EstimatedCostNano: req.EstimatedCostNano,
		USDCeilingNano:    req.USDCeilingNano,
	}, &res)
	if err != nil {
		return RelayCreditAuthResult{}, err
	}
	return RelayCreditAuthResult{
		Allowed:                  res.Allowed,
		AuthorizedUSDCeilingNano: res.AuthorizedUSDCeilingNano,
		ReasonCode:               res.ReasonCode,
		Message:                  res.Message,
	}, nil
}

type rootTaskLockEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	budgetRootTaskLocksMu sync.Mutex
	budgetRootTaskLocks   = make(map[string]*rootTaskLockEntry)
)

// lockBudgetRootTask serializes budget reads, relay credit authorization, and
// durable spend writes for rootTaskID across both ManagedRunner and VerifyRunner.
func lockBudgetRootTask(rootTaskID string) func() {
	budgetRootTaskLocksMu.Lock()
	entry := budgetRootTaskLocks[rootTaskID]
	if entry == nil {
		entry = &rootTaskLockEntry{}
		budgetRootTaskLocks[rootTaskID] = entry
	}
	entry.refs++
	budgetRootTaskLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		budgetRootTaskLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 && budgetRootTaskLocks[rootTaskID] == entry {
			delete(budgetRootTaskLocks, rootTaskID)
		}
		budgetRootTaskLocksMu.Unlock()
	}
}

type budgetEvidenceStore interface {
	EvidenceList(ctx context.Context, taskID string) ([]store.EvidenceRow, bool, error)
	EvidenceAppend(ctx context.Context, kind string, taskID, requirementID, acceptanceCriterionID string, data json.RawMessage) (int64, error)
}

func validateBudgetClaims(claims BudgetEnvelopeClaims) error {
	if claims.V != budgetEnvelopeVersion {
		return fmt.Errorf("unsupported budget envelope version %d", claims.V)
	}
	tid := strings.TrimSpace(claims.RootTaskID)
	if tid == "" || len(tid) > maxBudgetRootTaskIDBytes || strings.ContainsAny(tid, "\x00\r\n") {
		return errors.New("budget envelope root_task_id is invalid")
	}
	if strings.TrimSpace(claims.Issuer) == "" || len(claims.Issuer) > 64 {
		return errors.New("budget envelope issuer is invalid")
	}
	return nil
}

func computeBudgetMAC(key [32]byte, payloadB64 string) []byte {
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte(budgetHMACDomainPrefix))
	_, _ = mac.Write([]byte(payloadB64))
	return mac.Sum(nil)
}

// SignBudgetEnvelope signs claims into a gpbe_<b64url>.<64-hex> token.
func SignBudgetEnvelope(claims BudgetEnvelopeClaims, key [32]byte) (string, error) {
	if err := validateBudgetClaims(claims); err != nil {
		return "", err
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("marshal budget envelope: %w", err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	sig := computeBudgetMAC(key, payloadB64)
	token := BudgetEnvelopePrefix + payloadB64 + "." + hex.EncodeToString(sig)
	if len(token) > maxBudgetEnvelopeBytes {
		return "", errors.New("budget envelope exceeds maximum size")
	}
	return token, nil
}

// VerifyBudgetEnvelopeAt verifies the HMAC-SHA256 signature, format, and expiry of token at nowMs.
func VerifyBudgetEnvelopeAt(token string, key [32]byte, nowMs uint64) (BudgetEnvelopeClaims, error) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" || len(trimmed) > maxBudgetEnvelopeBytes {
		return BudgetEnvelopeClaims{}, errors.New("invalid or missing budget envelope")
	}
	if !strings.HasPrefix(trimmed, BudgetEnvelopePrefix) {
		return BudgetEnvelopeClaims{}, errors.New("invalid budget envelope prefix")
	}
	body := trimmed[len(BudgetEnvelopePrefix):]
	payloadB64, sigHex, ok := strings.Cut(body, ".")
	if !ok || payloadB64 == "" || strings.Contains(sigHex, ".") {
		return BudgetEnvelopeClaims{}, errors.New("malformed budget envelope structure")
	}
	if len(sigHex) != 64 || strings.ToLower(sigHex) != sigHex {
		return BudgetEnvelopeClaims{}, errors.New("malformed budget envelope signature")
	}
	providedMAC, err := hex.DecodeString(sigHex)
	if err != nil || len(providedMAC) != 32 {
		return BudgetEnvelopeClaims{}, errors.New("malformed budget envelope signature")
	}
	expectedMAC := computeBudgetMAC(key, payloadB64)
	if !hmac.Equal(providedMAC, expectedMAC) {
		return BudgetEnvelopeClaims{}, errors.New("budget envelope signature verification failed")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return BudgetEnvelopeClaims{}, errors.New("malformed budget envelope payload encoding")
	}
	var claims BudgetEnvelopeClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return BudgetEnvelopeClaims{}, errors.New("malformed budget envelope payload JSON")
	}
	if err := validateBudgetClaims(claims); err != nil {
		return BudgetEnvelopeClaims{}, err
	}
	if claims.ExpiresAtMs <= nowMs {
		return BudgetEnvelopeClaims{}, errors.New("budget envelope has expired")
	}
	return claims, nil
}

// AttenuateBudgetEnvelopeAt verifies parentToken, decrements depth by 1 and spawns by consumeSpawns,
// and returns the strictly attenuated child claims and signed child token.
func AttenuateBudgetEnvelopeAt(parentToken string, consumeSpawns uint32, key [32]byte, nowMs uint64) (BudgetEnvelopeClaims, string, error) {
	return AttenuateBudgetEnvelopeWithSpendAt(parentToken, consumeSpawns, 0, key, nowMs)
}

// AttenuateBudgetEnvelopeWithSpendAt verifies parentToken, decrements depth by 1,
// spawns by consumeSpawns, and USDCeilingNano by consumeSpendNano (when a USD ceiling
// is set), returning the strictly attenuated child claims and signed child token.
func AttenuateBudgetEnvelopeWithSpendAt(parentToken string, consumeSpawns uint32, consumeSpendNano uint64, key [32]byte, nowMs uint64) (BudgetEnvelopeClaims, string, error) {
	parent, err := VerifyBudgetEnvelopeAt(parentToken, key, nowMs)
	if err != nil {
		return BudgetEnvelopeClaims{}, "", err
	}
	if parent.RemainingDepth == 0 {
		return BudgetEnvelopeClaims{}, "", errors.New("budget envelope recursion depth exhausted (remaining_depth = 0)")
	}
	if parent.RemainingSpawns < consumeSpawns {
		return BudgetEnvelopeClaims{}, "", fmt.Errorf("budget envelope spawn ceiling exhausted (remaining_spawns = %d, requested = %d)", parent.RemainingSpawns, consumeSpawns)
	}
	remainingUSD := parent.USDCeilingNano
	if parent.USDCeilingNano > 0 {
		if consumeSpendNano > parent.USDCeilingNano {
			return BudgetEnvelopeClaims{}, "", fmt.Errorf("budget envelope USD ceiling exhausted (usd_ceiling_nano = %d, requested = %d)", parent.USDCeilingNano, consumeSpendNano)
		}
		remainingUSD = parent.USDCeilingNano - consumeSpendNano
	}
	child := BudgetEnvelopeClaims{
		V:                      budgetEnvelopeVersion,
		RootTaskID:             parent.RootTaskID,
		RemainingDepth:         parent.RemainingDepth - 1,
		RemainingSpawns:        parent.RemainingSpawns - consumeSpawns,
		RemainingVerifications: parent.RemainingVerifications,
		USDCeilingNano:         remainingUSD,
		ExpiresAtMs:            parent.ExpiresAtMs,
		Issuer:                 "attenuated",
	}
	signed, err := SignBudgetEnvelope(child, key)
	if err != nil {
		return BudgetEnvelopeClaims{}, "", err
	}
	return child, signed, nil
}

// LoadBudgetKeyAt reads a 64-hex-char 32-byte HMAC key from path.
func LoadBudgetKeyAt(path string) ([32]byte, error) {
	var key [32]byte
	raw, err := os.ReadFile(path)
	if err != nil {
		return key, fmt.Errorf("read budget envelope key: %w", err)
	}
	decoded, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(decoded) != 32 {
		return key, errors.New("budget envelope signing key is malformed")
	}
	copy(key[:], decoded)
	return key, nil
}

// resolveBudgetKey returns the signing key and whether budget envelope enforcement
// is explicitly configured in this environment.
func resolveBudgetKey(override *[32]byte) ([32]byte, bool, error) {
	if override != nil {
		return *override, true, nil
	}
	if p := strings.TrimSpace(os.Getenv(BudgetKeyPathEnv)); p != "" {
		k, err := LoadBudgetKeyAt(p)
		return k, true, err
	}
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		candidate := filepath.Join(cfgDir, "waylode", BudgetKeyFile)
		if _, statErr := os.Stat(candidate); statErr == nil {
			k, err := LoadBudgetKeyAt(candidate)
			return k, true, err
		}
	}
	return [32]byte{}, false, nil
}

// ScrubBudgetEnvelopes unconditionally replaces any gpbe_<payload>.<sig> token with <redacted>.
func ScrubBudgetEnvelopes(input string) string {
	if !strings.Contains(input, BudgetEnvelopePrefix) {
		return input
	}
	var out strings.Builder
	out.Grow(len(input))
	rest := input
	for {
		pos := strings.Index(rest, BudgetEnvelopePrefix)
		if pos < 0 {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:pos])
		after := rest[pos+len(BudgetEnvelopePrefix):]
		bodyLen := 0
		for bodyLen < len(after) && bodyLen < maxBudgetEnvelopeBytes {
			c := after[bodyLen]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
				bodyLen++
			} else {
				break
			}
		}
		if bodyLen >= minScrubBudgetEnvelopeBody {
			out.WriteString("<redacted>")
			rest = after[bodyLen:]
		} else {
			out.WriteString(BudgetEnvelopePrefix)
			rest = after
		}
	}
	return out.String()
}

// ReadConsumedBudget reads durable consumption counts and SpendNano totals for
// rootTaskID from dc-store, deduplicating by (kind, request_id).
func ReadConsumedBudget(ctx context.Context, client budgetEvidenceStore, rootTaskID string) (ConsumedBudget, error) {
	totals := ConsumedBudget{
		SeenSpawnRequests:  make(map[string]struct{}),
		SeenVerifyRequests: make(map[string]struct{}),
		SeenSpendRequests:  make(map[string]struct{}),
	}
	if client == nil {
		return totals, nil
	}
	rows, truncated, err := client.EvidenceList(ctx, rootTaskID)
	if err != nil {
		return totals, fmt.Errorf("read budget consumption from dc-store: %w", err)
	}
	if truncated {
		// dc-store returns the newest rows and drops the oldest past its list
		// cap, so a truncated list undercounts consumption: a ceiling checked
		// against it would admit spend the task has already used.
		return totals, fmt.Errorf("read budget consumption from dc-store: evidence for task %q exceeds one list; refusing to check ceilings against a partial total", rootTaskID)
	}
	for _, row := range rows {
		if row.Type != BudgetConsumptionEvidenceType {
			continue
		}
		var rec budgetConsumptionRecord
		if err := json.Unmarshal(row.DataJSON, &rec); err != nil {
			continue
		}
		if rec.RootTaskID != rootTaskID {
			continue
		}
		delta := rec.Delta
		if delta == 0 {
			delta = 1
		}
		switch rec.Kind {
		case "spawn":
			if _, seen := totals.SeenSpawnRequests[rec.RequestID]; !seen {
				totals.SeenSpawnRequests[rec.RequestID] = struct{}{}
				totals.Spawns += delta
				totals.SpendNano = saturatingAddUint64(totals.SpendNano, rec.SpendNano)
			}
		case "verification":
			if _, seen := totals.SeenVerifyRequests[rec.RequestID]; !seen {
				totals.SeenVerifyRequests[rec.RequestID] = struct{}{}
				totals.Verifications += delta
				totals.SpendNano = saturatingAddUint64(totals.SpendNano, rec.SpendNano)
			}
		case "spend":
			if _, seen := totals.SeenSpendRequests[rec.RequestID]; !seen {
				totals.SeenSpendRequests[rec.RequestID] = struct{}{}
				totals.SpendNano = saturatingAddUint64(totals.SpendNano, rec.SpendNano)
			}
		}
	}
	return totals, nil
}

func saturatingAddUint64(a, b uint64) uint64 {
	if ^uint64(0)-a < b {
		return ^uint64(0)
	}
	return a + b
}

func exceedsUSDCeiling(consumed, estimated, ceiling uint64) bool {
	if ceiling == 0 {
		return false
	}
	if consumed > ceiling {
		return true
	}
	if estimated > ceiling-consumed {
		return true
	}
	return false
}

// RecordBudgetConsumption appends one durable consumption record to dc-store.
func RecordBudgetConsumption(ctx context.Context, client budgetEvidenceStore, rootTaskID, kind, requestID string, now time.Time) error {
	return RecordBudgetSpend(ctx, client, rootTaskID, kind, requestID, 0, now)
}

// RecordBudgetSpend appends one durable consumption and SpendNano record to dc-store.
func RecordBudgetSpend(ctx context.Context, client budgetEvidenceStore, rootTaskID, kind, requestID string, spendNano uint64, now time.Time) error {
	if client == nil {
		return nil
	}
	rec := budgetConsumptionRecord{
		V:            budgetEnvelopeVersion,
		RootTaskID:   rootTaskID,
		Kind:         kind,
		RequestID:    requestID,
		Delta:        1,
		SpendNano:    spendNano,
		RecordedAtMs: uint64(max(0, now.UnixMilli())),
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode budget consumption record: %w", err)
	}
	if _, err := client.EvidenceAppend(ctx, BudgetConsumptionEvidenceType, rootTaskID, "", "", raw); err != nil {
		return fmt.Errorf("persist budget consumption in dc-store: %w", err)
	}
	return nil
}

func (r *ManagedRunner) authorizeBudgetEnvelope(ctx context.Context, requestID, rawEnvelope string, estimatedCostNano uint64) (string, error) {
	r.mu.Lock()
	keyOverride := r.budgetKey
	requireBudget := r.requireBudget
	nowFn := r.now
	creditAuthFn := r.creditAuthorizer
	r.mu.Unlock()
	if nowFn == nil {
		nowFn = time.Now
	}
	var creditAuth RelayCreditAuthorizer
	if creditAuthFn != nil {
		creditAuth = creditAuthFn()
	}

	key, configured, keyErr := resolveBudgetKey(keyOverride)
	mustEnforce := rawEnvelope != "" || requireBudget || creditAuth != nil || configured
	if !mustEnforce {
		return "", nil
	}
	if keyErr != nil {
		return "", &Error{
			Code:    ErrBudgetRefused,
			Message: fmt.Sprintf("budget envelope signing key unavailable: %s", ScrubBudgetEnvelopes(keyErr.Error())),
			Reason:  ReasonBudgetKeyUnavailable,
		}
	}
	if !configured && key == ([32]byte{}) {
		return "", &Error{
			Code:    ErrBudgetRefused,
			Message: "budget envelope signing key is not configured",
			Reason:  ReasonBudgetKeyUnconfigured,
		}
	}
	if rawEnvelope == "" {
		return "", &Error{
			Code:    ErrBudgetRefused,
			Message: "managed run requires a signed capability budget envelope",
			Reason:  ReasonBudgetEnvelopeMissing,
		}
	}

	now := nowFn()
	nowMs := uint64(max(0, now.UnixMilli()))
	claims, err := VerifyBudgetEnvelopeAt(rawEnvelope, key, nowMs)
	if err != nil {
		reason := ReasonBudgetEnvelopeInvalid
		if strings.Contains(err.Error(), "expired") {
			reason = ReasonBudgetEnvelopeExpired
		}
		return "", &Error{
			Code:    ErrBudgetRefused,
			Message: ScrubBudgetEnvelopes(err.Error()),
			Reason:  reason,
		}
	}

	unlockTask := lockBudgetRootTask(claims.RootTaskID)
	defer unlockTask()

	var consumed ConsumedBudget
	var already bool
	evStore, hasStore := r.client.(budgetEvidenceStore)
	if hasStore {
		consumed, err = ReadConsumedBudget(ctx, evStore, claims.RootTaskID)
		if err != nil {
			return "", &Error{Code: ErrStoreError, Message: err.Error()}
		}
		_, already = consumed.SeenSpawnRequests[requestID]
		if (!already && consumed.Spawns >= claims.RemainingSpawns) || (already && consumed.Spawns > claims.RemainingSpawns) {
			return "", &Error{
				Code:    ErrBudgetRefused,
				Message: fmt.Sprintf("budget envelope spawn ceiling reached for task %q (%d of %d spawns consumed)", claims.RootTaskID, consumed.Spawns, claims.RemainingSpawns),
				Reason:  ReasonBudgetSpawnCeiling,
			}
		}
	}

	// Enforce USDCeilingNano fail-closed against durable SpendNano + estimated cost.
	effectiveEstimated := estimatedCostNano
	if already {
		effectiveEstimated = 0
	}
	if claims.USDCeilingNano > 0 {
		if (!already && consumed.SpendNano >= claims.USDCeilingNano) || exceedsUSDCeiling(consumed.SpendNano, effectiveEstimated, claims.USDCeilingNano) {
			return "", &Error{
				Code:    ErrBudgetRefused,
				Message: fmt.Sprintf("budget envelope USD ceiling exceeded for task %q (consumed=%d, estimated=%d, ceiling=%d nano)", claims.RootTaskID, consumed.SpendNano, effectiveEstimated, claims.USDCeilingNano),
				Reason:  ReasonBudgetUSDCeiling,
			}
		}
	}

	// Fail-closed relay credit authorizer hook when configured.
	if creditAuth != nil && !already {
		authRes, authErr := creditAuth.AuthorizeSpend(ctx, RelayCreditAuthRequest{
			RootTaskID:        claims.RootTaskID,
			Kind:              "spawn",
			RequestID:         requestID,
			ConsumedSpendNano: consumed.SpendNano,
			EstimatedCostNano: estimatedCostNano,
			USDCeilingNano:    claims.USDCeilingNano,
		})
		if authErr != nil {
			return "", &Error{
				Code:    ErrBudgetRefused,
				Message: fmt.Sprintf("relay credit authorization failed: %s", ScrubBudgetEnvelopes(authErr.Error())),
				Reason:  ReasonBudgetCreditAuthFailed,
			}
		}
		if !authRes.Allowed {
			return "", &Error{
				Code:    ErrBudgetRefused,
				Message: fmt.Sprintf("relay credit authorization denied (%s): %s", authRes.ReasonCode, authRes.Message),
				Reason:  ReasonBudgetCreditDenied,
			}
		}
		if authRes.AuthorizedUSDCeilingNano > 0 && exceedsUSDCeiling(consumed.SpendNano, estimatedCostNano, authRes.AuthorizedUSDCeilingNano) {
			return "", &Error{
				Code:    ErrBudgetRefused,
				Message: fmt.Sprintf("relay authorized USD ceiling exceeded (consumed=%d, estimated=%d, authorized=%d nano)", consumed.SpendNano, estimatedCostNano, authRes.AuthorizedUSDCeilingNano),
				Reason:  ReasonBudgetCreditUSDCeiling,
			}
		}
	}

	spentForChild := saturatingAddUint64(consumed.SpendNano, effectiveEstimated)
	_, childToken, err := AttenuateBudgetEnvelopeWithSpendAt(rawEnvelope, 1, spentForChild, key, nowMs)
	if err != nil {
		return "", &Error{
			Code:    ErrBudgetRefused,
			Message: ScrubBudgetEnvelopes(err.Error()),
			Reason:  ReasonBudgetAttenuationFailed,
		}
	}

	if hasStore && !already {
		if err := RecordBudgetSpend(ctx, evStore, claims.RootTaskID, "spawn", requestID, estimatedCostNano, now); err != nil {
			return "", &Error{Code: ErrStoreError, Message: err.Error()}
		}
	}
	return childToken, nil
}

func (r *VerifyRunner) resolveCreditAuthorizer() RelayCreditAuthorizer {
	if r.deps.CreditAuthorizerProvider != nil {
		return r.deps.CreditAuthorizerProvider()
	}
	return r.deps.CreditAuthorizer
}

func verifyBudgetRefused(reason, msg string) error {
	return &workbenchTypedError{
		wire: &Error{Code: ErrBudgetRefused, Message: msg, Reason: reason},
		wb:   &store.WorkbenchError{Code: "budget_refused", Message: msg},
	}
}

func (r *VerifyRunner) authorizeVerifyBudget(ctx context.Context, params VerifyTaskParams) error {
	rawEnvelope := strings.TrimSpace(params.BudgetEnvelope)
	creditAuth := r.resolveCreditAuthorizer()
	key, configured, keyErr := resolveBudgetKey(r.deps.BudgetKey)
	mustEnforce := rawEnvelope != "" || r.deps.RequireBudgetEnvelope || r.deps.BudgetKey != nil || creditAuth != nil || configured
	if !mustEnforce {
		return nil
	}
	if keyErr != nil {
		return verifyBudgetRefused(ReasonBudgetKeyUnavailable, fmt.Sprintf("budget envelope signing key unavailable: %s", ScrubBudgetEnvelopes(keyErr.Error())))
	}
	if !configured && r.deps.BudgetKey == nil && key == ([32]byte{}) {
		return verifyBudgetRefused(ReasonBudgetKeyUnconfigured, "budget envelope signing key is not configured")
	}
	if rawEnvelope == "" {
		return verifyBudgetRefused(ReasonBudgetEnvelopeMissing, "verification requires a signed capability budget envelope")
	}
	now := r.deps.Now()
	nowMs := uint64(max(0, now.UnixMilli()))
	claims, err := VerifyBudgetEnvelopeAt(rawEnvelope, key, nowMs)
	if err != nil {
		reason := ReasonBudgetEnvelopeInvalid
		if strings.Contains(err.Error(), "expired") {
			reason = ReasonBudgetEnvelopeExpired
		}
		return verifyBudgetRefused(reason, ScrubBudgetEnvelopes(err.Error()))
	}
	if claims.RootTaskID != params.ItemID {
		return verifyBudgetRefused(ReasonBudgetTaskMismatch, "budget envelope root_task_id does not match verification item_id")
	}
	if claims.RemainingVerifications == 0 {
		return verifyBudgetRefused(ReasonBudgetVerifyCeiling, "budget envelope verification ceiling exhausted")
	}
	unlockTask := lockBudgetRootTask(claims.RootTaskID)
	defer unlockTask()
	consumed, err := ReadConsumedBudget(ctx, r.deps.Client, claims.RootTaskID)
	if err != nil {
		return &store.WorkbenchError{Code: "store_error", Message: err.Error()}
	}
	_, already := consumed.SeenVerifyRequests[params.RequestID]
	if (!already && consumed.Verifications >= claims.RemainingVerifications) || (already && consumed.Verifications > claims.RemainingVerifications) {
		return verifyBudgetRefused(
			ReasonBudgetVerifyCeiling,
			fmt.Sprintf("budget envelope verification ceiling reached for task %q (%d of %d verifications consumed)", claims.RootTaskID, consumed.Verifications, claims.RemainingVerifications),
		)
	}
	effectiveEstimated := params.EstimatedCostNano
	if already {
		effectiveEstimated = 0
	}
	if claims.USDCeilingNano > 0 {
		if (!already && consumed.SpendNano >= claims.USDCeilingNano) || exceedsUSDCeiling(consumed.SpendNano, effectiveEstimated, claims.USDCeilingNano) {
			return verifyBudgetRefused(
				ReasonBudgetUSDCeiling,
				fmt.Sprintf("budget envelope USD ceiling exceeded for task %q (consumed=%d, estimated=%d, ceiling=%d nano)", claims.RootTaskID, consumed.SpendNano, effectiveEstimated, claims.USDCeilingNano),
			)
		}
	}
	if creditAuth != nil && !already {
		authRes, authErr := creditAuth.AuthorizeSpend(ctx, RelayCreditAuthRequest{
			RootTaskID:        claims.RootTaskID,
			Kind:              "verification",
			RequestID:         params.RequestID,
			ConsumedSpendNano: consumed.SpendNano,
			EstimatedCostNano: params.EstimatedCostNano,
			USDCeilingNano:    claims.USDCeilingNano,
		})
		if authErr != nil {
			return verifyBudgetRefused(ReasonBudgetCreditAuthFailed, fmt.Sprintf("relay credit authorization failed: %s", ScrubBudgetEnvelopes(authErr.Error())))
		}
		if !authRes.Allowed {
			return verifyBudgetRefused(ReasonBudgetCreditDenied, fmt.Sprintf("relay credit authorization denied (%s): %s", authRes.ReasonCode, authRes.Message))
		}
		if authRes.AuthorizedUSDCeilingNano > 0 && exceedsUSDCeiling(consumed.SpendNano, params.EstimatedCostNano, authRes.AuthorizedUSDCeilingNano) {
			return verifyBudgetRefused(
				ReasonBudgetCreditUSDCeiling,
				fmt.Sprintf("relay authorized USD ceiling exceeded (consumed=%d, estimated=%d, authorized=%d nano)", consumed.SpendNano, params.EstimatedCostNano, authRes.AuthorizedUSDCeilingNano),
			)
		}
	}
	if !already {
		if err := RecordBudgetSpend(ctx, r.deps.Client, claims.RootTaskID, "verification", params.RequestID, params.EstimatedCostNano, now); err != nil {
			return &store.WorkbenchError{Code: "store_error", Message: err.Error()}
		}
	}
	return nil
}
