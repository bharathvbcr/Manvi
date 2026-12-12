package workflow

import (
	"encoding/json"
	"testing"
)

func TestApplyOverlayReplacesTargetLadder(t *testing.T) {
	base := schemaBase(t)
	base.ID = "bank.balance"
	base.Revision = "1"
	overlay := Overlay{
		SchemaVersion: 1,
		CapabilityID:  "bank.balance",
		Revision:      "1",
		Tenant:        "south",
		Targets: map[string]Selector{
			"search": {
				Strategies: []Selector{{Role: "button", Name: "Find member"}},
				Rationale:  "South labels search as Find member",
				Stability:  "semantic",
			},
		},
	}
	merged, err := ApplyOverlay(base, overlay)
	if err != nil {
		t.Fatal(err)
	}
	if merged.Targets["search"].Primary().Name != "Find member" {
		t.Fatalf("search ladder not replaced: %+v", merged.Targets["search"])
	}
	if merged.Targets["balance"].Primary().Name != "Balance" {
		t.Fatal("untouched target changed")
	}
}

func TestApplyOverlayRejectsUnknownTargetAndWidenLimits(t *testing.T) {
	base := schemaBase(t)
	base.ID = "bank.balance"
	base.Revision = "1"
	base.Limits = DefaultLimits()
	if _, err := ApplyOverlay(base, Overlay{
		SchemaVersion: 1, CapabilityID: "bank.balance", Revision: "1", Tenant: "south",
		Targets: map[string]Selector{"ghost": {Role: "button", Name: "X"}},
	}); err == nil {
		t.Fatal("unknown target accepted")
	}
	wide := DefaultLimits()
	wide.MaxActions = base.Limits.MaxActions + 1
	if _, err := ApplyOverlay(base, Overlay{
		SchemaVersion: 1, CapabilityID: "bank.balance", Revision: "1", Tenant: "south",
		Limits: &wide,
	}); err == nil {
		t.Fatal("widened limits accepted")
	}
}

func TestCompileWithOverlayDigestCoversBaseAndOverlay(t *testing.T) {
	base := schemaBase(t)
	base.ID = "bank.balance"
	base.Revision = "1"
	baseRaw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	overlay := Overlay{
		SchemaVersion: 1,
		CapabilityID:  "bank.balance",
		Revision:      "1",
		Tenant:        "south",
		Targets: map[string]Selector{
			"search": {
				Strategies: []Selector{{Role: "button", Name: "Find member"}, {Identifier: "search.button"}},
				Rationale:  "renamed primary with identifier fallback",
				Stability:  "semantic",
			},
		},
		Limits: &Limits{MaxActions: 20, ActiveSeconds: 300, ObservationAttempts: 3, InterventionSeconds: 600},
	}
	overlayRaw, err := json.Marshal(overlay)
	if err != nil {
		t.Fatal(err)
	}
	p, err := CompileWithOverlay(baseRaw, overlayRaw)
	if err != nil {
		t.Fatal(err)
	}
	want := OverlayDigest(baseRaw, overlayRaw)
	if p.Digest() != want {
		t.Fatalf("digest=%s want=%s", p.Digest(), want)
	}
	baseOnly, err := Compile(baseRaw)
	if err != nil {
		t.Fatal(err)
	}
	if p.Digest() == baseOnly.Digest() {
		t.Fatal("overlay digest collided with base-only digest")
	}
	if p.Capability().Targets["search"].Primary().Name != "Find member" {
		t.Fatal("compiled program missing overlay replacement")
	}
	if p.Capability().Limits.MaxActions != 20 {
		t.Fatalf("limits not narrowed: %+v", p.Capability().Limits)
	}
}

