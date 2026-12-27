package studio

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// The invented project. "lantern" schedules the lamps of a lighthouse; nobody
// and nothing named here exists.
const (
	projectRoot  = "/home/demo/lantern"
	demoModel    = "local/demo-coder"
	branch       = "lan-12-cap-retry"
	taskID       = "LAN-12"
	owner        = "ines"
	backoffFile  = "internal/retry/backoff.go"
	clockFile    = "internal/clock/clock.go"
	imageFile    = "docs/lamp.png"
	planArtifact = "implementation_plan"

	mainSession   = "lantern-1"
	secondSession = "lantern-2"
	thirdSession  = "lantern-3"
)

const oldDelay = `func Delay(attempt int) time.Duration {
	return base << attempt
}`

const newDelay = `func Delay(attempt int) time.Duration {
	if attempt < 0 || attempt > maxShift {
		return ceiling
	}
	return min(base<<attempt, ceiling)
}`

const backoffText = `// Package retry spaces out attempts to reach a lamp.
package retry

import "time"

const (
	base     = 250 * time.Millisecond
	ceiling  = 30 * time.Second
	maxShift = 12
)

// Delay is how long to wait before the given attempt.
` + newDelay + "\n"

const planText = `# Cap the retry delay

1. Give Delay a ceiling of 30 seconds.
2. Refuse a shift that would overflow.
3. Test the first, last and out-of-range attempts.
`

type projectFile struct{ path, text string }

func projectFiles() []projectFile {
	return []projectFile{
		{backoffFile, backoffText},
		{"internal/retry/backoff_test.go", "package retry\n\nimport \"testing\"\n\nfunc TestDelayIsCapped(t *testing.T) {\n\tif got := Delay(64); got != ceiling {\n\t\tt.Fatalf(\"Delay(64) = %s, want %s\", got, ceiling)\n\t}\n}\n"},
		{clockFile, "// Package clock reads the tower's clock.\npackage clock\n"},
		{"internal/lamp/schedule.go", "// Package lamp decides when each lamp is lit.\npackage lamp\n"},
		{"cmd/lantern/main.go", "// Command lantern runs the lamp scheduler.\npackage main\n\nfunc main() {}\n"},
		{"README.md", "# lantern\n\nLights the lamps of an invented lighthouse on time.\n"},
	}
}

// sessionStart is the banner every invented session opens with.
func sessionStart(model, posture string) ui.Event {
	return ui.Event{
		Kind: ui.KindSessionStart, Posture: posture, Model: model,
		WorkspaceRoot: projectRoot, GitBranch: branch,
	}
}

// usage is a turn's spend. A local model has no price table, which is said in
// the words the harness uses for it.
func usage(in, out int) ui.Event {
	return ui.Event{
		Kind: ui.KindUsage, InputTokens: in, OutputTokens: out, UnpricedSteps: 3,
		Text: "cost unpriced (3 step(s), no price table) · " + demoModel,
	}
}

const thinking = "The delay doubles on every attempt and nothing stops it. " +
	"By attempt twenty it is three days, and a large enough shift overflows to a negative wait. " +
	"A ceiling fixes both, as long as the shift is checked first."

const fixedReply = "`Delay` now stops at 30 seconds and refuses a shift that would overflow.\n\n" +
	"| attempt | before | after |\n|---|---|---|\n| 3 | 2s | 2s |\n| 10 | 4m16s | 30s |\n| 64 | overflow | 30s |\n\n" +
	"Run the whole suite before merging:\n\n```bash\ngo test ./...\n```\n"

