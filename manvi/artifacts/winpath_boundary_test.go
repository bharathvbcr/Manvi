package artifacts

import "testing"

func TestStoreCreateRejectsWindowsSidecarAliasesStreamsAndDeviceNames(t *testing.T) {
	store, _ := newTestStore(t)

	for _, bad := range []string{
		"foo.meta.json.",
		"foo.meta.json::$DATA",
		"CON",
		"con.md",
		"CONIN$",
		"conout$.md",
		"CLOCK$",
		"COM0",
		"LPT0",
		"COM\u00b9",
		"COM\u00b2.md",
		"LPT\u00b3",
		"sub/NUL",
		"COM1",
		"LPT9.txt",
		"foo:stream",
		"bar.",
		"C:foo.md",
		"foo.meta.json",
		"../escape.md",
		`a\..\..\etc\passwd`,
		".",
		"./",
		".a.0123456789abcdef.TMP",
		".a.0123456789abcdef.Tmp",
	} {
		if _, err := store.sanitizeName(bad); err == nil {
			t.Errorf("Store.sanitizeName(%q) succeeded, want error", bad)
		}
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

	for _, tmp := range []string{
		".a.0123456789abcdef.tmp",
		".a.0123456789abcdef.TMP",
		".a.0123456789ABCDEF.Tmp",
	} {
		if !isStoreTemp(tmp) {
			t.Errorf("isStoreTemp(%q) = false, want true", tmp)
		}
	}
}
