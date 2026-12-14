package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/anthropicaccount"
)

func TestAccountSubcommandViaExitStatus(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.WriteFile(filepath.Join(home, anthropicaccount.RegistryName), []byte("main wrkspc_01Main\nalt wrkspc_01Alt\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// manvi account --help exits 0 and does not touch the working tree.
	var out, notes bytes.Buffer
	if code := exitStatus(&out, &notes, []string{"account", "--help"}); code != 0 {
		t.Fatalf("manvi account --help exited %d (stdout=%q stderr=%q)", code, out.String(), notes.String())
	}
	if !strings.Contains(out.String(), "manvi account exec") {
		t.Errorf("manvi account --help missing usage:\n%s", out.String())
	}

	// manvi account which --json matches the anthropic-account contract.
	out.Reset()
	notes.Reset()
	if code := exitStatus(&out, &notes, []string{"account", "which", "--json", "--repo", home}); code != 0 {
		t.Fatalf("manvi account which --json exited %d (stderr=%q)", code, notes.String())
	}
	var report anthropicaccount.WhichReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal which report: %v\nraw: %s", err, out.String())
	}
	if report.Account != "main" || report.Source != "default" || report.Workspace != "wrkspc_01Main" {
		t.Fatalf("unexpected report: %+v", report)
	}

	// manvi account list --json
	out.Reset()
	notes.Reset()
	if code := exitStatus(&out, &notes, []string{"account", "list", "--json"}); code != 0 {
		t.Fatalf("manvi account list --json exited %d (stderr=%q)", code, notes.String())
	}
	var accounts []anthropicaccount.Account
	if err := json.Unmarshal(out.Bytes(), &accounts); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(accounts) != 2 || accounts[0].Name != "main" || accounts[1].Name != "alt" {
		t.Fatalf("unexpected accounts: %+v", accounts)
	}

	// manvi account (no subcommand) exits 2.
	out.Reset()
	notes.Reset()
	if code := exitStatus(&out, &notes, []string{"account"}); code != 2 {
		t.Fatalf("manvi account exited %d, want 2", code)
	}
}
