// SPDX-FileCopyrightText: 2026 Bharath Chandra Vaddaram
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// Two `manvi serve` processes that share a state directory are handed the same
// tickets at the same moments. Each ticket is good for one of them.
func TestTwoServersAcceptOneApprovalTicketOnce(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	start := func() func(line []byte) <-chan string {
		// The test binary is `manvi serve` when it is called so: see TestMain.
		cmd := exec.CommandContext(t.Context(), self, "serve", "--approval-public-key", base64.StdEncoding.EncodeToString(pub)) //nolint:gosec // G204: re-executes this test binary
		cmd.Env = append(os.Environ(), "MANVI_STATE_DIR="+state)
		cmd.Dir = t.TempDir()
		cmd.Stderr = os.Stderr
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
		replies := bufio.NewReader(out)
		return func(line []byte) <-chan string {
			action := make(chan string, 1)
			go func() {
				if _, err := in.Write(line); err != nil {
					action <- err.Error()
					return
				}
				raw, err := replies.ReadBytes('\n')
				if err != nil {
					action <- err.Error()
					return
				}
				var resp serve.Response
				var d policy.Decision
				if err := json.Unmarshal(raw, &resp); err != nil || json.Unmarshal(resp.Result, &d) != nil {
					action <- string(raw)
					return
				}
				action <- string(d.Action)
			}()
			return action
		}
	}
	first, second := start(), start()

	const head = "0123456789abcdef0123456789abcdef01234567"
	for i := range 300 {
		ticket, err := policy.SignApprovalTicket(priv, "acme/gitpulse", []policy.BulkPlanItem{{Number: 7, Action: "ready", HeadOID: head}}, "human:test", time.Now(), 5*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		params, err := json.Marshal(serve.CommandCheckParams{Command: "gh pr ready 7 --repo acme/gitpulse", ApprovalTicket: ticket, PRHeadOID: head})
		if err != nil {
			t.Fatal(err)
		}
		line, err := json.Marshal(serve.Request{ID: "1", Op: serve.OpPolicyCheckCommand, Params: params})
		if err != nil {
			t.Fatal(err)
		}
		line = append(line, '\n')
		a, b := first(line), second(line)
		got := []string{<-a, <-b}
		if (got[0] != "allow" || got[1] != "deny") && (got[0] != "deny" || got[1] != "allow") {
			t.Fatalf("ticket %d: the two servers answered %q, want one allow and one deny", i, got)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "approval-nonces.json")); err != nil {
		t.Fatal(err)
	}
}
