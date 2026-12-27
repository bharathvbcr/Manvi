package studio

import (
	"time"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
)

// commandDemo is one host command: what is typed, what it prints for the
// invented project, and a piece of that to look for.
type commandDemo struct {
	name, args, summary, output, proof string
}

// commandDemos scripts every command the real host answers. A command the host
// gains and this table lacks is reported by Uncovered.
func commandDemos() []commandDemo {
	return []commandDemo{
		{"doctor", "", "Checks the configuration, the task store and the gates.",
			"manvi doctor\n\n  posture         strict (default)\n  file gate       enforce (default)\n  command gate    enforce (default)\n  hard rules      on (default)\n  provider        local (config)\n  model           demo-coder (config)", "command gate"},
		{"compact", "", "Summarises the conversation to free context.",
			"compacted 14 message(s): about 9200 tokens of conversation are now 610; a request is about 4100 with the prompt and tools\n\nThe retry delay now stops at 30 seconds.", "compacted 14 message(s)"},
		{"flags", "", "Lists safety settings, their values and where each came from.",
			"! harness.posture                    strict         default     startup\n! policy.command.mode                enforce        default     human\n! policy.file.mode                   enforce        default     human\n\n(showing safety flags and anything moved off its default; --all for everything)", "policy.command.mode"},
		{"providers", "", "Lists model providers and whether each can be used.",
			"  anthropic       no credential\n  openai          no credential\n  local models    1 server on 127.0.0.1:8080", "local models"},
		{"agents", "", "Lists the sub-agent roles and their tiers.",
			"agents — role → tier → model on provider local\n\n  ROLE             TIER     MODEL                        WRITES\n  (main agent)     main     demo-coder                   yes\n  research         light    demo-coder                   no\n  builder          heavy    demo-coder                   yes\n  critic           heavy    demo-coder                   no", "research"},
		{"budget", "", "Shows hosted spend against its limit.",
			"budget\n\n  limit      $5.00\n  spent      $0.42 over 18 requests, priced from reported usage\n  in flight  $0.00 over 0 attempts\n  remaining  $4.58\n\n  This ledger counts only requests Manvi metered; each provider's console shows the account balance.", "over 18 requests"},
		{"local", "", "Finds model servers on this machine.",
			"local model servers\n\n  http://127.0.0.1:8080/v1\n    1 model: demo-coder", "local model servers"},
		{"use", "", "Shows or switches the model server in use.",
			"manvi runs on local (from config)\nmodel  demo-coder (from config)", "manvi runs on local"},
		{"tiers", "", "Shows which model serves each tier.",
			"tier profile on local\n\n  light    demo-coder   effort low\n  heavy    demo-coder   effort high", "tier profile on local"},
		{"version", "", "Shows the build.",
			"manvi\n  version    demo\n  revision   not recorded in a demo", "revision"},
		{"pull", "", "Fast-forwards the current branch.",
			"Already up to date.", "Already up to date."},
		{"push", "", "Pushes the current branch to its upstream.",
			"To git.example.com:lantern.git\n   4f1c2ab..9d03e7c  " + branch + " -> " + branch, "9d03e7c"},
		{"issues", "", "Lists open issues.",
			"#12  Cap the retry delay\n#15  The tower clock drifts in winter", "#15"},
		{"tools", "", "Lists the native tools.",
			"devcouncil_read_file      read a file in the workspace\ndevcouncil_patch_file     edit part of a file\ndevcouncil_exec_command   run a command under policy", "devcouncil_patch_file"},
		{"lease", "list", "Shows who holds which task.",
			taskID + "         " + owner + "             expires 2026-01-12T10:30:00Z", "expires"},
		{"check", "--cmd \"go test ./...\"", "Asks the gate about a write or a command first.",
			decisionReport(judge("go test ./...", lanternTask())), "ALLOW"},
		{"allow", clockFile + " --reason \"needed for the test\"", "Records a person's override of a soft rule.",
			"granted grant-1\n  rule    scope.unplanned\n  target  " + clockFile + "\n  by      " + owner + "\n  reason  needed for the test\n  expires 2026-01-12T10:30:00Z", "granted grant-1"},
		{"tool", "devcouncil_list_dir --json {\"path\":\"internal\"}", "Calls one native tool.",
			"clock/\nlamp/\nretry/", "clock/"},
		{"map", "status", "Shows the repository index.",
			"  index         generation 7 — 41 symbols, 96 edges", "generation 7"},
		{"probe", "local", "Sends one small request to a provider.",
			"probing local/demo-coder\n\n  reply        \"ready\"\n  tool call    manvi_probe_echo (parsed by the server)", "manvi_probe_echo"},
		{"reflect", "--session " + mainSession, "Keeps a lesson from the session.",
			"stored retry-ceilings (revision 1) in library lantern from session " + mainSession + "\n  cue: a delay that doubles needs a ceiling", "stored retry-ceilings"},
		{"gusset-check", "", "Checks the linked Rust engine.",
			"gusset-check: ok (parity, match-any, panic firewall)", "gusset-check: ok"},
		{"schedule", "list", "Lists sessions that will resume unattended.",
			"sched-1  pending  nightly-deps  Check the dependencies for updates", "nightly-deps"},
		{"logo", "", "Prints the logo.",
			"MANVI", "MANVI"},
	}
}

func commandOutput(name string) (string, bool) {
	for _, c := range commandDemos() {
		if c.name == name {
			return c.output, true
		}
	}
	return "", false
}

func commandScenes() []scene {
	var out []scene
	for _, c := range commandDemos() {
		text := "/" + c.name
		if c.args != "" {
			text += " " + c.args
		}
		out = append(out, scene{
			id: segmentID(spec.SegmentCommand, c.name), title: "/" + c.name, summary: c.summary,
			settle: 200 * time.Millisecond, proof: proof{idle: true, text: []string{c.proof}},
			setup: func(d *director) error {
				if err := d.open(mainSession, "Cap the retry delay"); err != nil {
					return err
				}
				if err := d.typed(text); err != nil {
					return err
				}
				if err := d.keys("enter"); err != nil {
					return err
				}
				return d.run(500 * time.Millisecond)
			},
		})
	}
	return out
}
