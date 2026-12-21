package sandbox

import "testing"

func TestClaudePermissionPathPatternExtendedLengthWindowsPaths(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{`\\?\C:\Users\alice\.ssh`, `//c/Users/alice/.ssh`},
		{`\\?\c:\Users\alice\.ssh\`, `//c/Users/alice/.ssh`},
		{`//?/D:/repo/.git`, `//d/repo/.git`},
		{`\\.\C:\Users\alice\.ssh`, `//c/Users/alice/.ssh`},
		{`//./C:/Users/alice/.ssh`, `//c/Users/alice/.ssh`},
		{`\\?/C:/Users/alice/.ssh`, `//c/Users/alice/.ssh`},
		{`\??/C:/Users/alice/.ssh`, `//c/Users/alice/.ssh`},
		{`/??\C:\Users\alice\.ssh`, `//c/Users/alice/.ssh`},
		{`C:\Users\alice\.ssh`, `//c/Users/alice/.ssh`},
		{`\\?\UNC\server\share\.ssh`, `//server/share/.ssh`},
		{`\\.\UNC\server\share\.ssh`, `//server/share/.ssh`},
		{`\\?/UNC/server/share/.ssh`, `//server/share/.ssh`},
		{`//?\UNC\server\share\.ssh`, `//server/share/.ssh`},
		{`\??/UNC/server/share/.ssh`, `//server/share/.ssh`},
		{`/Users/alice/.ssh`, `//Users/alice/.ssh`},
		{`//server/share/.ssh`, `//server/share/.ssh`},
	}
	for _, tc := range tests {
		if got := claudePermissionPathPattern(tc.in); got != tc.want {
			t.Errorf("claudePermissionPathPattern(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
