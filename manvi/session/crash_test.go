package session

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

const (
	crashDirEnv  = "MANVI_SESSION_CRASH_DIR"
	crashStepEnv = "MANVI_SESSION_CRASH_STEP"
	crashModeEnv = "MANVI_SESSION_CRASH_MODE"
	crashID      = "c0ffee"
)

func appendTurn(t *testing.T, log *Log, text string) {
	t.Helper()
	benchAppend(t, log, TurnStart, nil)
	benchAppend(t, log, UserMessage, MessageData{Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}}})
}

// TestSaveKillChild is the process TestASaveKilledPartWayLeavesALoadableSession
// kills. It resumes the session, appends one turn and saves it, and SIGKILLs
// itself on reaching the named write step, so no deferred cleanup runs and the
// directory is left exactly as that step left it.
func TestSaveKillChild(t *testing.T) {
	dir, step := os.Getenv(crashDirEnv), os.Getenv(crashStepEnv)
	if dir == "" || step == "" {
		t.Skip("only run as the child of the kill test")
	}
	mode := os.Getenv(crashModeEnv)
	store := NewStore(dir)
	if mode == "compact" {
		// Force checkpoint compaction so writeNew crash points are exercised.
		store.setCompactionLimits(1, 0)
	}
	log, _, err := store.Load(crashID)
	if err != nil {
		t.Fatal(err)
	}
	appendTurn(t, log, "the interrupted turn")
	store.writeStep = func(at string) {
		if at == step {
			// SIGKILL on unix, TerminateProcess on Windows: either way no
			// deferred cleanup runs.
			if self, err := os.FindProcess(os.Getpid()); err == nil {
				_ = self.Kill()
			}
			select {} // the kill is on its way; never run past the step
		}
	}
	if _, err := store.Save(crashID, log); err != nil {
		t.Fatal(err)
	}
	t.Fatalf("the save finished without reaching step %q (mode %q)", step, mode)
}