func TestCompileWithOverlayRejectsIdentityMismatch(t *testing.T) {
	base := schemaBase(t)
	base.ID = "bank.balance"
	base.Revision = "1"
	baseRaw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	overlayRaw, err := json.Marshal(Overlay{
		SchemaVersion: 1, CapabilityID: "other", Revision: "1", Tenant: "south",
		Targets: map[string]Selector{"search": {Role: "button", Name: "Search"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = CompileWithOverlay(baseRaw, overlayRaw); err == nil {
		t.Fatal("capability identity mismatch accepted")
	}
}

func TestMaxApprovalRetriesValidationAndOverlayNarrowing(t *testing.T) {
	// Capabilities without max_approval_retries compile cleanly and omit it from JSON.
	base := schemaBase(t)
	base.ID = "bank.balance"
	base.Revision = "1"
	base.Limits = DefaultLimits()
	base.Limits.ObservationAttempts = 4
	baseRaw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(baseRaw)
	if err != nil {
		t.Fatalf("base without max_approval_retries failed to compile: %v", err)
	}
	if p.Capability().Limits.MaxApprovalRetries != 0 || effectiveMaxApprovalRetries(p) != 4 {
		t.Fatalf("expected fallback to ObservationAttempts=4, got cap=%d effective=%d", p.Capability().Limits.MaxApprovalRetries, effectiveMaxApprovalRetries(p))
	}

	// Out-of-range MaxApprovalRetries are rejected by Compile.
	for _, bad := range []int{-1, 6} {
		invalid := base
		invalid.Limits.MaxApprovalRetries = bad
		raw, _ := json.Marshal(invalid)
		if _, err := Compile(raw); err == nil {
			t.Fatalf("Compile accepted out-of-range max_approval_retries=%d", bad)
		}
	}

	// Overlay narrowing implicit cap (4 -> 2) is accepted.
	narrow := base.Limits
	narrow.MaxApprovalRetries = 2
	merged, err := ApplyOverlay(base, Overlay{
		SchemaVersion: 1, CapabilityID: base.ID, Revision: base.Revision, Tenant: "south",
		Limits: &narrow,
	})
	if err != nil {
		t.Fatalf("overlay narrowing implicit max_approval_retries rejected: %v", err)
	}
	if merged.Limits.MaxApprovalRetries != 2 {
		t.Fatalf("expected merged MaxApprovalRetries=2, got %d", merged.Limits.MaxApprovalRetries)
	}

	// Overlay widening implicit cap (4 -> 5) is rejected.
	wideImplicit := base.Limits
	wideImplicit.MaxApprovalRetries = 5
	if _, err := ApplyOverlay(base, Overlay{
		SchemaVersion: 1, CapabilityID: base.ID, Revision: base.Revision, Tenant: "south",
		Limits: &wideImplicit,
	}); err == nil {
		t.Fatal("overlay widening implicit max_approval_retries accepted")
	}

	// Base with explicit MaxApprovalRetries=2: narrowing to 1 accepted, widening to 3 or omitting with ObservationAttempts=3 rejected.
	base.Limits.MaxApprovalRetries = 2
	narrowExplicit := base.Limits
	narrowExplicit.MaxApprovalRetries = 1
	if merged, err := ApplyOverlay(base, Overlay{
		SchemaVersion: 1, CapabilityID: base.ID, Revision: base.Revision, Tenant: "south",
		Limits: &narrowExplicit,
	}); err != nil || merged.Limits.MaxApprovalRetries != 1 {
		t.Fatalf("overlay narrowing explicit max_approval_retries failed: %+v %v", merged.Limits, err)
	}

	wideExplicit := base.Limits
	wideExplicit.MaxApprovalRetries = 3
	if _, err := ApplyOverlay(base, Overlay{
		SchemaVersion: 1, CapabilityID: base.ID, Revision: base.Revision, Tenant: "south",
		Limits: &wideExplicit,
	}); err == nil {
		t.Fatal("overlay widening explicit max_approval_retries accepted")
	}

	implicitWiden := base.Limits
	implicitWiden.ObservationAttempts = 3
	implicitWiden.MaxApprovalRetries = 0
	if _, err := ApplyOverlay(base, Overlay{
		SchemaVersion: 1, CapabilityID: base.ID, Revision: base.Revision, Tenant: "south",
		Limits: &implicitWiden,
	}); err == nil {
		t.Fatal("overlay implicitly widening explicit max_approval_retries via fallback accepted")
	}
}
