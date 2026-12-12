package artifacts

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A created and updated artifact has exactly one name (Create unlinks its
// temporary, Update renames over), so the hard-link refusal never fires on the
// store's own output.
func TestAnOrdinaryCreatedAndUpdatedArtifactStillReads(t *testing.T) {
	store, _ := newTestStore(t)
	if _, err := store.Create("lessons/a.md", "one", Metadata{Summary: "s"}); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get("lessons/a.md")
	if err != nil || got.Content != "one" || got.Revision != 1 {
		t.Fatalf("after Create: %+v, %v", got, err)
	}
	if _, err := store.Update("lessons/a.md", "two", nil); err != nil {
		t.Fatal(err)
	}
	got, err = store.Get("lessons/a.md")
	if err != nil || got.Content != "two" || got.Revision != 2 || got.Name != "lessons/a.md" {
		t.Fatalf("after Update: %+v, %v", got, err)
	}
	arts, err := store.List()
	if err != nil || len(arts) != 1 || arts[0].Revision != 2 || arts[0].Content != "" {
		t.Fatalf("List = %+v, %v", arts, err)
	}
}

func TestCreateAndUpdateRefuseContentOverTheLimit(t *testing.T) {
	store, dir := newTestStore(t)
	big := strings.Repeat("x", maxArtifactBytes+1)
	if _, err := store.Create("big.md", big, Metadata{}); err == nil {
		t.Fatal("Create accepted content over the limit")
	}
	if _, err := os.Lstat(filepath.Join(dir, "big.md")); err == nil {
		t.Fatal("an oversized Create left content behind")
	}
	if _, err := store.Create("ok.md", strings.Repeat("x", maxArtifactBytes), Metadata{}); err != nil {
		t.Fatalf("content exactly at the limit was refused: %v", err)
	}
	if got, err := store.Get("ok.md"); err != nil || len(got.Content) != maxArtifactBytes {
		t.Fatalf("an at-limit artifact does not read back: %v", err)
	}
	if _, err := store.Update("ok.md", big, nil); err == nil {
		t.Fatal("Update accepted content over the limit")
	}
}

func TestListReportsEverySkippedEntryWithItsReason(t *testing.T) {
	store, dir := newTestStore(t)
	if _, err := store.Create("good.md", "ok", Metadata{Summary: "good"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile(t), filepath.Join(dir, "evil.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.md.meta.json"), []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	arts, err := store.List()
	if len(arts) != 1 || arts[0].Name != "good.md" || arts[0].Metadata.Summary != "good" {
		t.Fatalf("readable artifacts = %+v", arts)
	}
	var partial *PartialListError
	if !errors.As(err, &partial) || len(partial.Skipped) != 2 {
		t.Fatalf("err = %v; want a PartialListError with two entries", err)
	}
	if partial.Skipped[0].Name != "bad.md" || partial.Skipped[1].Name != "evil.md" {
		t.Fatalf("skipped = %+v", partial.Skipped)
	}
	for _, e := range partial.Skipped {
		if e.Reason == "" {
			t.Errorf("%s has no reason", e.Name)
		}
	}
}

func assertSidecarOmitsContent(t *testing.T, sidecarPath string) {
	t.Helper()
	raw, err := os.ReadFile(sidecarPath)
	if err != nil {
		t.Fatalf("reading sidecar %s: %v", sidecarPath, err)
	}
	const maxExpectedSidecarBytes = 4096
	if len(raw) > maxExpectedSidecarBytes {
		t.Fatalf("sidecar %s is %d bytes; want <= %d bytes (content must not be embedded)", sidecarPath, len(raw), maxExpectedSidecarBytes)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshaling sidecar %s: %v", sidecarPath, err)
	}
	if _, hasContent := fields["content"]; hasContent {
		t.Fatalf("sidecar %s contains a \"content\" field; want metadata only", sidecarPath)
	}
}

func TestSidecarsOmitContentAndStaySmallAtMaxArtifactBytes(t *testing.T) {
	store, dir := newTestStore(t)
	body := strings.Repeat("a", maxArtifactBytes)
	meta := Metadata{Summary: "large artifact", UserFacing: true, RequestFeedback: true}

	created, err := store.Create("big.md", body, meta)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(created.Content) != maxArtifactBytes || created.Revision != 1 {
		t.Fatalf("Create returned len=%d rev=%d; want %d, 1", len(created.Content), created.Revision, maxArtifactBytes)
	}
	sidecarPath := filepath.Join(dir, "big.md"+metaSuffix)
	assertSidecarOmitsContent(t, sidecarPath)

	got, err := store.Get("big.md")
	if err != nil {
		t.Fatalf("Get after Create: %v", err)
	}
	if got.Content != body || got.Revision != 1 || got.Metadata != meta {
		t.Fatalf("Get after Create returned rev=%d meta=%+v len=%d", got.Revision, got.Metadata, len(got.Content))
	}

	// Exported Artifact JSON serialization must continue to include "content".
	artJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal(Artifact): %v", err)
	}
	var exported map[string]any
	if err := json.Unmarshal(artJSON, &exported); err != nil {
		t.Fatalf("json.Unmarshal(Artifact): %v", err)
	}
	if _, hasContent := exported["content"]; !hasContent {
		t.Fatal("exported Artifact JSON is missing \"content\" field")
	}

	arts, err := store.List()
	if err != nil {
		t.Fatalf("List after Create: %v", err)
	}
	if len(arts) != 1 || arts[0].Content != "" || arts[0].Revision != 1 || arts[0].Metadata != meta {
		t.Fatalf("List after Create = %+v", arts)
	}

	updatedBody := strings.Repeat("b", maxArtifactBytes)
	updatedMeta := Metadata{Summary: "updated large", UserFacing: false, RequestFeedback: true}
	updated, err := store.Update("big.md", updatedBody, &updatedMeta)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if len(updated.Content) != maxArtifactBytes || updated.Revision != 2 || updated.Metadata != updatedMeta {
		t.Fatalf("Update returned len=%d rev=%d meta=%+v", len(updated.Content), updated.Revision, updated.Metadata)
	}
	assertSidecarOmitsContent(t, sidecarPath)

	got, err = store.Get("big.md")
	if err != nil {
		t.Fatalf("Get after Update: %v", err)
	}
	if got.Content != updatedBody || got.Revision != 2 || got.Metadata != updatedMeta {
		t.Fatalf("Get after Update returned rev=%d meta=%+v len=%d", got.Revision, got.Metadata, len(got.Content))
	}
}

func TestLegacySidecarWithEmbeddedContentReadsAndMigratesOnUpdate(t *testing.T) {
	store, dir := newTestStore(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	rawBody := "authoritative content on disk"
	if err := os.WriteFile(filepath.Join(dir, "legacy.md"), []byte(rawBody), 0o600); err != nil {
		t.Fatal(err)
	}

	createdAt := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	updatedAt := time.Date(2025, 1, 2, 4, 5, 6, 0, time.UTC)
	legacySidecar := Artifact{
		Name:      "legacy.md",
		Path:      filepath.Join(dir, "legacy.md"),
		Content:   strings.Repeat("stale legacy content ", 1024),
		Metadata:  Metadata{Summary: "legacy summary", UserFacing: true},
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
		Revision:  3,
	}
	legacyBytes, err := json.MarshalIndent(legacySidecar, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	sidecarPath := filepath.Join(dir, "legacy.md"+metaSuffix)
	if err := os.WriteFile(sidecarPath, legacyBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Missing sidecar must still yield revision 0.
	if err := os.WriteFile(filepath.Join(dir, "orphan.md"), []byte("no sidecar"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := store.Get("legacy.md")
	if err != nil {
		t.Fatalf("Get(legacy.md): %v", err)
	}
	if got.Content != rawBody || got.Revision != 3 || got.Metadata != legacySidecar.Metadata || !got.CreatedAt.Equal(createdAt) {
		t.Fatalf("Get(legacy.md) = %+v", got)
	}

	orphan, err := store.Get("orphan.md")
	if err != nil {
		t.Fatalf("Get(orphan.md): %v", err)
	}
	if orphan.Content != "no sidecar" || orphan.Revision != 0 {
		t.Fatalf("Get(orphan.md) = %+v", orphan)
	}

	arts, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(arts) != 2 {
		t.Fatalf("List returned %d artifacts; want 2", len(arts))
	}
	if arts[0].Name != "legacy.md" || arts[0].Content != "" || arts[0].Revision != 3 || arts[0].Metadata != legacySidecar.Metadata {
		t.Fatalf("List[0] = %+v", arts[0])
	}
	if arts[1].Name != "orphan.md" || arts[1].Content != "" || arts[1].Revision != 0 {
		t.Fatalf("List[1] = %+v", arts[1])
	}

	// Update must rewrite the legacy sidecar without "content" while preserving CreatedAt and Metadata.
	updated, err := store.Update("legacy.md", "migrated body", nil)
	if err != nil {
		t.Fatalf("Update(legacy.md): %v", err)
	}
	if updated.Content != "migrated body" || updated.Revision != 4 || updated.Metadata != legacySidecar.Metadata || !updated.CreatedAt.Equal(createdAt) {
		t.Fatalf("Update(legacy.md) = %+v", updated)
	}
	assertSidecarOmitsContent(t, sidecarPath)
}

func BenchmarkStoreList(b *testing.B) {
	store, err := NewStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	const (
		artifactCount = 20
		artifactSize  = 1 << 20 // 1 MiB each
	)
	body := strings.Repeat("x", artifactSize)
	for i := range artifactCount {
		name := fmt.Sprintf("doc-%02d.md", i)
		if _, err := store.Create(name, body, Metadata{Summary: "large doc"}); err != nil {
			b.Fatal(err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		arts, err := store.List()
		if err != nil {
			b.Fatal(err)
		}
		if len(arts) != artifactCount {
			b.Fatalf("List returned %d artifacts; want %d", len(arts), artifactCount)
		}
	}
}