// A save is either a checkpoint compaction (published only once its bytes are
// on disk via writeNew) or a journal append (appended and synced via
// appendWALFrame). Killing the writer at any step of either path must leave a
// session that loads cleanly with whole turns and intact checksums, and can be
// resumed and saved again.
func TestASaveKilledPartWayLeavesALoadableSession(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns and kills processes")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("checkpoint_compaction", func(t *testing.T) {
		// wantTurns is what Load must return: the seeded two turns until the
		// link publishes the new generation, three from then on.
		steps := []struct {
			step      string
			wantTurns int
		}{
			{"created", 2}, {"written", 2}, {"synced", 2}, {"linked", 3}, {"published", 3},
		}
		for _, tc := range steps {
			t.Run(tc.step, func(t *testing.T) {
				dir := t.TempDir()
				seed := NewStore(dir)
				log := NewLog()
				appendTurn(t, log, "first")
				if _, err := seed.Save(crashID, log); err != nil {
					t.Fatal(err)
				}
				appendTurn(t, log, "second")
				if _, err := seed.Save(crashID, log); err != nil {
					t.Fatal(err)
				}

				cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestSaveKillChild$", "-test.count=1")
				cmd.Env = append(os.Environ(), crashDirEnv+"="+dir, crashStepEnv+"="+tc.step, crashModeEnv+"=compact")
				err := cmd.Run()
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatalf("the child was not killed: %v", err)
				}
				if runtime.GOOS != "windows" {
					if ws, ok := exit.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
						t.Fatalf("the child did not die by SIGKILL at step %q: %v", tc.step, exit)
					}
				}

				check := func(label string) int {
					t.Helper()
					store := NewStore(dir)
					got, report, err := store.Load(crashID)
					if err != nil {
						t.Fatalf("%s: a save killed at %q left an unloadable session: %v", label, tc.step, err)
					}
					if report.Turns != tc.wantTurns {
						t.Fatalf("%s: killed at %q, Load returned %d turns (generation %d), want %d",
							label, tc.step, report.Turns, report.Generation, tc.wantTurns)
					}
					msgs, err := got.DeriveMessages()
					if err != nil || len(msgs) != report.Turns {
						t.Fatalf("%s: loaded %d messages for %d turns, err %v", label, len(msgs), report.Turns, err)
					}
					return report.Generation
				}
				generation := check("after the kill")

				// A kill during the write itself leaves a torn temp file rather
				// than an empty or whole one. It is not a generation, so tearing
				// it further must change nothing.
				var tmps []string
				if tc.wantTurns == 2 {
					tmps, err = filepath.Glob(filepath.Join(dir, ".session-*.tmp"))
					if err != nil {
						t.Fatal(err)
					}
					if len(tmps) != 1 {
						t.Fatalf("killed at %q: %d temp files left, want 1", tc.step, len(tmps))
					}
				}
				for _, tmp := range tmps {
					info, err := os.Stat(tmp)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.Truncate(tmp, info.Size()/2); err != nil {
						t.Fatal(err)
					}
				}
				check("with the temp file torn")

				// The next run resumes from what survived and saves on top of it.
				store := NewStore(dir)
				store.setCompactionLimits(1, 0)
				resumed, _, err := store.Load(crashID)
				if err != nil {
					t.Fatal(err)
				}
				appendTurn(t, resumed, "resumed")
				report, err := store.Save(crashID, resumed)
				if err != nil {
					t.Fatalf("resuming after a kill at %q: %v", tc.step, err)
				}
				if report.Generation != generation+1 {
					t.Fatalf("resumed save is generation %d, want %d", report.Generation, generation+1)
				}
			})
		}
	})

	t.Run("journal_append", func(t *testing.T) {
		steps := []struct {
			step          string
			wantTurns     int
			tearLastFrame bool
		}{
			{"wal_opened", 2, false},
			{"wal_written", 3, true},
			{"wal_synced", 3, false},
			{"wal_published", 3, false},
		}
		for _, tc := range steps {
			t.Run(tc.step, func(t *testing.T) {
				dir := t.TempDir()
				seed := NewStore(dir)
				log := NewLog()
				appendTurn(t, log, "first")
				if _, err := seed.Save(crashID, log); err != nil {
					t.Fatal(err)
				}
				appendTurn(t, log, "second")
				if _, err := seed.Save(crashID, log); err != nil {
					t.Fatal(err)
				}
				walPath := filepath.Join(dir, walName(crashID, 1))
				beforeInfo, err := os.Stat(walPath)
				if err != nil {
					t.Fatalf("expected seeded WAL at %s: %v", walPath, err)
				}
				beforeSize := beforeInfo.Size()

				cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestSaveKillChild$", "-test.count=1")
				cmd.Env = append(os.Environ(), crashDirEnv+"="+dir, crashStepEnv+"="+tc.step, crashModeEnv+"=wal")
				err = cmd.Run()
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatalf("the child was not killed: %v", err)
				}
				if runtime.GOOS != "windows" {
					if ws, ok := exit.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
						t.Fatalf("the child did not die by SIGKILL at step %q: %v", tc.step, exit)
					}
				}

				// Verify the session loads cleanly immediately after the kill.
				got, report, err := NewStore(dir).Load(crashID)
				if err != nil {
					t.Fatalf("after kill at %q: Load failed: %v", tc.step, err)
				}
				if report.Turns != tc.wantTurns {
					t.Fatalf("after kill at %q: Load returned %d turns, want %d", tc.step, report.Turns, tc.wantTurns)
				}
				msgs, err := got.DeriveMessages()
				if err != nil || len(msgs) != report.Turns {
					t.Fatalf("after kill at %q: loaded %d messages for %d turns, err %v", tc.step, len(msgs), report.Turns, err)
				}

				expectedAfterResume := tc.wantTurns + 1
				if tc.tearLastFrame {
					// Simulate a torn write of the third turn's WAL frame by
					// truncating halfway through the newly appended bytes.
					afterInfo, err := os.Stat(walPath)
					if err != nil {
						t.Fatal(err)
					}
					if afterInfo.Size() <= beforeSize {
						t.Fatalf("wal_written did not grow WAL: before=%d after=%d", beforeSize, afterInfo.Size())
					}
					tornSize := beforeSize + (afterInfo.Size()-beforeSize)/2
					if err := os.Truncate(walPath, tornSize); err != nil {
						t.Fatal(err)
					}
					gotTorn, tornReport, err := NewStore(dir).Load(crashID)
					if err != nil {
						t.Fatalf("with torn WAL frame: Load failed: %v", err)
					}
					if tornReport.Turns != 2 {
						t.Fatalf("with torn WAL frame: Load returned %d turns, want 2", tornReport.Turns)
					}
					if msgs, err := gotTorn.DeriveMessages(); err != nil || len(msgs) != 2 {
						t.Fatalf("with torn WAL frame: DeriveMessages returned %d, err %v", len(msgs), err)
					}
					expectedAfterResume = 3
				}

				// The next run resumes from what survived and saves on top of it.
				store := NewStore(dir)
				resumed, _, err := store.Load(crashID)
				if err != nil {
					t.Fatal(err)
				}
				appendTurn(t, resumed, "resumed")
				if _, err := store.Save(crashID, resumed); err != nil {
					t.Fatalf("resuming after a kill at %q: %v", tc.step, err)
				}
				finalLog, finalReport, err := NewStore(dir).Load(crashID)
				if err != nil {
					t.Fatalf("final Load after resume at %q: %v", tc.step, err)
				}
				if finalReport.Turns != expectedAfterResume {
					t.Fatalf("final Load after resume at %q: got %d turns, want %d", tc.step, finalReport.Turns, expectedAfterResume)
				}
				if msgs, err := finalLog.DeriveMessages(); err != nil || len(msgs) != expectedAfterResume {
					t.Fatalf("final DeriveMessages after resume at %q: got %d, err %v", tc.step, len(msgs), err)
				}
			})
		}
	})
}
