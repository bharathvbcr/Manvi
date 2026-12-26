package devcouncil

import "testing"

// Git before 2.46 prints "--show-ref-format" back and exits 0. The guard read that
// as an unknown format, so every shell command was refused on Ubuntu 24.04's 2.43.
func TestParseGitDirsOnAGitWithoutShowRefFormat(t *testing.T) {
	dirs, err := parseGitDirs("/r/.git\n/r/.git\nsha256\n--show-ref-format\n")
	if err != nil {
		t.Fatalf("parseGitDirs: %v", err)
	}
	if dirs.reftable || dirs.hashLen != 64 || dirs.common != "/r/.git" {
		t.Fatalf("parseGitDirs = %+v, want a files repository with sha256 ids", dirs)
	}
	if dirs, err := parseGitDirs("/r/.git\n/r/.git\nsha1\nreftable\n"); err != nil || !dirs.reftable {
		t.Fatalf("parseGitDirs(reftable) = %+v, %v", dirs, err)
	}
	if _, err := parseGitDirs("/r/.git\n/r/.git\nsha1\nnewformat\n"); err == nil {
		t.Fatal("a format git names and the guard does not know must still be refused")
	}
}
