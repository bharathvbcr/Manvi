package devcouncil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The commit content check reads a staged binary whole, in bounded windows, and
// reads a secret-path file from every version git holds. These tests run real
// git over real files; each case that was a lockout or a gap names it.

const (
	secretValue = "sk-live-AUDITsecretVALUE0123456789" //nolint:gosec // G101: a test fixture, not a credential
	// prodBody is a tracked secret file's whole content, with a value no other
	// fixture file shares, so the refusal can name which file it came from.
	prodValue = "sk-prod-AUDITproductionVALUE9876543210"
	prodBody  = "PROD_API_KEY=" + prodValue + "\n"
)

func zeros(n int) string { return strings.Repeat("\x00", n) }

// scanFixture is a dev-posture fixture holding a .env that assigns secretValue,
// with the task checked out and a KnownSecret that matches nothing — which
// still sends every binary through the window scan.
func scanFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureDev})
	write(t, f.root, ".env", secretBody)
	f.reg.deps.KnownSecret = func(string) bool { return false }
	checkout(t, f)
	return f
}

// trackSecret commits a file at a secret path directly, as a repository that
// already has one would. The tools refuse to stage it, which is the point.
func trackSecret(t *testing.T, f *fixture, name, body string) {
	t.Helper()
	write(t, f.root, name, body)
	run(t, f.root, "add", "-f", name)
	run(t, f.root, "commit", "-qm", "track "+name)
}

func requireCommitted(t *testing.T, f *fixture, path string) {
	t.Helper()
	if res := stageAndCommit(t, f, path); res.IsError {
		t.Fatalf("an ordinary commit was refused: %s", res.Text)
	}
}

func requireLeak(t *testing.T, res tools.Result, path, reason string) {
	t.Helper()
	if !res.IsError || res.Rule != string(policy.RuleSecretPath) || res.Severity != string(policy.Hard) {
		t.Fatalf("a staged copy of the secret was committed: %+v", res)
	}
	if !strings.Contains(res.Text, path) || !strings.Contains(res.Text, reason) || strings.Contains(res.Text, "AUDITsecretVALUE") {
		t.Fatalf("the refusal should name %q and %q, never the value: %s", path, reason, res.Text)
	}
}

// Showing a binary as added lines made the patch the size of the binary, and
// the 16 MiB capture cap refused commits that only added, deleted or renamed
// one. The value scan reads what is added; a deletion adds nothing.
func TestCommitAllowsLargeBinaryAndTextChanges(t *testing.T) {
	t.Run("add a 20 MiB binary", func(t *testing.T) {
		f := scanFixture(t)
		write(t, f.root, "big.bin", zeros(20<<20))
		requireCommitted(t, f, "big.bin")
	})
	t.Run("delete a 20 MiB binary", func(t *testing.T) {
		f := scanFixture(t)
		write(t, f.root, "big.bin", zeros(20<<20))
		run(t, f.root, "add", "big.bin")
		run(t, f.root, "commit", "-qm", "add")
		run(t, f.root, "rm", "-q", "big.bin")
		if res := f.call("devcouncil_git_commit", map[string]any{"message": "innocent"}); res.IsError {
			t.Fatalf("deleting a large binary was refused: %s", res.Text)
		}
	})
	t.Run("rename a 9 MiB binary", func(t *testing.T) {
		f := scanFixture(t)
		write(t, f.root, "old.bin", zeros(9<<20))
		run(t, f.root, "add", "old.bin")
		run(t, f.root, "commit", "-qm", "add")
		run(t, f.root, "mv", "old.bin", "new.bin")
		if res := f.call("devcouncil_git_commit", map[string]any{"message": "innocent"}); res.IsError {
			t.Fatalf("renaming a large binary was refused: %s", res.Text)
		}
	})
	t.Run("add forty 500 KiB binaries", func(t *testing.T) {
		f := scanFixture(t)
		var paths []string
		for i := 0; i < 40; i++ {
			name := fmt.Sprintf("b%02d.bin", i)
			write(t, f.root, name, zeros(500<<10))
			paths = append(paths, name)
		}
		if st := f.call("devcouncil_git_stage", map[string]any{"paths": paths}); st.IsError {
			t.Fatalf("staging was refused: %s", st.Text)
		}
		if res := f.call("devcouncil_git_commit", map[string]any{"message": "innocent"}); res.IsError {
			t.Fatalf("a commit of forty binaries was refused: %s", res.Text)
		}
	})
	t.Run("delete a 20 MiB text file", func(t *testing.T) {
		f := scanFixture(t)
		write(t, f.root, "big.txt", strings.Repeat("a line of ordinary text, 0123456789\n", (20<<20)/37))
		run(t, f.root, "add", "big.txt")
		run(t, f.root, "commit", "-qm", "add")
		run(t, f.root, "rm", "-q", "big.txt")
		if res := f.call("devcouncil_git_commit", map[string]any{"message": "innocent"}); res.IsError {
			t.Fatalf("deleting a large text file was refused: %s", res.Text)
		}
	})
}

