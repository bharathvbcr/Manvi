package artifacts

import "testing"

func TestStoreCreateRejectsWindowsSidecarAliasesStreamsAndDeviceNames(t *testing.T) {
	store, _ := newTestStore(t)

	for _, bad := range []string{
		"foo.meta.json.",
		"foo.meta.json::$DATA",
		"CON",
		"con.md",
		"sub/NUL",
		"COM1",
		"LPT9.txt",
		"foo:stream",
		"bar.",
		"C:foo.md",
		"foo.meta.json",
		"../escape.md",
	} {
		if _, err := store.Create(bad, "payload", Metadata{}); err == nil {
			t.Errorf("Store.Create(%q) succeeded, want error", bad)
		}
	}

	for _, sidecar := range []string{
		"foo.meta.json.",
		"foo.meta.json::$DATA",
		"foo.META.JSON.",
	} {
		if !isSidecarName(sidecar) {
			t.Errorf("isSidecarName(%q) = false, want true", sidecar)
		}
	}
}
