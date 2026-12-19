package gitversion

import "testing"

func TestParseAndSupportsRelativeWorktreeVersion(t *testing.T) {
	cases := []struct {
		line     string
		wantOK   bool
		wantMaj  int
		wantMin  int
		wantPat  int
		wantSupp bool
	}{
		{"git version 2.47.9", true, 2, 47, 9, false},
		{"git version 2.48.0", true, 2, 48, 0, true},
		{"git version 2.48.0 (Apple Git-155)", true, 2, 48, 0, true},
		{"git version 2.50.1.windows.1", true, 2, 50, 1, true},
		{"git version 3", true, 3, 0, 0, true},
		{"hub version 2.50.0", false, 0, 0, 0, false},
		{"", false, 0, 0, 0, false},
	}
	for _, tc := range cases {
		maj, min, pat, ok := Parse(tc.line)
		if ok != tc.wantOK {
			t.Errorf("Parse(%q) ok=%v; want %v", tc.line, ok, tc.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if maj != tc.wantMaj || min != tc.wantMin || pat != tc.wantPat {
			t.Errorf("Parse(%q) = (%d,%d,%d); want (%d,%d,%d)", tc.line, maj, min, pat, tc.wantMaj, tc.wantMin, tc.wantPat)
		}
		if got := SupportsRelativeWorktreeVersion(maj, min); got != tc.wantSupp {
			t.Errorf("SupportsRelativeWorktreeVersion(%d,%d) = %v; want %v", maj, min, got, tc.wantSupp)
		}
	}
}