// A text patch the capture cap cut is read whole from the object store instead:
// no refusal, a note, and nothing past the cut goes unjudged.
func TestCommitScansWholeBlobsWhenThePatchOutgrowsItsCap(t *testing.T) {
	body := strings.Repeat("a line of ordinary text, 0123456789\n", (17<<20)/37)
	t.Run("clean", func(t *testing.T) {
		f := scanFixture(t)
		write(t, f.root, "big.txt", body)
		res := stageAndCommit(t, f, "big.txt")
		if res.IsError {
			t.Fatalf("a clean large text file was refused: %s", res.Text)
		}
		if !strings.Contains(res.Text, "scan_notes") || !strings.Contains(res.Text, "scanned whole") {
			t.Errorf("the commit should say its text was scanned whole: %s", res.Text)
		}
	})
	t.Run("value after the cut", func(t *testing.T) {
		f := scanFixture(t)
		write(t, f.root, "big.txt", body+"key="+secretValue+"\n")
		requireLeak(t, stageAndCommit(t, f, "big.txt"), "big.txt", "contains a value assigned in .env")
	})
}

// A tracked vendor/cacert.pem is a secret path. At 300 KiB it was over the read
// cap, and every commit was refused with a remedy the write gate denies.
func TestCommitAllowsATrackedSecretPathFileOverTheOldReadCap(t *testing.T) {
	f := scanFixture(t)
	trackSecret(t, f, "vendor/cacert.pem", strings.Repeat("MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEA0123456789\n", (300<<10)/54))
	write(t, f.root, "app.js", "const mode = 'development';\n")
	requireCommitted(t, f, "app.js")
}

// A tracked .env deleted from the working tree is judged by the blobs git holds,
// not refused: the agent cannot restore it (the write gate denies secret paths).
func TestCommitJudgesAMissingTrackedSecretByItsBlobs(t *testing.T) {
	f := scanFixture(t)
	trackSecret(t, f, ".env.production", prodBody)
	if err := os.Remove(filepath.Join(f.root, ".env.production")); err != nil {
		t.Fatal(err)
	}
	write(t, f.root, "app.js", "const mode = 'development';\n")
	requireCommitted(t, f, "app.js")

	write(t, f.root, "notes.txt", "# notes\n"+prodBody+"EXTRA=1\n")
	requireLeak(t, stageAndCommit(t, f, "notes.txt"), "notes.txt", "contains a value assigned in .env.production")
}

// A tracked .env replaced in the working tree by an entry with no bytes to read
// (a symlink, a directory, a FIFO) is judged by its blobs. Its values used to
// be read from the working tree alone, so the replacement hid them.
func TestCommitJudgesAReplacedTrackedSecretByItsBlobs(t *testing.T) {
	replace := map[string]func(t *testing.T, path string){
		"symlink": func(t *testing.T, path string) {
			if err := os.Symlink("elsewhere.txt", path); err != nil {
				t.Skipf("no symlinks here: %v", err)
			}
		},
		"directory": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o750); err != nil {
				t.Fatal(err)
			}
		},
		"fifo": func(t *testing.T, path string) {
			if err := runMkfifo(path, 0o600); err != nil {
				t.Skipf("no fifos here: %v", err)
			}
		},
	}
	for name, replaceWith := range replace {
		t.Run(name, func(t *testing.T) {
			f := scanFixture(t)
			trackSecret(t, f, ".env.production", prodBody)
			path := filepath.Join(f.root, ".env.production")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			replaceWith(t, path)
			write(t, f.root, "config.txt", "# notes\n"+prodBody+"EXTRA=1\n")
			requireLeak(t, stageAndCommit(t, f, "config.txt"), "config.txt", "contains a value assigned in .env.production")
		})
	}
}

// An unstaged edit that drops a key from a tracked .env leaves the value in HEAD
// and the index. A staged copy of it is still a copy.
func TestCommitJudgesTheCommittedVersionOfAnEditedSecret(t *testing.T) {
	f := scanFixture(t)
	trackSecret(t, f, ".env.production", prodBody)
	write(t, f.root, ".env.production", "NODE_ENV=development\n")
	write(t, f.root, "notes.txt", "# notes\n"+prodBody+"EXTRA=1\n")
	requireLeak(t, stageAndCommit(t, f, "notes.txt"), "notes.txt", "contains a value assigned in .env.production")
}

