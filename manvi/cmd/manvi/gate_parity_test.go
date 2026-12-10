package main

import (
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/flags"
)

// TestGatePolicyParityWithStandaloneDevCouncil verifies that Manvi's
// *flags.Registry adapter (gatePolicySettings) and DevCouncil's standalone
// 12-key loader (gate.Settings) produce identical policy decisions and reports
// across all posture and gate flag combinations, and that runtime flags.Set +
// ReloadPolicy updates are reflected immediately.
func TestGatePolicyParityWithStandaloneDevCouncil(t *testing.T) {
	task := &dc.Task{
		ID: "TASK-PARITY",
		PlannedFiles: []dc.PlannedFile{
			{Path: "src/calc.go", AllowedChange: dc.ChangeModify},
		},
		AllowedCommands: []string{"go test ./..."},
	}

	postures := []string{flags.PostureStrict, flags.PostureDev, flags.PostureYolo}
	modes := []string{"", flags.ModeEnforce, flags.ModeAdvisory, flags.ModeOff}
	hardRulesOpts := []string{"", "true", "false"}

	root := t.TempDir()
	for _, posture := range postures {
		for _, fileMode := range modes {
			for _, cmdMode := range modes {
				for _, hard := range hardRulesOpts {
					cfg := map[string]string{flags.HarnessPosture: posture}
					if fileMode != "" {
						cfg[flags.PolicyFileMode] = fileMode
					}
					if cmdMode != "" {
						cfg[flags.PolicyCommandMode] = cmdMode
					}
					if hard != "" {
						cfg[flags.PolicyHardRules] = hard
					}

					reg := flags.New()
					if err := flags.DefineHarnessFlags(reg); err != nil {
						t.Fatal(err)
					}
					if err := reg.LoadConfig(cfg); err != nil {
						t.Fatal(err)
					}
					manviGate, err := gate.New(gatePolicySettings{reg: reg}, root, nil)
					if err != nil {
						t.Fatal(err)
					}

					dcSettings := gate.NewSettings()
					if err := dcSettings.LoadConfig(cfg); err != nil {
						t.Fatal(err)
					}
					dcGate, err := gate.New(dcSettings, root, nil)
					if err != nil {
						t.Fatal(err)
					}

					for _, path := range []string{"src/calc.go", "internal/unplanned.go", ".env"} {
						md, err := manviGate.EvaluateWrite(path, task, dc.OpWrite)
						if err != nil {
							t.Fatalf("manvi EvaluateWrite(%s): %v", path, err)
						}
						dd, err := dcGate.EvaluateWrite(path, task, dc.OpWrite)
						if err != nil {
							t.Fatalf("dc EvaluateWrite(%s): %v", path, err)
						}
						if md.Action != dd.Action || md.Rule != dd.Rule || md.Severity != dd.Severity || md.Demoted != dd.Demoted {
							t.Fatalf("cfg=%v write %s: manvi=%+v dc=%+v", cfg, path, md, dd)
						}
					}

					for _, cmd := range []string{"go test ./...", "rm -rf /tmp/foo", "echo hi > .env"} {
						md, err := manviGate.EvaluateCommand(cmd, task)
						if err != nil {
							t.Fatalf("manvi EvaluateCommand(%s): %v", cmd, err)
						}
						dd, err := dcGate.EvaluateCommand(cmd, task)
						if err != nil {
							t.Fatalf("dc EvaluateCommand(%s): %v", cmd, err)
						}
						if md.Action != dd.Action || md.Rule != dd.Rule || md.Severity != dd.Severity || md.Demoted != dd.Demoted {
							t.Fatalf("cfg=%v cmd %q: manvi=%+v dc=%+v", cfg, cmd, md, dd)
						}
					}

					mr := manviGate.Report()
					dr := dcGate.Report()
					if mr.Posture != dr.Posture || mr.HardRules != dr.HardRules || mr.Strict() != dr.Strict() ||
						mr.Denied != dr.Denied || mr.Demoted != dr.Demoted || mr.Clean != dr.Clean {
						t.Fatalf("cfg=%v report mismatch: manvi=%+v dc=%+v", cfg, mr, dr)
					}
				}
			}
		}
	}

	// Verify runtime flags.Set + ReloadPolicy reflects changes on next evaluation.
	reg := flags.New()
	if err := flags.DefineHarnessFlags(reg); err != nil {
		t.Fatal(err)
	}
	if err := reg.LoadConfig(map[string]string{flags.HarnessPosture: flags.PostureStrict}); err != nil {
		t.Fatal(err)
	}
	g, err := gate.New(gatePolicySettings{reg: reg}, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	d1, err := g.EvaluateWrite("internal/unplanned.go", task, dc.OpWrite)
	if err != nil || !d1.Blocked() {
		t.Fatalf("strict write should block, got %+v (%v)", d1, err)
	}
	if err := reg.Set(flags.Human, flags.PolicyFileMode, flags.ModeAdvisory); err != nil {
		t.Fatal(err)
	}
	d2, err := g.EvaluateWrite("internal/unplanned.go", task, dc.OpWrite)
	if err != nil || d2.Blocked() {
		t.Fatalf("after runtime Set(advisory) write should be demoted, got %+v (%v)", d2, err)
	}
	if err := reg.Set(flags.Human, flags.GrantsAgentEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	if err := g.ReloadPolicy(); err != nil {
		t.Fatal(err)
	}
	if g.Ledger.AgentMayGrant(d1.Rule) {
		t.Fatal("ReloadPolicy did not disable agent grants after runtime Set")
	}
}
