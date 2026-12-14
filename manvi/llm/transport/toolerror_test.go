package transport

import "testing"

func TestFormatToolError(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", "ERROR: (no output)"},
		{"whitespace only", " \t\n ", "ERROR: (no output)"},
		{"plain message", "no such file", "ERROR: no such file"},
		{"already prefixed", "ERROR: no such file", "ERROR: no such file"},
		{"prefix only", "ERROR: ", "ERROR: (no output)"},
		{"prefix with whitespace only", "ERROR:   \n\t", "ERROR: (no output)"},
		{"preserves surrounding whitespace on non-empty message", "  boom\n", "ERROR:   boom\n"},
		{"lowercase prefix is not treated as canonical prefix", "error: boom", "ERROR: error: boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatToolError(tc.in); got != tc.want {
				t.Errorf("FormatToolError(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
