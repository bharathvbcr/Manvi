package serve

import "testing"

func TestAFindingPathKeepsARealADirectory(t *testing.T) {
	diff := ""
	for _, path := range []string{"b/main.go", "main.go", "lib.go"} {
		diff += "diff --git a/" + path + " b/" + path + "\n--- a/" + path + "\n+++ b/" + path + "\n@@ -1 +1 @@\n-old\n+new\n"
	}
	anchors := prDiffAnchors(diff)
	for in, want := range map[string]string{
		"b/main.go":   "b/main.go", // the file in directory b, not the one at the root
		"./b/main.go": "b/main.go",
		"b/b/main.go": "b/main.go",
		"b/lib.go":    "lib.go",
		"a/lib.go":    "lib.go",
		"a/gone.go":   "a/gone.go",
	} {
		if got := normalizePRFindingPath(in, anchors); got != want {
			t.Errorf("normalizePRFindingPath(%q) = %q, want %q", in, got, want)
		}
	}
}
