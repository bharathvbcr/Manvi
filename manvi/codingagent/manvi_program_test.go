package codingagent

import (
	"context"
	"strings"
	"testing"
)

// StartManvi starts the worker the host named and nothing else: with no
// Program, or a bare name a PATH lookup would resolve, it refuses before any
// process starts instead of falling back to os.Executable or exec.LookPath.
func TestStartManviRefusesAMissingOrRelativeProgram(t *testing.T) {
	for _, program := range []string{"", "   ", "manvi", "./manvi"} {
		s, err := StartManvi(context.Background(), Options{
			Provider: "manvi",
			Program:  program,
			Cwd:      t.TempDir(),
			Mode:     "inspect",
		})
		if err == nil {
			if s != nil {
				_, _ = s.Close()
			}
			t.Fatalf("StartManvi(Program=%q) started a worker, want a refusal", program)
		}
		if s != nil {
			t.Fatalf("StartManvi(Program=%q) returned a session with its error", program)
		}
		if !strings.Contains(err.Error(), "Options.Program") {
			t.Fatalf("StartManvi(Program=%q) error = %v, want it to name Options.Program", program, err)
		}
	}
}
