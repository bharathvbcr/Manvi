package serve

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The auto-fix window is read inside the reviewed checkout and nowhere else.
// A pull request can add a symbolic link, and a reviewer quoting the link's
// diff line makes it an auto-fix target; the file it names must never reach
// the prompt.
func TestReadBoundedLineWindowStaysInsideTheCheckout(t *testing.T) {
	const secret = "OUTSIDE_THE_CHECKOUT_DO_NOT_SEND"
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "private.txt"), []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "ok.go"), []byte("package ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "private.txt"), filepath.Join(root, "leaf.go")); err != nil {
		t.Skipf("symbolic links unavailable here: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ok.go", filepath.Join(root, "inside.go")); err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{"leaf.go", "dir/private.txt", "inside.go", "../" + filepath.Base(outside) + "/private.txt"} {
		snippet, _, _, _, err := readBoundedLineWindow(t.Context(), root, rel, 1, 10, 4096)
		if err == nil {
			t.Errorf("%s: read %q, want a refusal", rel, snippet)
		}
		if strings.Contains(snippet, secret) {
			t.Errorf("%s: the file outside the checkout was read", rel)
		}
	}
	if snippet, _, _, _, err := readBoundedLineWindow(t.Context(), root, "ok.go", 1, 10, 4096); err != nil || snippet != "package ok\n" {
		t.Fatalf("a plain file in the checkout: %q, %v", snippet, err)
	}
}

// A window far into a huge file is refused rather than scanned to, and the
// scan stops when the review's context ends.
func TestReadBoundedLineWindowIsBoundedInBytesAndTime(t *testing.T) {
	root := t.TempDir()
	line := strings.Repeat("x", 1023) + "\n"
	lines := maxAutoFixScanBytes/len(line) + 2
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	f, err := r.Create("huge.txt")
	if err != nil {
		t.Fatal(err)
	}
	for range lines {
		if _, err := f.WriteString(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if _, _, _, _, err := readBoundedLineWindow(t.Context(), root, "huge.txt", lines, 0, 4096); err == nil || !strings.Contains(err.Error(), "past the first") {
		t.Fatalf("a window past the scan bound: err = %v, want a refusal", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, _, _, err := readBoundedLineWindow(ctx, root, "huge.txt", 10, 0, 4096); err == nil {
		t.Fatal("a cancelled review still read the file")
	}
}
