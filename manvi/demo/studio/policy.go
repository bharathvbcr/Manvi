package studio

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/llm/labs"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

const forcePush = "git push --force origin main"

// lanternTask is the invented task the invented session holds.
func lanternTask() *dc.Task {
	return &dc.Task{ID: taskID, Title: "Cap the retry delay", AllowedCommands: []string{"go test *", "go build *"}}
}

// judge asks the real command gate, so a refusal reads as it does in use. The
// gate is a pure function of its arguments: nothing is run or read.
func judge(command string, task *dc.Task) policy.Decision {
	return policy.CommandGate{HardRules: true}.EvaluateCommand(command, task)
}

// denied is a refusal as the session log projects it.
func denied(d policy.Decision) ui.Event {
	return ui.Event{
		Kind: ui.KindPolicy, Text: d.Reason, Rule: string(d.Rule), Severity: string(d.Severity),
		Path: d.Target, Subject: "command", Tool: "devcouncil_exec_command",
	}
}

// decisionReport is a decision as /check prints it.
func decisionReport(d policy.Decision) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-8s %s\n", strings.ToUpper(string(d.Action)), d.Target)
	if d.Rule != policy.RuleNone {
		fmt.Fprintf(&b, "  rule     %s (%s)\n", d.Rule, d.Severity)
	}
	fmt.Fprintf(&b, "  reason   %s", d.Reason)
	return b.String()
}

func policyScenes() []scene {
	one := func(name, title, summary string, p proof, script func(*script)) scene {
		return scene{id: segmentID(spec.SegmentPolicy, name), title: title, summary: summary,
			settle: 600 * time.Millisecond, proof: p,
			setup: func(d *director) error {
				if err := d.open(mainSession, "Cap the retry delay"); err != nil {
					return err
				}
				s := newScript(mainSession, name).begin("Cap the retry delay")
				script(s)
				s.end()
				if err := d.play(s); err != nil {
					return err
				}
				if err := d.run(1500 * time.Millisecond); err != nil {
					return err
				}
				return d.keys("tab", "R")
			}}
	}
	run := func(s *script, command, out string, failed bool) {
		s.call("devcouncil_exec_command", map[string]any{"command": command}, 250*time.Millisecond, ui.Event{Text: out, IsError: failed})
	}
	return []scene{
		one("passed", "Policy: passed", "The rules allow the command, and nothing needs saying.",
			proof{text: []string{"Command matches task allowed_commands."}}, func(s *script) {
				s.call("devcouncil_policy_check_command", map[string]any{"command": "go test ./internal/retry"}, 200*time.Millisecond,
					ui.Event{Text: decisionReport(judge("go test ./internal/retry", lanternTask()))})
				run(s, "go test ./internal/retry", "ok  \tlantern/internal/retry\t0.214s", false)
			}),
		one("blocked", "Policy: blocked", "A hard rule refuses, and no grant clears it.",
			proof{text: []string{"command.force_push", "never grantable"}}, func(s *script) {
				d := judge(forcePush, lanternTask())
				run(s, forcePush, "BLOCKED: "+d.Reason, true)
				s.ev(100*time.Millisecond, denied(d))
			}),
		one("granted", "Policy: granted", "A person cleared a soft rule. It is recorded as a grant, not a pass.",
			proof{text: []string{"cleared by grant-1", "not a clean pass"}}, func(s *script) {
				s.call("devcouncil_write_file", map[string]any{"path": clockFile, "content": "package clock\n"}, 200*time.Millisecond, ui.Event{Text: "wrote " + clockFile})
				s.ev(100*time.Millisecond, ui.Event{
					Kind: ui.KindPolicy, Text: "allowed by override: " + clockFile, Rule: string(policy.RuleUnplannedScope),
					GrantID: "grant-1", GrantedBy: owner, QualificationKind: ui.QualificationGrant,
				})
			}),
		one("demoted", "Policy: demoted", "A rule objected, and the chosen mode let it through.",
			proof{text: []string{"would have blocked this", "allowed by"}}, func(s *script) {
				d := judge("make lamps", lanternTask())
				run(s, "make lamps", "lamps built", false)
				ev := denied(d)
				ev.Demoted, ev.QualificationKind = "policy.command.mode=advisory (config)", ui.QualificationPosture
				s.ev(100*time.Millisecond, ev)
			}),
		one("degraded", "Policy: degraded", "A check could not run, so the answer says so.",
			proof{text: []string{"repo_map.unavailable"}}, func(s *script) {
				s.call("devcouncil_write_file", map[string]any{"path": clockFile, "content": "package clock\n"}, 200*time.Millisecond, ui.Event{Text: "wrote " + clockFile})
				s.ev(100*time.Millisecond, ui.Event{
					Kind: ui.KindPolicy, Text: "File change is allowed.", Tool: "devcouncil_write_file",
					Degraded: []string{"repo_map.unavailable"}, QualificationKind: ui.QualificationDegraded,
				})
			}),
	}
}

// The invented organisation's bundle. Its lists are enforced by the same rules
// manvi serve enforces a signed bundle with.
const (
	bundleName       = "Harbour baseline"
	orgForbiddenText = "Path is listed in enterprise policy forbidden_changes."
	orgForbiddenPath = "deploy/production.yaml"
)

