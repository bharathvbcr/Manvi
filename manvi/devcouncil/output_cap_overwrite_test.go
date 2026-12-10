package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// A full-file devcouncil_read_file truncated by PostExecute under a tools.View
// must leave Result.OnShown uncalled so overwriteRefusal refuses a subsequent
// devcouncil_write_file, while an untruncated full-file read preserves OnShown
// and marks the file inspected once invoked.
func TestTruncatedReadRefusesOverwriteWhileUntruncatedReadAllowsIt(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)

	path := filepath.Join(f.root, "src", "calc.go")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	var content strings.Builder
	content.WriteString("package calc\n\n")
	for i := range 600 {
		fmt.Fprintf(&content, "// line %04d: %s\n", i, strings.Repeat("x", 60))
	}
	if err := os.WriteFile(path, []byte(content.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	readArgs, err := json.Marshal(map[string]string{"path": "src/calc.go"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Truncated read: small View.MaxBytes triggers PostExecute truncation.
	smallViewCtx := tools.WithView(context.Background(), tools.View{MaxBytes: 2048})
	truncatedRead, err := f.pipe.Run(smallViewCtx, tools.Call{
		ID: "r1", Name: "devcouncil_read_file", Arguments: readArgs,
	})
	if err != nil || truncatedRead.IsError {
		t.Fatalf("truncated read errored: err=%v text=%s", err, truncatedRead.Text)
	}
	if len(truncatedRead.Text) > 2048 {
		t.Errorf("truncated read len = %d, want <= 2048", len(truncatedRead.Text))
	}
	if !strings.Contains(truncatedRead.Text, "output truncated") {
		t.Errorf("truncated read missing truncation notice: %q", truncatedRead.Text)
	}
	if !strings.Contains(truncatedRead.Text, "offset and limit") || !strings.Contains(truncatedRead.Text, "devcouncil_grep") {
		t.Errorf("truncated read missing offset/limit/grep guidance: %q", truncatedRead.Text)
	}
	if truncatedRead.OnShown != nil {
		t.Fatal("truncated read left Result.OnShown non-nil; overwrite guard would be bypassed")
	}

	// Overwrite must be refused because the file was never read in full.
	refused := f.call("devcouncil_write_file", map[string]string{
		"path":    "src/calc.go",
		"content": "package calc\n// overwritten\n",
	})
	if !refused.IsError || !strings.Contains(refused.Text, "has not been read in full") {
		t.Fatalf("overwrite after truncated read was not refused: isError=%v text=%q", refused.IsError, refused.Text)
	}

	// 2. Untruncated read: generous View.MaxBytes keeps the answer whole and
	// preserves Result.OnShown; invoking it marks the file inspected.
	largeViewCtx := tools.WithView(context.Background(), tools.View{MaxBytes: 256 << 10})
	wholeRead, err := f.pipe.Run(largeViewCtx, tools.Call{
		ID: "r2", Name: "devcouncil_read_file", Arguments: readArgs,
	})
	if err != nil || wholeRead.IsError {
		t.Fatalf("untruncated read errored: err=%v text=%s", err, wholeRead.Text)
	}
	if wholeRead.OnShown == nil {
		t.Fatal("untruncated read under View did not populate Result.OnShown")
	}
	wholeRead.OnShown()

	allowed := f.call("devcouncil_write_file", map[string]string{
		"path":    "src/calc.go",
		"content": "package calc\n// cleanly updated\n",
	})
	if allowed.IsError {
		t.Fatalf("overwrite after untruncated read was refused: %s", allowed.Text)
	}
}
