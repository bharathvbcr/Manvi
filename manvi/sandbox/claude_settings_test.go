package sandbox

import "testing"

func TestClaudePermissionPathPatternWindowsExtendedPaths(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{`\\?\C:\Users\alice\.ssh`, `//c/Users/alice/.ssh`},
		{`\\?\C:\Users\alice\.ssh\`, `//c/Users/alice/.ssh`},
		{`//?/C:/Users/alice/.ssh`, `//c/Users/alice/.ssh`},
		{`//?/d:/work/repo/`, `//d/work/repo`},
		{`C:\Users\alice\.ssh`, `//c/Users/alice/.ssh`},
		{`C:/Users/alice/.ssh`, `//c/Users/alice/.ssh`},
		{`\\?\UNC\server\share\.ssh`, `//server/share/.ssh`},
		{`/Users/alice/.ssh`, `//Users/alice/.ssh`},
		{`//Users/alice/.ssh`, `//Users/alice/.ssh`},
		{`relative/path`, `relative/path`},
		{``, ``},
	}
	for _, tc := range tests {
		if got := claudePermissionPathPattern(tc.in); got != tc.want {
			t.Errorf("claudePermissionPathPattern(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
