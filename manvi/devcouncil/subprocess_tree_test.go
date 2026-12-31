package devcouncil

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// On every platform: a command that reached its limit takes along what it
// started, and does not only stop being waited for.
func TestRunProcTimeoutEndsWhatTheCommandStarted(t *testing.T) {
	late := filepath.Join(t.TempDir(), "late")
	script := "(sleep 3; : > '" + filepath.ToSlash(late) + "') & sleep 30"
	start := time.Now()
	res := runProc(t.Context(), procSpec{
		argv:    []string{"sh", "-c", script},
		env:     childenv.Inherit(),
		timeout: time.Second,
	})
	if !res.timedOut {
		t.Fatalf("runProc = %+v, want a timeout", res)
	}
	time.Sleep(time.Until(start.Add(4 * time.Second)))
	if _, err := os.Stat(late); err == nil {
		t.Fatal("what the command started went on after its limit")
	}
}
