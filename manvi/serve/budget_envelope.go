package serve

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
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

// BudgetSettlementRequest reports actual metered USD spend for a finished
// budget-enveloped run to the relay settlement hook.
type BudgetSettlementRequest struct {
	RootTaskID      string `json:"root_task_id"`
	RequestID       string `json:"request_id"`
	RunID           string `json:"run_id,omitempty"`
	ActualSpendNano uint64 `json:"actual_spend_nano"`
	USDCeilingNano  uint64 `json:"usd_ceiling_nano"`
	BudgetExceeded  bool   `json:"budget_exceeded,omitempty"`
}

// BudgetSettler settles actual metered spend against `gitpulse-relay` (or an
// injected test double) when a budget-enveloped run completes.
type BudgetSettler interface {
	SettleBudget(ctx context.Context, req BudgetSettlementRequest) error
}

// HTTPRelayBudgetSettler posts budget settlement payloads to `gitpulse-relay`
// over HTTPS (or loopback HTTP in tests).
type HTTPRelayBudgetSettler struct {
	BaseURL      string
	EndpointPath string
	AuthToken    string
	HTTPClient   *http.Client
}

// SettleBudget posts req to the relay settlement endpoint.
func (s *HTTPRelayBudgetSettler) SettleBudget(ctx context.Context, req BudgetSettlementRequest) error {
	base := strings.TrimRight(strings.TrimSpace(s.BaseURL), "/")
	if base == "" {
		return errors.New("relay budget settlement URL is not configured")
	}
	path := strings.TrimSpace(s.EndpointPath)
	if path == "" {
		path = "/v1/credits/settle"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal budget settlement: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if tok := strings.TrimSpace(s.AuthToken); tok != "" {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}
	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("relay budget settlement request: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("relay budget settlement failed (HTTP %d)", resp.StatusCode)
	}
	return nil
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
// validates non-zero remaining USD budget, and returns the strictly attenuated child claims and signed child token.
func AttenuateBudgetEnvelopeAt(parentToken string, consumeSpawns uint32, key [32]byte, nowMs uint64) (BudgetEnvelopeClaims, string, error) {
	return AttenuateBudgetEnvelopeWithSpendAt(parentToken, consumeSpawns, 0, key, nowMs)
}

// AttenuateBudgetEnvelopeWithSpendAt verifies parentToken, decrements depth by 1,
// spawns by consumeSpawns, and deducts consumedSpendNano from USDCeilingNano,
// failing closed if depth, spawns, or USD budget is exhausted.
func AttenuateBudgetEnvelopeWithSpendAt(parentToken string, consumeSpawns uint32, consumedSpendNano uint64, key [32]byte, nowMs uint64) (BudgetEnvelopeClaims, string, error) {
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
	if parent.USDCeilingNano == 0 {
		return BudgetEnvelopeClaims{}, "", errors.New("budget envelope USD ceiling exhausted (usd_ceiling_nano = 0)")
	}
	if consumedSpendNano >= parent.USDCeilingNano {
		return BudgetEnvelopeClaims{}, "", fmt.Errorf("budget envelope USD ceiling exhausted (spend_nano = %d, ceiling_nano = %d)", consumedSpendNano, parent.USDCeilingNano)
	}
	child := BudgetEnvelopeClaims{
		V:                      budgetEnvelopeVersion,
		RootTaskID:             parent.RootTaskID,
		RemainingDepth:         parent.RemainingDepth - 1,
		RemainingSpawns:        parent.RemainingSpawns - consumeSpawns,
		RemainingVerifications: parent.RemainingVerifications,
		USDCeilingNano:         parent.USDCeilingNano - consumedSpendNano,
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
			return k, false, err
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

// ReadConsumedBudget reads durable consumption counts for rootTaskID from dc-store,
// deduplicating by (kind, request_id).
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
			}
		case "verification":
			if _, seen := totals.SeenVerifyRequests[rec.RequestID]; !seen {
				totals.SeenVerifyRequests[rec.RequestID] = struct{}{}
				totals.Verifications += delta
			}
		case "spend":
			if _, seen := totals.SeenSpendRequests[rec.RequestID]; !seen {
				totals.SeenSpendRequests[rec.RequestID] = struct{}{}
				if math.MaxUint64-totals.SpendNano < rec.SpendNano {
					totals.SpendNano = math.MaxUint64
				} else {
					totals.SpendNano += rec.SpendNano
				}
			}
		}
	}
	return totals, nil
}

