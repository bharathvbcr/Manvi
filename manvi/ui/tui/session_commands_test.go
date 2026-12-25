package tui

import (
	"slices"
	"testing"
)

func TestBashFenceWithPromptsDoesNotOfferOutput(t *testing.T) {
	for _, tc := range []struct {
		name, md string
		want     []string
	}{
		{"output between prompts",
			"```bash\n$ go test ./...\nok  \tpkg/a\t0.1s\n$ git push\nEverything up-to-date\n```",
			[]string{"go test ./...", "git push"}},
		{"a hash line is a comment, not a root prompt",
			"```sh\n# build it\n$ make all\n# done\n```",
			[]string{"make all"}},
		{"a prompt inside a heredoc is not a prompt",
			"```bash\ncat > notes <<EOF\n$ inside\nEOF\n```",
			[]string{"cat > notes <<EOF\n$ inside\nEOF"}},
		{"no prompt keeps every command",
			"```bash\nmake a\nmake b\n```",
			[]string{"make a", "make b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, it := range commandsFromBlocks(extractCodeBlocks(tc.md)) {
				got = append(got, it.Value)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("commands = %q, want %q", got, tc.want)
			}
		})
	}
}