// batchReader must validate expected blob, commit, and tag object headers,
// stream each object through windowSink under the shared byte budget, and fail
// closed on type mismatches, missing objects, or unsupported expected types.
func TestBatchReaderObjectTypes(t *testing.T) {
	t.Run("accepts blob, commit, and tag headers and streams through windowSink", func(t *testing.T) {
		blobBody := "hello blob\n"
		commitBody := "tree 0000000000000000000000000000000000000000\n\ncommit " + secretValue + "\n"
		tagBody := "object 1111111111111111111111111111111111111111\ntype commit\ntag v1\n\ntag " + secretValue + "\n"

		items := []batchItem{
			{id: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", label: "file.txt"},
			{id: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", label: "(commit bbbbbbbbbbbb)", objType: "commit"},
			{id: "cccccccccccccccccccccccccccccccccccccccc", label: "(tag cccccccccccc)", objType: "tag"},
		}
		hits := map[string]bool{}
		reader := &batchReader{
			items:  items,
			budget: 1 << 20,
			sinkFor: func(item batchItem) blobSink {
				return &windowSink{
					ctx:     t.Context(),
					label:   item.label,
					chunk:   64,
					overlap: len(secretValue) - 1,
					values:  []windowNeedle{{reason: "matched .env", bytes: []byte(secretValue)}},
					hit:     func(path, _ string) { hits[path] = true },
				}
			},
		}
		stream := fmt.Sprintf("%s blob %d\n%s\n%s commit %d\n%s\n%s tag %d\n%s\n",
			items[0].id, len(blobBody), blobBody,
			items[1].id, len(commitBody), commitBody,
			items[2].id, len(tagBody), tagBody,
		)
		if _, err := reader.Write([]byte(stream)); err != nil {
			t.Fatalf("batchReader.Write failed: %v", err)
		}
		if err := reader.complete(); err != nil {
			t.Fatalf("batchReader.complete failed: %v", err)
		}
		if hits["file.txt"] {
			t.Errorf("clean blob unexpectedly matched")
		}
		if !hits["(commit bbbbbbbbbbbb)"] {
			t.Errorf("commit object carrying secret did not match")
		}
		if !hits["(tag cccccccccccc)"] {
			t.Errorf("tag object carrying secret did not match")
		}
	})

	t.Run("rejects mismatched object type", func(t *testing.T) {
		items := []batchItem{{id: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", label: "(tag bbbbbbbbbbbb)", objType: "tag"}}
		reader := &batchReader{
			items:   items,
			budget:  1 << 20,
			sinkFor: func(item batchItem) blobSink { return &windowSink{ctx: t.Context(), label: item.label, chunk: 64} },
		}
		if _, err := reader.Write([]byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb commit 4\ntest\n")); err == nil || !strings.Contains(err.Error(), "not a tag header") {
			t.Fatalf("expected type mismatch error, got %v", err)
		}
	})

	t.Run("rejects missing non-blob object", func(t *testing.T) {
		items := []batchItem{{id: "dddddddddddddddddddddddddddddddddddddddd", label: "(commit dddddddddddd)", objType: "commit"}}
		reader := &batchReader{
			items:   items,
			budget:  1 << 20,
			sinkFor: func(item batchItem) blobSink { return &windowSink{ctx: t.Context(), label: item.label, chunk: 64} },
		}
		if _, err := reader.Write([]byte("dddddddddddddddddddddddddddddddddddddddd missing\n")); err == nil || !strings.Contains(err.Error(), "is not in the object store") {
			t.Fatalf("expected missing object error, got %v", err)
		}
	})

	t.Run("rejects unsupported expected object type", func(t *testing.T) {
		items := []batchItem{{id: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", label: "(tree eeeeeeeeeeee)", objType: "tree"}}
		reader := &batchReader{
			items:   items,
			budget:  1 << 20,
			sinkFor: func(item batchItem) blobSink { return &windowSink{ctx: t.Context(), label: item.label, chunk: 64} },
		}
		if _, err := reader.Write([]byte("eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee tree 4\ntest\n")); err == nil || !strings.Contains(err.Error(), "unsupported expected object type") {
			t.Fatalf("expected unsupported type error, got %v", err)
		}
	})

	t.Run("enforces streamBytes budget across mixed object types", func(t *testing.T) {
		items := []batchItem{
			{id: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", label: "(tag aaaaaaaaaaaa)", objType: "tag"},
			{id: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", label: "(commit bbbbbbbbbbbb)", objType: "commit"},
		}
		reader := &batchReader{
			items:   items,
			budget:  10,
			sinkFor: func(item batchItem) blobSink { return &windowSink{ctx: t.Context(), label: item.label, chunk: 64} },
		}
		stream := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa tag 6\n123456\nbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb commit 6\n123456\n"
		if _, err := reader.Write([]byte(stream)); err == nil || !strings.Contains(err.Error(), "10-byte budget") {
			t.Fatalf("expected budget error across mixed objects, got %v", err)
		}
	})
}

func TestStripUnquotedCommentAndCleanAssignedValue(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		wantStrip string
		wantClean string
	}{
		{
			name:      "embedded hash without leading whitespace",
			raw:       "abc#superSecretToken9876543210",
			wantStrip: "abc#superSecretToken9876543210",
			wantClean: "abc#superSecretToken9876543210",
		},
		{
			name:      "embedded hash followed by space-delimited inline comment",
			raw:       "abc#superSecretToken9876543210 # production key",
			wantStrip: "abc#superSecretToken9876543210 ",
			wantClean: "abc#superSecretToken9876543210",
		},
		{
			name:      "inline comment after space",
			raw:       "secretvalue1234 # note",
			wantStrip: "secretvalue1234 ",
			wantClean: "secretvalue1234",
		},
		{
			name:      "inline comment after tab",
			raw:       "secretvalue1234\t# note",
			wantStrip: "secretvalue1234\t",
			wantClean: "secretvalue1234",
		},
		{
			name:      "leading hash at index zero",
			raw:       "#comment",
			wantStrip: "",
			wantClean: "",
		},
		{
			name:      "leading space before hash",
			raw:       " #comment",
			wantStrip: " ",
			wantClean: "",
		},
		{
			name:      "double-quoted hash with spaces preserved",
			raw:       `"p@ss # word12345678" # trailing comment`,
			wantStrip: `"p@ss # word12345678" `,
			wantClean: `p@ss # word12345678`,
		},
		{
			name:      "single-quoted hash with spaces preserved",
			raw:       `'p@ss # word12345678'	# tab comment`,
			wantStrip: `'p@ss # word12345678'	`,
			wantClean: `p@ss # word12345678`,
		},
		{
			name:      "escaped double quote before hash inside double quotes",
			raw:       `"abc\" # inside1234" # outside`,
			wantStrip: `"abc\" # inside1234" `,
			wantClean: `abc\" # inside1234`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripUnquotedComment(tc.raw); got != tc.wantStrip {
				t.Errorf("stripUnquotedComment(%q) = %q, want %q", tc.raw, got, tc.wantStrip)
			}
			if got := cleanAssignedValue(tc.raw); got != tc.wantClean {
				t.Errorf("cleanAssignedValue(%q) = %q, want %q", tc.raw, got, tc.wantClean)
			}
		})
	}
}

// Probe V2-17: an unquoted .env value containing `#` without preceding
// whitespace must not be truncated at `#` into a sub-threshold prefix.
func TestCommitBlocksUnquotedSecretWithEmbeddedHash(t *testing.T) {
	const embeddedHashSecret = "abc#superSecretToken9876543210" //nolint:gosec // G101: test fixture, not a credential
	f := scanFixture(t)
	write(t, f.root, ".env", "API_SECRET="+embeddedHashSecret+"\n")
	write(t, f.root, "notes.txt", "leaked="+embeddedHashSecret+"\n")
	run(t, f.root, "add", "notes.txt")

	refusal, _, _ := f.reg.checkStagedForCommit(t.Context())
	if refusal == nil {
		t.Fatalf("checkStagedForCommit allowed staged leak of unquoted secret containing '#'")
	}
	if !refusal.IsError || refusal.Rule != string(policy.RuleSecretPath) || refusal.Severity != string(policy.Hard) {
		t.Fatalf("unexpected refusal for embedded-hash secret: %+v", refusal)
	}
	if !strings.Contains(refusal.Text, "notes.txt") || !strings.Contains(refusal.Text, "contains a value assigned in .env") {
		t.Fatalf("refusal should name notes.txt and .env: %s", refusal.Text)
	}
	if strings.Contains(refusal.Text, "superSecretToken9876543210") {
		t.Fatalf("refusal must not echo the secret value: %s", refusal.Text)
	}
}