// RecordBudgetConsumption appends one durable consumption record to dc-store.
func RecordBudgetConsumption(ctx context.Context, client budgetEvidenceStore, rootTaskID, kind, requestID string, now time.Time) error {
	if client == nil {
		return nil
	}
	rec := budgetConsumptionRecord{
		V:            budgetEnvelopeVersion,
		RootTaskID:   rootTaskID,
		Kind:         kind,
		RequestID:    requestID,
		Delta:        1,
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

// RecordSpendConsumption appends one durable USD spend record (in nanodollars)
// for rootTaskID to dc-store, deduplicated by requestID on read.
func RecordSpendConsumption(ctx context.Context, client budgetEvidenceStore, rootTaskID, requestID string, spendNano uint64, now time.Time) error {
	if client == nil || spendNano == 0 {
		return nil
	}
	rec := budgetConsumptionRecord{
		V:            budgetEnvelopeVersion,
		RootTaskID:   rootTaskID,
		Kind:         "spend",
		RequestID:    requestID,
		SpendNano:    spendNano,
		RecordedAtMs: uint64(max(0, now.UnixMilli())),
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode budget spend record: %w", err)
	}
	if _, err := client.EvidenceAppend(ctx, BudgetConsumptionEvidenceType, rootTaskID, "", "", raw); err != nil {
		return fmt.Errorf("persist budget spend in dc-store: %w", err)
	}
	return nil
}

func usdToNano(costUSD float64) uint64 {
	if costUSD <= 0 || math.IsNaN(costUSD) || math.IsInf(costUSD, 0) {
		return 0
	}
	scaled := math.Round(costUSD * 1e9)
	if scaled <= 0 {
		return 0
	}
	if scaled >= float64(math.MaxUint64) {
		return math.MaxUint64
	}
	return uint64(scaled)
}

func (r *ManagedRunner) settleJobBudget(job *managedJob, costUSD float64, budgetExceeded bool) {
	if job == nil {
		return
	}
	job.mu.Lock()
	if job.budgetRootTaskID == "" || job.budgetSettled {
		job.mu.Unlock()
		return
	}
	job.budgetSettled = true
	rootTaskID := job.budgetRootTaskID
	ceilingNano := job.budgetUSDCeilingNano
	reqID := job.preparation.RequestID
	runID := job.id
	job.mu.Unlock()

	spendNano := usdToNano(costUSD)
	now := r.nowTime()
	settleCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if spendNano > 0 {
		if evStore, ok := r.client.(budgetEvidenceStore); ok {
			_ = RecordSpendConsumption(settleCtx, evStore, rootTaskID, reqID, spendNano, now)
		}
	}

	r.mu.Lock()
	settler := r.budgetSettler
	r.mu.Unlock()
	if settler != nil {
		_ = settler.SettleBudget(settleCtx, BudgetSettlementRequest{
			RootTaskID:      rootTaskID,
			RequestID:       reqID,
			RunID:           runID,
			ActualSpendNano: spendNano,
			USDCeilingNano:  ceilingNano,
			BudgetExceeded:  budgetExceeded,
		})
	}
}

func (r *ManagedRunner) authorizeBudgetEnvelope(ctx context.Context, requestID, rawEnvelope string) (string, BudgetEnvelopeClaims, uint64, error) {
	r.mu.Lock()
	keyOverride := r.budgetKey
	requireBudget := r.requireBudget
	nowFn := r.now
	r.mu.Unlock()
	if nowFn == nil {
		nowFn = time.Now
	}

	key, configured, keyErr := resolveBudgetKey(keyOverride)
	mustEnforce := rawEnvelope != "" || requireBudget || configured
	if !mustEnforce {
		return "", BudgetEnvelopeClaims{}, 0, nil
	}
	if keyErr != nil {
		return "", BudgetEnvelopeClaims{}, 0, fmt.Errorf("budget envelope signing key unavailable: %w", keyErr)
	}
	if !configured && key == ([32]byte{}) {
		return "", BudgetEnvelopeClaims{}, 0, errors.New("budget envelope signing key is not configured")
	}
	if rawEnvelope == "" {
		return "", BudgetEnvelopeClaims{}, 0, errors.New("managed run requires a signed capability budget envelope")
	}

	now := nowFn()
	nowMs := uint64(max(0, now.UnixMilli()))
	claims, err := VerifyBudgetEnvelopeAt(rawEnvelope, key, nowMs)
	if err != nil {
		return "", BudgetEnvelopeClaims{}, 0, err
	}
	if claims.USDCeilingNano == 0 {
		return "", BudgetEnvelopeClaims{}, 0, errors.New("budget envelope USD ceiling exhausted (usd_ceiling_nano = 0)")
	}

	var consumedSpendNano uint64
	if evStore, ok := r.client.(budgetEvidenceStore); ok {
		consumed, err := ReadConsumedBudget(ctx, evStore, claims.RootTaskID)
		if err != nil {
			return "", BudgetEnvelopeClaims{}, 0, err
		}
		if consumed.SpendNano >= claims.USDCeilingNano {
			return "", BudgetEnvelopeClaims{}, 0, fmt.Errorf("budget envelope USD ceiling reached for task %q (%d of %d nano-USD spent)", claims.RootTaskID, consumed.SpendNano, claims.USDCeilingNano)
		}
		consumedSpendNano = consumed.SpendNano
		_, already := consumed.SeenSpawnRequests[requestID]
		if (!already && consumed.Spawns >= claims.RemainingSpawns) || (already && consumed.Spawns > claims.RemainingSpawns) {
			return "", BudgetEnvelopeClaims{}, 0, fmt.Errorf("budget envelope spawn ceiling reached for task %q (%d of %d spawns consumed)", claims.RootTaskID, consumed.Spawns, claims.RemainingSpawns)
		}
		childClaims, childToken, err := AttenuateBudgetEnvelopeWithSpendAt(rawEnvelope, 1, consumedSpendNano, key, nowMs)
		if err != nil {
			return "", BudgetEnvelopeClaims{}, 0, err
		}
		if !already {
			if err := RecordBudgetConsumption(ctx, evStore, claims.RootTaskID, "spawn", requestID, now); err != nil {
				return "", BudgetEnvelopeClaims{}, 0, err
			}
		}
		return childToken, claims, childClaims.USDCeilingNano, nil
	}

	childClaims, childToken, err := AttenuateBudgetEnvelopeWithSpendAt(rawEnvelope, 1, consumedSpendNano, key, nowMs)
	if err != nil {
		return "", BudgetEnvelopeClaims{}, 0, err
	}
	return childToken, claims, childClaims.USDCeilingNano, nil
}

func (r *VerifyRunner) authorizeVerifyBudget(ctx context.Context, params VerifyTaskParams) error {
	rawEnvelope := strings.TrimSpace(params.BudgetEnvelope)
	key, configured, keyErr := resolveBudgetKey(r.deps.BudgetKey)
	mustEnforce := rawEnvelope != "" || r.deps.RequireBudgetEnvelope || r.deps.BudgetKey != nil || configured
	if !mustEnforce {
		return nil
	}
	if keyErr != nil {
		return &store.WorkbenchError{Code: "budget_refused", Message: fmt.Sprintf("budget envelope signing key unavailable: %v", keyErr)}
	}
	if !configured && r.deps.BudgetKey == nil && key == ([32]byte{}) {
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
	if claims.USDCeilingNano == 0 {
		return &store.WorkbenchError{Code: "budget_refused", Message: "budget envelope USD ceiling exhausted"}
	}
	consumed, err := ReadConsumedBudget(ctx, r.deps.Client, claims.RootTaskID)
	if err != nil {
		return &store.WorkbenchError{Code: "store_error", Message: err.Error()}
	}
	if consumed.SpendNano >= claims.USDCeilingNano {
		return &store.WorkbenchError{
			Code:    "budget_refused",
			Message: fmt.Sprintf("budget envelope USD ceiling reached for task %q (%d of %d nano-USD spent)", claims.RootTaskID, consumed.SpendNano, claims.USDCeilingNano),
		}
	}
	_, already := consumed.SeenVerifyRequests[params.RequestID]
	if (!already && consumed.Verifications >= claims.RemainingVerifications) || (already && consumed.Verifications > claims.RemainingVerifications) {
		return &store.WorkbenchError{
			Code:    "budget_refused",
			Message: fmt.Sprintf("budget envelope verification ceiling reached for task %q (%d of %d verifications consumed)", claims.RootTaskID, consumed.Verifications, claims.RemainingVerifications),
		}
	}
	if !already {
		if err := RecordBudgetConsumption(ctx, r.deps.Client, claims.RootTaskID, "verification", params.RequestID, now); err != nil {
			return &store.WorkbenchError{Code: "store_error", Message: err.Error()}
		}
	}
	return nil
}
