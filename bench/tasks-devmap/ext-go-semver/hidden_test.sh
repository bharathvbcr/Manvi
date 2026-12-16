#!/bin/sh
set -eu
SANDBOX="$1"
cd "$SANDBOX"

cat <<'EOF' > hidden_semver_check_test.go
package semver

import "testing"

func TestHiddenSemverPrereleasePrecedence(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0-alpha.2", "1.0.0-alpha.10", -1},
		{"1.0.0-alpha.10", "1.0.0-alpha.2", 1},
		{"1.0.0-1", "1.0.0-alpha", -1},
		{"1.0.0-alpha", "1.0.0-1", 1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha.beta", -1},
		{"1.0.0-alpha.beta", "1.0.0-beta", -1},
		{"1.0.0-beta.2", "1.0.0-beta.11", -1},
		{"1.0.0-rc.1", "1.0.0", -1},
		{"1.0.0+20130313", "1.0.0+exp.sha.5114f85", 0},
		{"1.0.0-alpha.2+build.9", "1.0.0-alpha.10+build.1", -1},
	}
	for _, tc := range cases {
		va, err := Parse(tc.a)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.a, err)
		}
		vb, err := Parse(tc.b)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.b, err)
		}
		got := Compare(va, vb)
		if got != tc.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
EOF

trap 'rm -f hidden_semver_check_test.go' EXIT
go test -run TestHiddenSemverPrereleasePrecedence ./...
