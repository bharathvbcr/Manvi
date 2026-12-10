package devcouncil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/artifacts"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func (r *Registry) artifactTools() []tools.Tool {
	return []tools.Tool{
		r.gated(tools.Tool{
			Schema: schema("devcouncil_create_artifact",
				"Create a persistent structured artifact (e.g. implementation plan, walkthrough, research notes, "+
					"architecture design document) under .devcouncil/artifacts/.",
				`{"type":"object","properties":{"name":{"type":"string","description":"artifact filename (e.g. implementation_plan.md)"},"content":{"type":"string","description":"artifact document contents"},"metadata":{"type":"object","properties":{"summary":{"type":"string"},"user_facing":{"type":"boolean"},"request_feedback":{"type":"boolean"}},"required":["summary"]}},"required":["name","content","metadata"]}`),
			Group:    tools.GroupArtifact,
			Handler:  r.createArtifact,
			Extended: true,
		}, r.artifactWriteGate("creating an artifact")),
		r.gated(tools.Tool{
			Schema: schema("devcouncil_update_artifact",
				"Update an existing structured artifact's content and metadata, incrementing its revision.",
				`{"type":"object","properties":{"name":{"type":"string","description":"artifact filename (e.g. implementation_plan.md)"},"content":{"type":"string","description":"new artifact contents"},"metadata":{"type":"object","properties":{"summary":{"type":"string"},"user_facing":{"type":"boolean"},"request_feedback":{"type":"boolean"}}}},"required":["name","content"]}`),
			Group:    tools.GroupArtifact,
			Handler:  r.updateArtifact,
			Extended: true,
		}, r.artifactWriteGate("updating an artifact")),
		{
			Schema: schema("devcouncil_list_artifacts",
				"List all persistent artifacts currently recorded in .devcouncil/artifacts/.",
				`{"type":"object","properties":{}}`),
			Group:    tools.GroupArtifact,
			ReadOnly: true,
			Handler:  r.listArtifacts,
			Extended: true,
		},
	}
}

// artifactDir is the subtree every artifact lands in, relative to the
// repository root. Named here so the refusals below can point at it.
const artifactDir = ".devcouncil/artifacts"

// artifactStoreScope is what an artifact write admits about how it was judged:
// the scope rungs never ran on it. No task plans a file under
// `.devcouncil/artifacts/`, and none should have to, so the write is authorised
// by the store's confinement rather than by the plan — and an allow reached
// that way must not be indistinguishable from one the plan authorised.
const artifactStoreScope = "scope.artifact_store"

func (r *Registry) getArtifactStore() (*artifacts.Store, error) {
	if r.deps.Artifacts != nil {
		return r.deps.Artifacts, nil
	}
	if r.deps.ArtifactsErr != nil {
		return nil, fmt.Errorf("the artifact store is unavailable: %w", r.deps.ArtifactsErr)
	}
	// No store was handed in. MANVI_STATE_DIR names where state lives, and a
	// store built under the project root would ignore it.
	if dir := os.Getenv("MANVI_STATE_DIR"); dir != "" {
		return nil, errors.New("the artifact store is unavailable: none was configured for MANVI_STATE_DIR=" + dir)
	}
	return artifacts.NewStoreUnder(r.deps.Root, filepath.Join(".devcouncil", "artifacts"))
}

