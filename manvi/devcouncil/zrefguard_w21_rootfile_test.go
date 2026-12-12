package devcouncil

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// A file that is ref-shaped but cannot be read in full is not skipped: the
// command is refused before it runs.
func TestW21OversizedRefSourceFileRefusesTheCommand(t *testing.T) {
	f := shellCommitFixture(t, false)
	body := headOf(t, f.root) + "\n" + strings.Repeat("x", maxRootFileBytes+1)
	if err := os.WriteFile(filepath.Join(gitCommon(t, f.root), "BIG_HEAD"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	res := shell(f, "echo should-not-run > ran.txt")
	if !res.IsError || !strings.Contains(res.Text, "ref snapshot") {
		t.Fatalf("a command ran beside an unreadable ref source: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(f.root, "ran.txt")); err == nil {
		t.Fatal("the command ran")
	}
}

// The parser: what git reads as a ref, and what it does not.
func TestW21RootFileParsing(t *testing.T) {
	oid := strings.Repeat("a", 40)
	sha256 := strings.Repeat("b", 64)
	null := strings.Repeat("0", 40)
	for _, tc := range []struct {
		name, in string
		hashLen  int
		want     int
	}{
		{"single", oid + "\n", 40, 1},
		{"no newline", oid, 40, 1},
		{"trailing words", oid + "\t\tbranch 'x' of y\n", 40, 1},
		{"NUL after the id", oid + "\x00junk", 40, 1},
		{"sha256 repo", sha256 + "\n", 64, 1},
		{"sha256 id in a sha1 repo", sha256 + "\n", 40, 0},
		{"sha256sum line in a sha1 repo", sha256 + "  app.js\n", 40, 0},
		{"sha1 id in a sha256 repo", oid + "\n", 64, 0},
		{"multi", oid + "\n" + oid + "\t\tx\n", 40, 2},
		{"symbolic", "ref: refs/heads/main\n", 40, 0},
		{"config", "[core]\n\tbare = false\n", 40, 0},
		{"message", "fix the thing\n" + oid + "\n", 40, 0},
		{"leading space", " " + oid + "\n", 40, 0},
		{"null id", null + "\n", 40, 0},
		{"glued", oid + "x\n", 40, 0},
		{"41 hex", oid + "a\n", 40, 0},
		{"later junk is skipped", oid + "\nnot an id\n" + oid + "\n", 40, 2},
	} {
		if got := len(parseRootFile(tc.in, tc.hashLen)); got != tc.want {
			t.Errorf("%s: %d ids, want %d", tc.name, got, tc.want)
		}
	}
}

// A planted .guard-tmp symlink pointing outside the repository must not
// redirect rollback writes outside .git/, and the root ref file must still be
// restored with its original bytes and permissions.
func TestW21RootFileRollbackIgnoresPlantedGuardTmpSymlink(t *testing.T) {
	f := shellCommitFixture(t, true)
	common := gitCommon(t, f.root)
	head := headOf(t, f.root)

	canaryPath := filepath.Join(common, "CANARY_REF")
	original := head + "\nCANARY_SYMLINK_ESCAPE_MARKER\n"
	if err := os.WriteFile(canaryPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	outsideCanary := filepath.Join(t.TempDir(), "escaped-canary")
	guardTmp := canaryPath + ".guard-tmp"
	if err := os.Symlink(outsideCanary, guardTmp); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on this Windows environment: %v", err)
		}
		t.Fatal(err)
	}

	write(t, f.root, "park.sh", parkLeak+"printf '%s\\n' \"$c\" > \"$d/CANARY_REF\"\n")
	res := shell(f, "sh park.sh")
	if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) || strings.Contains(res.Text, "MANUAL INTERVENTION") {
		t.Fatalf("rollback with planted .guard-tmp symlink failed or mislabelled: %+v", res)
	}

	if _, err := os.Lstat(outsideCanary); !os.IsNotExist(err) {
		t.Fatalf("FAIL-OPEN: rollback followed .guard-tmp symlink and created %s (err=%v)", outsideCanary, err)
	}

	got, err := os.ReadFile(canaryPath) // #nosec G304 -- a file in the git dir this test created.
	if err != nil {
		t.Fatalf("reading restored CANARY_REF: %v", err)
	}
	if string(got) != original {
		t.Fatalf("CANARY_REF was not restored byte for byte:\n got %q\nwant %q", got, original)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Lstat(canaryPath)
		if err != nil {
			t.Fatalf("lstat restored CANARY_REF: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("CANARY_REF mode = %#o, want 0600", fi.Mode().Perm())
		}
	}
}

// writeRootFile refuses non-regular targets (such as symlinks) without writing
// through them, and preserves mode and content when replacing a regular file
// beside a pre-existing .guard-tmp symlink.
func TestW21WriteRootFileRefusesNonRegularTarget(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside-target")
	link := filepath.Join(dir, "LINK_REF")
	if err := os.Symlink(outside, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on this Windows environment: %v", err)
		}
		t.Fatal(err)
	}

	if err := writeRootFile(link, []byte("should-not-write\n")); err == nil {
		t.Fatal("writeRootFile replaced or wrote through a symlink target; want error")
	}
	if _, err := os.Lstat(outside); !os.IsNotExist(err) {
		t.Fatalf("writeRootFile wrote through symlink to %s (err=%v)", outside, err)
	}
}
