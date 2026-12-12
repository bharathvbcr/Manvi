package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

type approvalSafetyContract struct {
	SchemaVersion                   int    `json:"schema_version"`
	Owner                           string `json:"owner"`
	QuietGateMs                     int    `json:"quiet_gate_ms"`
	DefaultOption                   string `json:"default_option"`
	RequireNonEmptyAllowReason      bool   `json:"require_non_empty_allow_reason"`
	RequireNonEmptyWriteIn          bool   `json:"require_non_empty_write_in"`
	RejectBlankGrantReason          bool   `json:"reject_blank_grant_reason"`
	DisarmAllowOnHiddenBytes        bool   `json:"disarm_allow_on_hidden_bytes"`
	DisarmAllowOnUnreadSubject      bool   `json:"disarm_allow_on_unread_subject"`
	SubjectRowBudget                int    `json:"subject_row_budget"`
	DiffPreviewCollapsedLines       int    `json:"diff_preview_collapsed_lines"`
	DiffPreviewExpandedLines        int    `json:"diff_preview_expanded_lines"`
	LeaveResetsQuietGate            bool   `json:"leave_resets_quiet_gate"`
	ReturnDropsFirstInput           bool   `json:"return_drops_first_input"`
	MultiSelectRequiresExplicitTick bool   `json:"multi_select_requires_explicit_tick"`
	ModalKeys                       struct {
		Confirm           []string `json:"confirm"`
		Deny              []string `json:"deny"`
		NextOption        []string `json:"next_option"`
		PrevOption        []string `json:"prev_option"`
		ToggleSelect      []string `json:"toggle_select"`
		ToggleDiff        []string `json:"toggle_diff"`
		ScrollSubjectUp   []string `json:"scroll_subject_up"`
		ScrollSubjectDown []string `json:"scroll_subject_down"`
		DirectPickRange   []string `json:"direct_pick_range"`
	} `json:"modal_keys"`
}