func (r *Registry) createArtifact(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Name     string             `json:"name"`
		Content  string             `json:"content"`
		Metadata artifacts.Metadata `json:"metadata"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.Name) == "" {
		return tools.Errorf("artifact name is required")
	}

	store, err := r.getArtifactStore()
	if err != nil {
		return tools.Errorf("accessing artifact store: %v", err)
	}

	art, err := store.Create(args.Name, args.Content, args.Metadata) //nolint:contextcheck // Store.Create takes no context; the directory-creation lock wait inside it is bounded by treefile.aliasLockWait, so an abandoned call cannot queue forever
	if err != nil && !errors.Is(err, artifacts.ErrPublishedUnsynced) {
		return tools.Errorf("creating artifact: %v", err)
	}
	if art == nil {
		// Create returns the artifact beside ErrPublishedUnsynced; a store that
		// did not is refused here rather than dereferenced.
		return tools.Errorf("creating artifact: the store reported a published write but returned no artifact (%v)", err)
	}

	// The artifact's path is reported like any other write. Whether an
	// end-of-turn check has anything useful to say about a plan document is
	// the checker's judgement, not this handler's: a handler that quietly
	// withheld paths it thought uninteresting would be deciding coverage by
	// omission, and the one thing downstream must never have to guess is
	// whether a short list is short because little was written or because
	// something filtered it.
	return artifactSaved("created", art, err)
}

func (r *Registry) updateArtifact(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Name     string              `json:"name"`
		Content  string              `json:"content"`
		Metadata *artifacts.Metadata `json:"metadata,omitempty"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.Name) == "" {
		return tools.Errorf("artifact name is required")
	}

	store, err := r.getArtifactStore()
	if err != nil {
		return tools.Errorf("accessing artifact store: %v", err)
	}

	art, err := store.Update(args.Name, args.Content, args.Metadata) //nolint:contextcheck // Store.Update takes no context; the lock wait inside it is bounded by artifacts.lockWait, so an abandoned call cannot queue forever
	if err != nil && !errors.Is(err, artifacts.ErrPublishedUnsynced) {
		return tools.Errorf("updating artifact: %v", err)
	}
	if art == nil {
		// Update returns the artifact beside ErrPublishedUnsynced; a store that
		// did not is refused here rather than dereferenced.
		return tools.Errorf("updating artifact: the store reported a published write but returned no artifact (%v)", err)
	}

	// The artifact's path is reported like any other write. Whether an
	// end-of-turn check has anything useful to say about a plan document is
	// the checker's judgement, not this handler's: a handler that quietly
	// withheld paths it thought uninteresting would be deciding coverage by
	// omission, and the one thing downstream must never have to guess is
	// whether a short list is short because little was written or because
	// something filtered it.
	return artifactSaved("updated", art, err)
}

// artifactSaved is the result of a Create or Update that wrote the artifact.
// err is nil, or matches artifacts.ErrPublishedUnsynced: the artifact is
// published and readable, but syncing its directory failed, so it may not
// survive a crash. That is reported as a saved artifact carrying a warning in
// the payload. It is not an error result: the artifact exists, a retry of
// "create" would only answer that it exists, and a silent success would hide
// the risk. It is deliberately not Result.Degraded, which feeds the policy
// outcome "allowed but not on the rules alone" and would misreport this.
func artifactSaved(status string, art *artifacts.Artifact, err error) tools.Result {
	payload := map[string]any{
		"status":   status,
		"artifact": art.Name,
		"revision": art.Revision,
		"path":     art.Path,
		"summary":  art.Metadata.Summary,
	}
	if err != nil {
		payload["durability"] = "unconfirmed"
		payload["warning"] = "the artifact was saved and can be read, but syncing its directory failed, so it may not survive a crash; do not retry the write"
	}
	result := ok(payload)
	result.Wrote = []string{art.Path}
	return result
}

func (r *Registry) listArtifacts(ctx context.Context, call tools.Call) tools.Result {
	store, err := r.getArtifactStore()
	if err != nil {
		return tools.Errorf("accessing artifact store: %v", err)
	}

	arts, err := store.List()
	skipped, err := skippedArtifactEntries(err)
	if err != nil {
		return tools.Errorf("listing artifacts: %v", err)
	}

	var list []map[string]any
	for _, a := range arts {
		list = append(list, map[string]any{
			"name":        a.Name,
			"path":        a.Path,
			"revision":    a.Revision,
			"summary":     a.Metadata.Summary,
			"user_facing": a.Metadata.UserFacing,
			"updated_at":  a.UpdatedAt,
		})
	}

	result := map[string]any{
		"count":     len(list),
		"artifacts": list,
	}
	if len(skipped) > 0 {
		// An entry the store would not read is named, with the reason, rather
		// than left out of a list that then looks complete.
		result["skipped"] = skipped
		result["complete"] = false
	}
	return ok(result)
}

// skippedArtifactEntries separates the store's partial-list report from a real
// failure: a *artifacts.PartialListError means the readable artifacts were
// returned and the entries it names were not, which is a qualified success; any
// other error is a failure of the listing itself and is passed through.
func skippedArtifactEntries(err error) ([]map[string]any, error) {
	if err == nil {
		return nil, nil
	}
	var partial *artifacts.PartialListError
	if !errors.As(err, &partial) {
		return nil, err
	}
	skipped := make([]map[string]any, len(partial.Skipped))
	for i, e := range partial.Skipped {
		skipped[i] = map[string]any{"name": e.Name, "reason": e.Reason}
	}
	return skipped, nil
}
