package shell

import (
	"path/filepath"
	"slices"
	"strings"
)

// rewrite is one spelling of a real path and what is shown instead.
type rewrite struct {
	old, new string
	// sep is the separator this spelling uses where it is not a slash: a
	// backslash, or two where the path is escaped inside JSON.
	sep string
}

// rewriter holds rewrites, longest first, so that at any position the most
// specific path wins.
type rewriter []rewrite

// newRewriter orders rules and drops a spelling given twice, keeping the first.
func newRewriter(rules []rewrite) rewriter {
	var r rewriter
	seen := map[string]bool{}
	for _, rule := range rules {
		if rule.old != "" && !seen[rule.old] {
			seen[rule.old] = true
			r = append(r, rule)
		}
	}
	slices.SortStableFunc(r, func(a, b rewrite) int { return len(b.old) - len(a.old) })
	return r
}

// longest is the length of the longest path r looks for.
func (r rewriter) longest() int {
	n := 0
	for _, rule := range r {
		n = max(n, len(rule.old))
	}
	return n
}

// at is the rewrite for the path that s starts with.
func (r rewriter) at(s string) (rewrite, bool) {
	for _, rule := range r {
		if strings.HasPrefix(s, rule.old) {
			return rule, true
		}
	}
	return rewrite{}, false
}

// Replace rewrites every path in s. What follows a rewritten path is given
// slashes too, so Windows shows ~/lantern/go.mod and not ~/lantern\go.mod. Only
// the separator that path was spelled with is touched: inside JSON a single
// backslash after a path begins an escape, not a directory.
func (r rewriter) Replace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		rule, found := r.at(s[i:])
		if !found {
			b.WriteByte(s[i])
			i++
			continue
		}
		b.WriteString(rule.new)
		i += len(rule.old)
		for rule.sep != "" {
			rest, ok := strings.CutPrefix(s[i:], rule.sep)
			n := nameLen(rest)
			if !ok || n == 0 {
				break
			}
			b.WriteByte('/')
			b.WriteString(rest[:n])
			i += len(rule.sep) + n
		}
	}
	return b.String()
}

// nameLen is how much of s could be one file name: up to white space, a
// separator, or a character that Windows forbids in names or that ends a path
// in a list.
func nameLen(s string) int {
	n := strings.IndexFunc(s, func(c rune) bool { return c <= ' ' || strings.ContainsRune("\\/:*?\"<>|;", c) })
	if n < 0 {
		return len(s)
	}
	return n
}

// spellings are the rewrites for one path: as given and, for a Windows path,
// escaped as in JSON and with slashes.
func spellings(path, with string) []rewrite {
	if !strings.Contains(path, "\\") {
		return []rewrite{{old: path, new: with}}
	}
	return []rewrite{
		{old: path, new: with, sep: "\\"},
		{old: strings.ReplaceAll(path, "\\", "\\\\"), new: with, sep: "\\\\"},
		{old: strings.ReplaceAll(path, "\\", "/"), new: with},
	}
}

// redactor rewrites the workspace and the real home directory out of output, in
// every spelling a child may print: as given, with symlinks resolved, and with
// and without macOS's /private.
func redactor(root, home string) rewriter {
	var rules []rewrite
	add := func(path, with string) {
		if path == "" || filepath.Dir(path) == path { // never rewrite a filesystem root
			return
		}
		forms := []string{path}
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			forms = append(forms, resolved)
		}
		for _, f := range slices.Clone(forms) {
			if rest, ok := strings.CutPrefix(f, "/private/"); ok {
				forms = append(forms, "/"+rest)
			} else if strings.HasPrefix(f, "/var/") || strings.HasPrefix(f, "/tmp/") {
				forms = append(forms, "/private"+f)
			}
		}
		for _, f := range forms {
			rules = append(rules, spellings(f, with)...)
		}
	}
	add(filepath.Join(root, "lantern"), "~/lantern")
	add(filepath.Join(root, "home"), "~")
	// The two above do not exist in every caller's view before they are
	// created, so the root's resolved spellings cover them as well.
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		add(filepath.Join(resolved, "lantern"), "~/lantern")
		add(filepath.Join(resolved, "home"), "~")
	}
	add(root, "~/.demo")
	add(home, "~")
	return newRewriter(rules)
}