func TestApprovalSafetyContractParity(t *testing.T) {
	contractPath := filepath.Join("..", "..", "..", "contracts", "approval.safety.schema.json")
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatalf("read %s: %v", contractPath, err)
	}
	var c approvalSafetyContract
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse %s: %v", contractPath, err)
	}

	if c.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d, want 1", c.SchemaVersion)
	}
	if c.Owner != "Manvi" {
		t.Fatalf("owner = %q, want Manvi", c.Owner)
	}
	if time.Duration(c.QuietGateMs)*time.Millisecond != approvalQuiet {
		t.Fatalf("quiet_gate_ms = %d, approvalQuiet = %v", c.QuietGateMs, approvalQuiet)
	}
	if c.SubjectRowBudget != subjectRowBudget {
		t.Fatalf("subject_row_budget = %d, subjectRowBudget = %d", c.SubjectRowBudget, subjectRowBudget)
	}
	if c.DefaultOption != "deny" {
		t.Fatalf("default_option = %q, want deny", c.DefaultOption)
	}

	// Verify CtxApproval bindings match contract modal_keys.
	approvalKeys := func(cmd Cmd) []string {
		for _, b := range bindings {
			if b.Ctx == CtxApproval && b.Cmd == cmd {
				return b.Keys
			}
		}
		return nil
	}
	keyChecks := []struct {
		name string
		got  []string
		want []string
	}{
		{"confirm", approvalKeys(CmdAccept), c.ModalKeys.Confirm},
		{"deny", approvalKeys(CmdDismiss), c.ModalKeys.Deny},
		{"next_option", approvalKeys(CmdNextItem), c.ModalKeys.NextOption},
		{"prev_option", approvalKeys(CmdPrevItem), c.ModalKeys.PrevOption},
		{"toggle_select", approvalKeys(CmdToggleSelect), c.ModalKeys.ToggleSelect},
		{"toggle_diff", approvalKeys(CmdToggleApprovalDiff), c.ModalKeys.ToggleDiff},
		{"scroll_subject_up", approvalKeys(CmdPageUp), c.ModalKeys.ScrollSubjectUp},
		{"scroll_subject_down", approvalKeys(CmdPageDown), c.ModalKeys.ScrollSubjectDown},
	}
	for _, tc := range keyChecks {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("modal_keys.%s: TUI has %v, contract has %v", tc.name, tc.got, tc.want)
		}
	}

	// Verify default option is deny.
	card := NewApprovalCard(ui.Request{
		Rule:      "shell.exec",
		Severity:  "high",
		Subject:   "command",
		Path:      "git status",
		Grantable: true,
	}, make(chan ui.Decision, 1))
	opts := card.options()
	if len(opts) < 2 || !strings.HasPrefix(opts[0], "deny") {
		t.Fatalf("first option = %q, want deny prefix", opts[0])
	}

	// Verify quiet gate + leave + return first-input drop.
	now := time.Unix(1000, 0)
	card.clock = func() time.Time { return now }
	card.markPainted()
	if card.admit() {
		t.Fatal("admit() allowed input before quiet_gate_ms elapsed")
	}
	now = now.Add(time.Duration(c.QuietGateMs) * time.Millisecond)
	if !card.admit() {
		t.Fatal("admit() rejected input after quiet_gate_ms elapsed")
	}
	if c.LeaveResetsQuietGate {
		card.leave()
		card.markPainted()
		now = now.Add(time.Duration(c.QuietGateMs) * time.Millisecond)
		if c.ReturnDropsFirstInput && card.admit() {
			t.Fatal("admit() failed to drop first input after leave() and return")
		}
		now = now.Add(time.Duration(c.QuietGateMs) * time.Millisecond)
		if !card.admit() {
			t.Fatal("admit() failed to re-arm after quiet_gate_ms following return drop")
		}
	}

	// Verify empty allow reason is rejected.
	if c.RequireNonEmptyAllowReason {
		card.option = 1
		if _, ok := card.Accept(); ok {
			t.Fatal("Accept() resolved on choose stage instead of entering reason stage")
		}
		card.reason.SetValue("   ")
		if _, ok := card.Accept(); ok {
			t.Fatal("Accept() allowed blank justification reason")
		}
		card.reason.SetValue("verified safe command")
		dec, ok := card.Accept()
		if !ok || !dec.Allow {
			t.Fatalf("Accept() with non-empty reason = (%+v, %v), want allow", dec, ok)
		}
	}

	// Verify unread subject & hidden subject disarm Allow.
	if c.DisarmAllowOnUnreadSubject {
		longCmd := strings.Repeat("echo line && ", 120)
		longCard := NewApprovalCard(ui.Request{
			Rule:      "shell.exec",
			Severity:  "high",
			Subject:   "command",
			Path:      longCmd,
			Grantable: true,
		}, make(chan ui.Decision, 1))
		longCard.option = 1
		if !longCard.SubjectUnread() {
			t.Fatal("expected long subject to start unread")
		}
		if _, ok := longCard.Accept(); ok || longCard.stage == stageReason {
			t.Fatal("Accept() allowed advancing to reason stage while subject is unread")
		}
	}

	if c.DisarmAllowOnHiddenBytes {
		hiddenCard := NewApprovalCard(ui.Request{
			Rule:      "shell.exec",
			Severity:  "high",
			Subject:   "command",
			Path:      "git status",
			Grantable: true,
		}, make(chan ui.Decision, 1))
		hiddenCard.subjectHidden = true
		hiddenCard.option = 1
		if _, ok := hiddenCard.Accept(); ok || hiddenCard.stage == stageReason {
			t.Fatal("Accept() allowed advancing to reason stage while subjectHidden is true")
		}
	}

	// Verify multi-select requires explicit tick and empty write-in is rejected.
	qCard := NewApprovalCard(ui.Request{
		Reason:      "Pick targets",
		Choices:     []string{"Alpha", "Beta"},
		MultiSelect: true,
		Grantable:   true,
	}, make(chan ui.Decision, 1))
	if c.MultiSelectRequiresExplicitTick {
		if _, ok := qCard.Accept(); ok {
			t.Fatal("multi-select Accept() succeeded with nothing ticked")
		}
		if !qCard.Toggle() {
			t.Fatal("Toggle() failed on multi-select option 0")
		}
		dec, ok := qCard.Accept()
		if !ok || !dec.Allow || len(dec.Chosen) != 1 || dec.Chosen[0] != "Alpha" {
			t.Fatalf("multi-select Accept() after tick = (%+v, %v)", dec, ok)
		}
	}
	if c.RequireNonEmptyWriteIn {
		wCard := NewApprovalCard(ui.Request{
			Reason:    "Pick one",
			Choices:   []string{"Alpha"},
			Grantable: true,
		}, make(chan ui.Decision, 1))
		wCard.option = 1 // writeInOption
		if _, ok := wCard.Accept(); ok || wCard.stage != stageReason {
			t.Fatal("write-in option did not enter reason stage")
		}
		wCard.reason.SetValue("   ")
		if _, ok := wCard.Accept(); ok {
			t.Fatal("empty write-in was accepted")
		}
	}
}
