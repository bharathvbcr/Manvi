//go:build unix

package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// End to end, with treefile's own file-system question stubbed rather than
// doctor's probe: a store on a refused file system is REFUSED, naming it.
func TestDoctorReportsAStoreOnARealRefusedFileSystem(t *testing.T) {
	dir := t.TempDir()
	restore := treefile.StubFileSystemForTest("nfs")
	text := reportFor(dir)
	restore()
	if !strings.Contains(text, "artifact fs     REFUSED: ") || !strings.Contains(text, "nfs") || strings.Contains(text, "supported:") {
		t.Fatalf("doctor on a refused file system:\n%s", text)
	}
}
