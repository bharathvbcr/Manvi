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
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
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
		if *override == ([32]byte{}) {
			return [32]byte{}, true, errors.New("budget envelope signing key must not be all zeros")
		}
		return *override, true, nil
	}
	if p := strings.TrimSpace(os.Getenv(BudgetKeyPathEnv)); p != "" {
		k, err := LoadBudgetKeyAt(p)
		if err == nil && k == ([32]byte{}) {
			return [32]byte{}, true, errors.New("budget envelope signing key must not be all zeros")
		}
		return k, true, err
	}
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		candidate := filepath.Join(cfgDir, "waylode", BudgetKeyFile)
		if _, statErr := os.Stat(candidate); statErr == nil {
			k, err := LoadBudgetKeyAt(candidate)
			if err == nil && k == ([32]byte{}) {
				return [32]byte{}, true, errors.New("budget envelope signing key must not be all zeros")
			}
			return k, true, err
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return [32]byte{}, true, fmt.Errorf("stat budget envelope key: %w", statErr)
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
	rows, _, err := client.EvidenceList(ctx, rootTaskID)
	if err != nil {
		return totals, fmt.Errorf("read budget consumption from dc-store: %w", err)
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
	creditAuth := r.creditAuthorizer
	r.mu.Unlock()
	if nowFn == nil {
		nowFn = time.Now
	}

	key, configured, keyErr := resolveBudgetKey(keyOverride)
	meteredActive := creditAuth != nil
	mustEnforce := rawEnvelope != "" || requireBudget || configured || meteredActive
	if !mustEnforce {
		return "", nil
	}
	if keyErr != nil {
		return "", fmt.Errorf("budget envelope signing key unavailable: %w", keyErr)
	}
	if !configured || key == ([32]byte{}) {
		return "", errors.New("budget envelope signing key is not configured")
	}
	if rawEnvelope == "" {
		return "", errors.New("managed run requires a signed capability budget envelope")
	}

	now := nowFn()
	nowMs := uint64(max(0, now.UnixMilli()))
	claims, err := VerifyBudgetEnvelopeAt(rawEnvelope, key, nowMs)
	if err != nil {
		return "", err
	}

	ledger, err := r.ensureSpendLedger()
	if err != nil {
		return "", fmt.Errorf("spend ledger unavailable: %w", err)
	}

	// Atomically check and record spawn + USD consumption inside SQLite BEGIN IMMEDIATE
	// keyed by (root_task_id, "spawn", request_id).
	res, err := ledger.ReserveEnvelopeConsumption(
		ctx,
		claims.RootTaskID,
		"spawn",
		requestID,
		claims.RemainingSpawns,
		estimatedCostNano,
		claims.USDCeilingNano,
		nowMs,
	)
	if err != nil {
		return "", err
	}

	already := res.Already
	consumedSpend := res.ConsumedSpendNano
	effectiveEstimated := estimatedCostNano
	if already {
		effectiveEstimated = 0
	}

	// Fail-closed relay credit authorizer hook when configured.
	if creditAuth != nil && !already {
		authRes, authErr := creditAuth.AuthorizeSpend(ctx, RelayCreditAuthRequest{
			RootTaskID:        claims.RootTaskID,
			Kind:              "spawn",
			RequestID:         requestID,
			ConsumedSpendNano: consumedSpend,
			EstimatedCostNano: estimatedCostNano,
			USDCeilingNano:    claims.USDCeilingNano,
		})
		if authErr != nil {
			_ = ledger.RollbackEnvelopeConsumption(ctx, claims.RootTaskID, "spawn", requestID)
			return "", fmt.Errorf("relay credit authorization failed: %w", authErr)
		}
		if !authRes.Allowed {
			_ = ledger.RollbackEnvelopeConsumption(ctx, claims.RootTaskID, "spawn", requestID)
			return "", fmt.Errorf("relay credit authorization denied (%s): %s", authRes.ReasonCode, authRes.Message)
		}
		if authRes.AuthorizedUSDCeilingNano > 0 && exceedsUSDCeiling(consumedSpend, estimatedCostNano, authRes.AuthorizedUSDCeilingNano) {
			_ = ledger.RollbackEnvelopeConsumption(ctx, claims.RootTaskID, "spawn", requestID)
			return "", fmt.Errorf("relay authorized USD ceiling exceeded (consumed=%d, estimated=%d, authorized=%d nano)", consumedSpend, estimatedCostNano, authRes.AuthorizedUSDCeilingNano)
		}
	}

	spentForChild := saturatingAddUint64(consumedSpend, effectiveEstimated)
	_, childToken, err := AttenuateBudgetEnvelopeWithSpendAt(rawEnvelope, 1, spentForChild, key, nowMs)
	if err != nil {
		if !already {
			_ = ledger.RollbackEnvelopeConsumption(ctx, claims.RootTaskID, "spawn", requestID)
		}
		return "", err
	}

	if evStore, hasStore := r.client.(budgetEvidenceStore); hasStore && !already {
		if err := RecordBudgetSpend(ctx, evStore, claims.RootTaskID, "spawn", requestID, estimatedCostNano, now); err != nil {
			_ = ledger.RollbackEnvelopeConsumption(ctx, claims.RootTaskID, "spawn", requestID)
			return "", err
		}
	}
	return childToken, nil
}

func (r *VerifyRunner) authorizeVerifyBudget(ctx context.Context, params VerifyTaskParams) error {
	rawEnvelope := strings.TrimSpace(params.BudgetEnvelope)
	key, configured, keyErr := resolveBudgetKey(r.deps.BudgetKey)
	meteredActive := r.deps.CreditAuthorizer != nil
	mustEnforce := rawEnvelope != "" || r.deps.RequireBudgetEnvelope || r.deps.BudgetKey != nil || configured || meteredActive
	if !mustEnforce {
		return nil
	}
	if keyErr != nil {
		return &store.WorkbenchError{Code: "budget_refused", Message: fmt.Sprintf("budget envelope signing key unavailable: %v", keyErr)}
	}
	if !configured || key == ([32]byte{}) {
		return &store.WorkbenchError{Code: "budget_refused", Message: "budget envelope signing key is not configured"}
	}
	if rawEnvelope == "" {
		return &store.WorkbenchError{Code: "budget_refused", Message: "verification requires a signed capability budget envelope"}
	}
	now := r.deps.Now()
	nowMs := uint64(max(0, now.UnixMilli()))
	claims, err := VerifyBudgetEnvelopeAt(rawEnvelope, key, nowMs)
	if err != nil {
		return &store.WorkbenchError{Code: "budget_refused", Message: ScrubBudgetEnvelopes(err.Error())}
	}
	if claims.RootTaskID != params.ItemID {
		return &store.WorkbenchError{Code: "budget_refused", Message: "budget envelope root_task_id does not match verification item_id"}
	}
	if claims.RemainingVerifications == 0 {
		return &store.WorkbenchError{Code: "budget_refused", Message: "budget envelope verification ceiling exhausted"}
	}

	ledger, err := r.ensureSpendLedger()
	if err != nil {
		return &store.WorkbenchError{Code: "store_error", Message: fmt.Sprintf("spend ledger unavailable: %v", err)}
	}

	res, err := ledger.ReserveEnvelopeConsumption(
		ctx,
		claims.RootTaskID,
		"verification",
		params.RequestID,
		claims.RemainingVerifications,
		params.EstimatedCostNano,
		claims.USDCeilingNano,
		nowMs,
	)
	if err != nil {
		return &store.WorkbenchError{Code: "budget_refused", Message: err.Error()}
	}
	already := res.Already
	consumedSpend := res.ConsumedSpendNano

	if r.deps.CreditAuthorizer != nil && !already {
		authRes, authErr := r.deps.CreditAuthorizer.AuthorizeSpend(ctx, RelayCreditAuthRequest{
			RootTaskID:        claims.RootTaskID,
			Kind:              "verification",
			RequestID:         params.RequestID,
			ConsumedSpendNano: consumedSpend,
			EstimatedCostNano: params.EstimatedCostNano,
			USDCeilingNano:    claims.USDCeilingNano,
		})
		if authErr != nil {
			_ = ledger.RollbackEnvelopeConsumption(ctx, claims.RootTaskID, "verification", params.RequestID)
			return &store.WorkbenchError{
				Code:    "budget_refused",
				Message: fmt.Sprintf("relay credit authorization failed: %v", authErr),
			}
		}
		if !authRes.Allowed {
			_ = ledger.RollbackEnvelopeConsumption(ctx, claims.RootTaskID, "verification", params.RequestID)
			return &store.WorkbenchError{
				Code:    "budget_refused",
				Message: fmt.Sprintf("relay credit authorization denied (%s): %s", authRes.ReasonCode, authRes.Message),
			}
		}
		if authRes.AuthorizedUSDCeilingNano > 0 && exceedsUSDCeiling(consumedSpend, params.EstimatedCostNano, authRes.AuthorizedUSDCeilingNano) {
			_ = ledger.RollbackEnvelopeConsumption(ctx, claims.RootTaskID, "verification", params.RequestID)
			return &store.WorkbenchError{
				Code:    "budget_refused",
				Message: fmt.Sprintf("relay authorized USD ceiling exceeded (consumed=%d, estimated=%d, authorized=%d nano)", consumedSpend, params.EstimatedCostNano, authRes.AuthorizedUSDCeilingNano),
			}
		}
	}
	if !already && r.deps.Client != nil {
		if err := RecordBudgetSpend(ctx, r.deps.Client, claims.RootTaskID, "verification", params.RequestID, params.EstimatedCostNano, now); err != nil {
			_ = ledger.RollbackEnvelopeConsumption(ctx, claims.RootTaskID, "verification", params.RequestID)
			return &store.WorkbenchError{Code: "store_error", Message: err.Error()}
		}
	}
	return nil
}