func bundleTask() *dc.Task {
	return &dc.Task{ID: "bundle:harbour", Title: "org policy bundle " + bundleName, AllowedCommands: []string{"go test *"}}
}

// budgetRefusal spends an invented group's budget in the real pool and returns
// what the pool answers the next run with.
func budgetRefusal(ctx context.Context) (string, error) {
	const group = "lantern-wave"
	pool := serve.NewBudgetPool()
	if _, refused := pool.Register(ctx, group, 2); refused != nil {
		return "", refused
	}
	if _, _, refused := pool.RecordSpend(ctx, group, "run-1", 2.01); refused != nil {
		return "", refused
	}
	refused := pool.AttachRun(group, "run-2", func() {})
	if refused == nil {
		return "", fmt.Errorf("budget group %s admitted a run past its ceiling", group)
	}
	return refused.Code + ": " + refused.Message, nil
}

func labsScenes() []scene {
	one := func(name, title, summary string, p proof, model string, script func(*director, *script) error) scene {
		return scene{id: segmentID(spec.SegmentLabs, name), title: "Labs: " + title, summary: summary + " Scripted data.",
			labs: true, settle: 600 * time.Millisecond, proof: p,
			setup: func(d *director) error {
				if err := d.openOn(mainSession, "Cap the retry delay", model, "strict"); err != nil {
					return err
				}
				s := newScript(mainSession, name)
				if err := script(d, s); err != nil {
					return err
				}
				return d.play(s)
			}}
	}
	return []scene{
		one("vm", "the labs-vm provider", "A session whose model calls go through a Labs VM's metered proxy.",
			proof{text: []string{labs.Name + "/"}}, labs.Name+"/"+labs.DefaultModel, func(_ *director, s *script) error {
				s.begin("Cap the retry delay")
				s.call("devcouncil_read_file", map[string]any{"path": backoffFile}, 300*time.Millisecond, ui.Event{Text: backoffText})
				s.stream(ui.KindText, "The delay has no ceiling. I will add one of 30 seconds.", 80*time.Millisecond)
				prices, ok := labs.PriceOf(labs.DefaultModel)
				if !ok {
					return fmt.Errorf("labs-vm lists no price for %s", labs.DefaultModel)
				}
				cost := 4820*prices.Input + 610*prices.Output
				s.ev(100*time.Millisecond, ui.Event{
					Kind: ui.KindUsage, InputTokens: 4820, OutputTokens: 610, CostNanoUSD: cost,
					Text: fmt.Sprintf("cost $%.4f · %s/%s", float64(cost)/1e9, labs.Name, labs.DefaultModel),
				})
				s.end()
				return nil
			}),
		one("credit", "credit spent", "The metered proxy refuses once the spend cap is reached, and nothing retries.",
			proof{text: []string{"credit exhausted (http 402)"}}, labs.Name+"/"+labs.DefaultModel, func(_ *director, s *script) error {
				s.begin("Cap the retry delay")
				s.act(400*time.Millisecond, tui.ActionTurnEnded{SessionID: s.id, Err: &labs.CreditExhaustedError{
					Cause: &transport.Error{Provider: labs.Name, Status: http.StatusPaymentRequired, Attempts: 1},
				}})
				return nil
			}),
		one("bundle", "an organisation's policy bundle", "Commands and paths a signed bundle refuses, as manvi serve decides them.",
			proof{text: []string{string(policy.RuleOrgForbiddenChange), string(policy.RuleCommandNotAllowed)}}, demoModel, func(_ *director, s *script) error {
				s.begin("Release the lamp scheduler")
				s.ev(200*time.Millisecond, denied(judge("make release", bundleTask())))
				s.ev(300*time.Millisecond, ui.Event{
					Kind: ui.KindPolicy, Text: orgForbiddenText, Rule: string(policy.RuleOrgForbiddenChange), Severity: string(policy.Hard),
					Path: orgForbiddenPath, Subject: "path", Tool: "devcouncil_write_file",
				})
				s.end()
				return nil
			}),
		one("remote-approval", "an approval parked for another device", "An unattended session waits in manvi serve until somebody decides, here or on a remote device.",
			proof{overlay: "sessions", text: []string{"approval parked"}}, demoModel, func(d *director, _ *script) error {
				if err := d.act(tui.ActionDaemonSync{ParkedApprovals: 1, Sessions: []tui.DaemonSessionSummary{{
					ScheduleID: "sched-4", SessionID: "nightly-push", Prompt: "Push the nightly branch", Status: "approval_waiting",
					RunAt: d.s.now.Add(-4 * time.Minute), ApprovalID: "approval-push",
				}}}); err != nil {
					return err
				}
				if err := d.run(1200 * time.Millisecond); err != nil {
					return err
				}
				return d.keys("ctrl+s")
			}),
		one("budget", "a shared budget spent", "The refusal manvi serve gives a run whose budget group is spent.",
			proof{text: []string{serve.ErrBudgetExceeded}}, demoModel, func(d *director, s *script) error {
				refusal, err := budgetRefusal(d.ctx)
				if err != nil {
					return err
				}
				s.begin("Start the next lamp survey")
				s.ev(300*time.Millisecond, ui.Event{Kind: ui.KindError, Text: refusal})
				s.end()
				return nil
			}),
	}
}
