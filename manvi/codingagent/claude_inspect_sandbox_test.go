package codingagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// An inspect run is recorded as read-only only where its sandbox settings deny
// writes to the checkout, and it is given that denial wherever Claude's sandbox
// is the one in charge.
func TestClaudeInspectSandboxDeniesTheCheckout(t *testing.T) {
	lastSettings := func(t *testing.T, args []string) sandbox.ClaudeSettings {
		t.Helper()
		var parsed sandbox.ClaudeSettings
		i := slices.Index(args, "--settings")
		if i < 0 || i+1 >= len(args) {
			t.Fatalf("no --settings in %v", args)
		}
		if err := json.Unmarshal([]byte(args[i+1]), &parsed); err != nil {
			t.Fatalf("--settings: %v", err)
		}
		return parsed
	}
	resolve := func(t *testing.T, mode, root string, seat envOverrides) ([]string, Sandbox) {
		t.Helper()
		args, sb, _, err := resolveClaudeIsolation(t.Context(), root, mode, claudeArgs("plan", "s1"), seat)
		if err != nil {
			t.Fatal(err)
		}
		return args, sb
	}
	// operator is a config directory whose user settings hold settings.
	operator := func(t *testing.T, settings string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	check := func(t *testing.T, seat envOverrides) {
		t.Helper()
		root := checkoutRoot(t)
		args, sb := resolve(t, "inspect", root, seat)
		got := lastSettings(t, args)
		if !slices.Contains(got.Sandbox.Filesystem.DenyWrite, root) || !got.Sandbox.FailIfUnavailable || got.Sandbox.AllowUnsandboxedCommands {
			t.Fatalf("inspect sandbox is not strict: %v", args)
		}
		if !slices.ContainsFunc(got.Permissions.Deny, func(r string) bool { return strings.HasPrefix(r, "Edit(") && strings.Contains(r, filepath.Base(root)) }) {
			t.Fatalf("no Edit rule for the checkout: %v", got.Permissions.Deny)
		}
		if sb.Type != "readOnly" || len(sb.WritableRoots) != 0 {
			t.Fatalf("inspect: record %+v", sb)
		}
		args, sb = resolve(t, "edit", root, seat)
		if slices.Contains(args, "--settings") && slices.Contains(lastSettings(t, args).Sandbox.Filesystem.DenyWrite, root) {
			t.Fatalf("edit was denied its checkout: %v", args)
		}
		if sb.Type != "workspaceWrite" {
			t.Fatalf("edit: record %+v", sb)
		}
	}
	// What opens the sandbox from the operator's side.
	opened := map[string]string{
		"excluded commands":      `"excludedCommands":["docker *"]`,
		"isolation switched off": `"filesystem":{"disabled":true}`,
	}
	t.Run("settings Manvi builds", func(t *testing.T) {
		t.Setenv("MANVI_CLAUDE_SANDBOX", "1")
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
		check(t, envOverrides{})
		for name, extra := range opened {
			t.Setenv("CLAUDE_CONFIG_DIR", operator(t, `{"sandbox":{`+extra+`}}`))
			if _, sb := resolve(t, "inspect", checkoutRoot(t), envOverrides{}); sb.Type != "workspaceWrite" {
				t.Errorf("%s: record %+v", name, sb)
			}
		}
	})
	t.Run("settings under the run's own HOME", func(t *testing.T) {
		t.Setenv("MANVI_CLAUDE_SANDBOX", "1")
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		home := t.TempDir()
		if err := os.Mkdir(filepath.Join(home, ".claude"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(`{"sandbox":{"excludedCommands":["docker *"]}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		_, sb := resolve(t, "inspect", checkoutRoot(t), envOverrides{set: []string{"HOME=" + home}})
		if sb.Type != "workspaceWrite" {
			t.Fatalf("record %+v", sb)
		}
	})
	t.Run("the operator's sandbox", func(t *testing.T) {
		t.Setenv("WAYLODE_ISOLATION_POSTURE", "")
		t.Setenv("MANVI_CLAUDE_SANDBOX", "")
		seat := func(dir string) envOverrides { return envOverrides{set: []string{"CLAUDE_CONFIG_DIR=" + dir}} }
		check(t, seat(operator(t, `{"sandbox":{"enabled":true}}`)))
		for name, extra := range opened {
			dir := operator(t, `{"sandbox":{"enabled":true,`+extra+`}}`)
			if _, sb := resolve(t, "inspect", checkoutRoot(t), seat(dir)); sb.Type != "workspaceWrite" {
				t.Errorf("%s: record %+v", name, sb)
			}
		}
	})
	t.Run("an outer container denies nothing", func(t *testing.T) {
		sandbox.StubOuterContainerMarkerForTest(t, true)
		_, sb := resolve(t, "inspect", checkoutRoot(t), envOverrides{})
		if sb.Type != "workspaceWrite" {
			t.Fatalf("record %+v claims what nothing enforces", sb)
		}
	})
}
