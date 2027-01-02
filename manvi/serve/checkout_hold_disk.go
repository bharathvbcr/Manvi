package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
)

const (
	// checkoutHoldFile records the provider PID and OS start stamp holding a
	// checkout on disk so a restarted daemon refuses to overwrite instruction
	// files or admit concurrent runs while that process group remains alive or
	// unconfirmed.
	checkoutHoldFile     = ".devcouncil/managed-checkout-hold.json"
	maxCheckoutHoldBytes = 16 << 10
	checkoutHoldVersion  = 1
)

// persistedCheckoutHold is the on-disk record of a checkout held by a live or
// unconfirmed managed provider process.
type persistedCheckoutHold struct {
	Version      int    `json:"version"`
	RunID        string `json:"run_id"`
	OwnerID      string `json:"owner_id,omitempty"`
	ProcessID    int    `json:"process_id"`
	ProcessStart string `json:"process_start"`
	HarnessFile  string `json:"harness_file,omitempty"`
	HarnessNonce string `json:"harness_nonce,omitempty"`
	Since        int64  `json:"since"`
}

// processLivenessCheck inspects whether (pid, expectedStart) is still alive or
// unconfirmed. Tests override it to simulate unsupported platforms or custom
// process states.
var processLivenessCheck = codingagent.CheckProcessAlive

// signalProcessGroup terminates a held process group during post-restart reap.
// Tests may override it.
var signalProcessGroup = proc.KillGroup

func writeCheckoutHold(root string, hold persistedCheckoutHold) error {
	if root == "" || hold.ProcessID <= 0 {
		return nil
	}
	hold.Version = checkoutHoldVersion
	if hold.Since == 0 {
		hold.Since = time.Now().Unix()
	}
	data, err := json.Marshal(hold)
	if err != nil {
		return err
	}
	return devcouncil.WritePinned(root, checkoutHoldFile, data, 0o600)
}

func readCheckoutHold(root string) (persistedCheckoutHold, bool, error) {
	if root == "" {
		return persistedCheckoutHold{}, false, nil
	}
	raw, err := devcouncil.ReadPinned(root, checkoutHoldFile, maxCheckoutHoldBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return persistedCheckoutHold{}, false, nil
		}
		return persistedCheckoutHold{}, false, err
	}
	var hold persistedCheckoutHold
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&hold); err != nil {
		return persistedCheckoutHold{}, true, fmt.Errorf("decode checkout hold: %w", err)
	}
	if hold.Version != checkoutHoldVersion || hold.ProcessID <= 0 {
		return persistedCheckoutHold{}, true, errors.New("invalid checkout hold record")
	}
	return hold, true, nil
}

func removeCheckoutHold(root string) error {
	if root == "" {
		return nil
	}
	if err := devcouncil.RemovePinned(root, checkoutHoldFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// checkPersistedCheckoutHold checks whether root has a persisted checkout hold
// whose recorded provider process_id / process_start is still alive or cannot
// be confirmed exited. It fails closed: if the hold file cannot be read or
// liveness cannot be confirmed (e.g. ErrProcessStartUnsupported), it returns an
// E_HARNESS_BUSY refusal and leaves the checkout untouched. Only when the
// process and its process group are confirmed gone does it clear the stale hold
// file and return nil.
func checkPersistedCheckoutHold(root string) error {
	hold, ok, err := readCheckoutHold(root)
	if !ok {
		return nil
	}
	if err != nil {
		return harnessBusy("checkout hold record at %s could not be verified (%v); refusing to overwrite instruction files until resolved", checkoutHoldFile, err)
	}
	alive, livenessErr := processLivenessCheck(hold.ProcessID, hold.ProcessStart)
	if livenessErr != nil {
		return harnessBusy("managed run %s (pid %d) checkout hold cannot be cleared because process liveness is unconfirmed (%v); refusing to overwrite instruction files or admit a new run", hold.RunID, hold.ProcessID, livenessErr)
	}
	if alive {
		since := time.Unix(hold.Since, 0).UTC().Format(time.RFC3339)
		return harnessBusy("managed run %s (pid %d, held since %s) still has a live provider process or process group; refusing to overwrite instruction files or admit a new run until the process group exits", hold.RunID, hold.ProcessID, since)
	}
	// Confirmed dead: clear the stale hold record so recovery can proceed.
	_ = removeCheckoutHold(root)
	return nil
}

// processHoldSession is a minimal ManagedSession backed solely by a recorded
// (pid, processStart) pair for checkout holds reloaded across daemon restarts.
// Only PID() and Close() are used by the background reaper.
type processHoldSession struct {
	pid          int
	processStart string
}

func (p *processHoldSession) PID() int { return p.pid }
func (p *processHoldSession) Initialize(context.Context) error {
	return errors.New("held process session cannot be initialized")
}
func (p *processHoldSession) Effective() codingagent.Effective { return codingagent.Effective{} }
func (p *processHoldSession) StartTurn(context.Context, string) error {
	return errors.New("held process session cannot start turns")
}
func (p *processHoldSession) ContinueTurn(context.Context, string) error {
	return codingagent.ErrContinueUnsupported
}
func (p *processHoldSession) Done() <-chan struct{} { return nil }
func (p *processHoldSession) Next(context.Context) (codingagent.Event, error) {
	return codingagent.Event{}, errors.New("held process session has no stream")
}
func (p *processHoldSession) ValidateResponse(codingagent.Request, codingagent.Response) error {
	return errors.New("held process session has no callbacks")
}
func (p *processHoldSession) Respond(context.Context, codingagent.Request, codingagent.Response) error {
	return errors.New("held process session has no callbacks")
}

func (p *processHoldSession) Close() (codingagent.Exit, error) {
	alive, err := processLivenessCheck(p.pid, p.processStart)
	if err != nil {
		return codingagent.Exit{Reaped: false, GroupLive: true}, err
	}
	if !alive {
		return codingagent.Exit{Reaped: true, Code: -1, GroupLive: false}, nil
	}
	signalProcessGroup(p.pid)
	// Re-probe briefly after signalling.
	alive, err = processLivenessCheck(p.pid, p.processStart)
	if err != nil {
		return codingagent.Exit{Reaped: false, GroupLive: true}, err
	}
	if !alive {
		return codingagent.Exit{Reaped: true, Code: -1, GroupLive: false}, nil
	}
	return codingagent.Exit{Reaped: false, GroupLive: true}, fmt.Errorf("process group %d still has live members", p.pid)
}