// fixTurn is the turn most segments show: read, think, edit, test, answer.
func fixTurn(session, turn, prompt string) *script {
	s := newScript(session, turn).begin(prompt)
	s.stream(ui.KindReasoning, thinking, 90*time.Millisecond)
	s.call("devcouncil_read_file", map[string]any{"path": backoffFile}, 300*time.Millisecond, ui.Event{Text: backoffText})
	s.act(0, tui.ActionLiveUsage{SessionID: session, InputTokens: 3180, OutputTokens: 160})
	s.stream(ui.KindText, "The delay has no ceiling. I will add one and test the edges.", 70*time.Millisecond)
	s.call("devcouncil_patch_file", map[string]any{
		"path": backoffFile, "start_line": 12, "target_content": oldDelay, "replacement_content": newDelay,
	}, 250*time.Millisecond, ui.Event{Text: "patched " + backoffFile})
	s.act(0, tui.ActionLiveUsage{SessionID: session, InputTokens: 4020, OutputTokens: 390})
	s.call("devcouncil_exec_command", map[string]any{"command": "go test ./internal/retry"}, 900*time.Millisecond,
		ui.Event{Text: "ok  \tlantern/internal/retry\t0.214s"})
	s.stream(ui.KindText, fixedReply, 60*time.Millisecond)
	s.ev(80*time.Millisecond, usage(4820, 610))
	return s.end()
}

// chatTurn answers anything the script has no better turn for, and says so.
func chatTurn(session, turn, prompt string, images int) *script {
	s := newScript(session, turn).begin(prompt)
	s.call("devcouncil_read_file", map[string]any{"path": "README.md"}, 250*time.Millisecond,
		ui.Event{Text: "# lantern"})
	reply := "This is a scripted demo, so no model read that. In a real session the answer appears here as it is written."
	if images > 0 {
		reply = fmt.Sprintf("This is a scripted demo, so no model saw the %d attached image(s).", images)
	}
	s.stream(ui.KindText, reply, 60*time.Millisecond)
	s.ev(80*time.Millisecond, usage(1210, 48))
	return s.end()
}

// turnFor picks the scripted turn for a prompt.
func turnFor(session, turn, prompt string, images int) *script {
	lower := strings.ToLower(prompt)
	for _, word := range []string{"retry", "delay", "backoff"} {
		if strings.Contains(lower, word) {
			return fixTurn(session, turn, prompt)
		}
	}
	return chatTurn(session, turn, prompt, images)
}

// daemonSessions is the invented queue of a local manvi serve daemon.
func daemonSessions(now time.Time) []tui.DaemonSessionSummary {
	return []tui.DaemonSessionSummary{
		{ScheduleID: "sched-1", SessionID: "nightly-deps", Prompt: "Check the dependencies for updates", Status: "pending", RunAt: now.Add(90 * time.Minute)},
		{ScheduleID: "sched-2", SessionID: "lamp-audit", Prompt: "Audit the lamp schedule", Status: "running", RunAt: now.Add(-2 * time.Minute)},
		{ScheduleID: "sched-3", SessionID: "release-notes", Prompt: "Draft the release notes", Status: "completed", RunAt: now.Add(-3 * time.Hour)},
	}
}

// demoImage draws a small lamp, so no file is needed to show an attachment.
func demoImage() (ui.ImageAttachment, error) {
	const side = 48
	img := image.NewRGBA(image.Rect(0, 0, side, side))
	for y := range side {
		for x := range side {
			dx, dy := x-side/2, y-side/2
			c := color.RGBA{R: 13, G: 17, B: 23, A: 255}
			if d := dx*dx + dy*dy; d < 100 {
				c = color.RGBA{R: 255, G: 214, B: 102, A: 255}
			} else if d < 400 {
				c = color.RGBA{R: 120, G: 86, B: 28, A: 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var raw bytes.Buffer
	if err := png.Encode(&raw, img); err != nil {
		return ui.ImageAttachment{}, fmt.Errorf("drawing the demo image: %w", err)
	}
	return ui.ImageAttachment{
		MediaType: "image/png", Width: side, Height: side, ByteSize: raw.Len(),
		Alt: "a lit lamp", Source: imageFile, Data: raw.Bytes(),
	}, nil
}
