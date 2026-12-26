package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// A lookup too slow to answer is refused before anything is claimed: the saved
// attempt and its follow-up are as they were, and the next try starts in the
// same checkout.
func TestManagedSlowServerLookupClaimsNothing(t *testing.T) {
	lookup := func(ctx context.Context, cwd string) error {
		_, err := hostprogram.Component{Path: "devmap"}.For(ctx, cwd)
		return err
	}
	var m *managedLifecycle
	// The factory looks the program up itself where nobody has, as serve's does.
	m = armFollowParent(t, func(ctx context.Context, o codingagent.Options) (*managedTestSession, error) {
		if o.McpServers == nil {
			if err := lookup(ctx, o.Cwd); err != nil {
				return nil, err
			}
		}
		s := m.fixtureSession(ctx, o)
		s.withRequest, s.leaveOpen = false, false
		s.config.Thread.ID = o.Resume
		return s, nil
	})
	// Only now: building the store above needs the person's PATH.
	hp.SetPath(t, hp.Installed(t, "git"))
	m.runner.SetSessionServers(func(ctx context.Context, _, _, cwd string) ([]codingagent.McpServer, error) {
		if err := lookup(ctx, cwd); err != nil {
			return nil, err
		}
		return []codingagent.McpServer{}, nil
	})
	next := strings.ReplaceAll(strings.ReplaceAll(m.prepare, `"id":"run"`, `"id":"run2"`), `"request_id":"prep"`, `"request_id":"prep2"`)
	enhancementCall(t, m.client, "runs.prepare", next)
	prepare := func(ctx context.Context, request string) (ManagedPrepared, error) {
		return m.runner.Prepare(ctx, json.RawMessage(fmt.Sprintf(`{"id":"run2","request_id":%q,"expected_revision":1,"parent_run_id":"run"}`, request)))
	}

	_, err := prepare(hostprogram.WithLookupLimit(t.Context(), 0), "slow")
	if err == nil || !strings.Contains(err.Error(), "looking for devmap took too long; try again") {
		t.Errorf("err = %v", err)
	}
	run, _, readErr := m.runner.run(t.Context(), "run2")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if run.State != "prepared" || run.Revision != 1 {
		t.Errorf("the attempt is %s at revision %d", run.State, run.Revision)
	}
	if ready, err := m.runner.Follow(json.RawMessage(`{"id":"run"}`)); err != nil || ready.State != "ready" {
		t.Errorf("the follow-up is %+v, %v", ready, err)
	}

	prepared, err := prepare(t.Context(), "again")
	if err != nil || prepared.Phase != "awaiting_activation" {
		t.Fatalf("second try: %+v %v", prepared, err)
	}
	if _, err := m.runner.Activate(t.Context(), json.RawMessage(fmt.Sprintf(`{"id":"run2","owner_id":%q,"session_id":%q,"process_id":123,"process_start":"fixture-native-observation"}`, prepared.Owner, prepared.Session))); err != nil {
		t.Fatal(err)
	}
}
