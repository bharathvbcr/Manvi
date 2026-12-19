package artifacts

import "testing"

func TestStoreCreateRejectsWindowsAliasesAndReservedNames(t *testing.T) {
	store, _ := newTestStore(t)

	rejected := []string{
		"foo.meta.json.",
		"foo.meta.json::$DATA",
		"foo.meta.json",
		"../escape.md",
		"CON",
		"con",
		"con.txt",
		"sub/NUL",
		"PRN.md",
		"AUX",
		"COM1",
		"LPT9.json",
		"foo.",
		"dir./file.md",
		"dir /file.md",
		"foo:stream",
		"C:foo.md",
	}
	for _, name := range rejected {
		if _, err := store.Create(name, "payload", Metadata{}); err == nil {
			t.Errorf("Store.Create(%q) succeeded, want error", name)
		}
	}

	for _, sidecar := range []string{"foo.meta.json.", "foo.meta.json::$DATA", "foo.meta.json "} {
		if !isSidecarName(sidecar) {
			t.Errorf("isSidecarName(%q) = false, want true", sidecar)
		}
	}

	// Ordinary names that merely share a prefix with a reserved device remain valid.
	for _, allowed := range []string{"console.md", "config.json", "notes/plan.md"} {
		if _, err := store.Create(allowed, "ok", Metadata{}); err != nil {
			t.Errorf("Store.Create(%q) failed unexpectedly: %v", allowed, err)
		}
	}
}
