package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

const (
	runManifestVersion = 1
	maxManifestBytes   = 256 << 10
)

// RunManifest is the on-disk record of a managed run (active shim or held
// checkout) persisted by `manvi serve` so a restarted daemon can adopt live
// shims, reload checkout holds, and reconcile dead shims cleanly.
type RunManifest struct {
	Version       int    `json:"version"`
	RunID         string `json:"run_id"`
	OwnerID       string `json:"owner_id"`
	SessionID     string `json:"session_id"`
	Provider      string `json:"provider"`
	Cwd           string `json:"cwd"`
	Mode          string `json:"mode"`
	Phase         string `json:"phase"`
	Activated     bool   `json:"activated"`
	ShimSocket    string `json:"shim_socket,omitempty"`
	ShimPID       int    `json:"shim_pid,omitempty"`
	ShimStart     string `json:"shim_start,omitempty"`
	ProcessID     int    `json:"process_id"`
	ProcessStart  string `json:"process_start"`
	ThreadID      string `json:"thread_id,omitempty"`
	TurnID        string `json:"turn_id,omitempty"`
	Configuration string `json:"configuration,omitempty"`
	LastSeq       uint64 `json:"last_seq,omitempty"`
	CheckoutRoot  string `json:"checkout_root,omitempty"`
	WantsHarness  bool   `json:"wants_harness,omitempty"`
	HarnessFile   string `json:"harness_file,omitempty"`
	HarnessNonce  string `json:"harness_nonce,omitempty"`
	HarnessDigest string `json:"harness_digest,omitempty"`
	Held          bool   `json:"held,omitempty"`
	HeldSince     int64  `json:"held_since,omitempty"`
	HeldLastClose string `json:"held_last_close,omitempty"`
	RevisableHold bool   `json:"revisable_hold,omitempty"`
	UpdatedAt     int64  `json:"updated_at"`
}

// AdoptSummary reports what ManagedRunner.Adopt found on startup.
type AdoptSummary struct {
	Adopted    []string
	Held       []string
	Reconciled []string
}

type shimLauncherFunc func(ctx context.Context, selfProgram string, cfg ShimLaunchConfig) (*ShimClient, ShimReady, error)

func unwrapDetachable(s ManagedSession) (detachableSession, bool) {
	if s == nil {
		return nil, false
	}
	if d, ok := s.(detachableSession); ok {
		return d, true
	}
	if u, ok := s.(interface{ Unwrap() ManagedSession }); ok {
		return unwrapDetachable(u.Unwrap())
	}
	return nil, false
}

// SetStateDir configures the mode-0700 directory where run manifests and shim
// sockets are persisted. It validates directory ownership and permissions
// following the same rules as ListenSocket.
func (r *ManagedRunner) SetStateDir(dir string) error {
	if r == nil {
		return nil
	}
	if dir == "" || !filepath.IsAbs(dir) {
		return errors.New("managed state directory must be an absolute path")
	}
	uid := uint32(os.Geteuid()) // #nosec G115 -- unix uid
	if err := checkSocketDir(dir, uid); err != nil {
		return err
	}
	manifestsDir := filepath.Join(dir, "manifests")
	if err := checkSocketDir(manifestsDir, uid); err != nil {
		return err
	}
	shimsDir := filepath.Join(dir, "s")
	if err := checkSocketDir(shimsDir, uid); err != nil {
		return err
	}
	r.mu.Lock()
	r.stateDir = dir
	r.shimDir = shimsDir
	r.mu.Unlock()
	return nil
}

// EnableShims enables per-run supervisor shims for all managed runs launched by
// this runner. It verifies platform support (kernel peer-UID Unix sockets and
// process_start checks) and fails closed with ErrShimUnsupportedPlatform on
// unsupported platforms.
func (r *ManagedRunner) EnableShims(selfProgram, stateDir string) error {
	if r == nil {
		return nil
	}
	if err := CheckShimPlatformSupport(); err != nil {
		return err
	}
	if err := r.SetStateDir(stateDir); err != nil {
		return err
	}
	r.mu.Lock()
	r.shimProgram = selfProgram
	r.shimEnabled = true
	if r.shimLauncher == nil {
		r.shimLauncher = StartShimProcess
	}
	r.mu.Unlock()
	return nil
}

func (r *ManagedRunner) manifestPath(runID string) (string, bool) {
	r.mu.Lock()
	dir := r.stateDir
	r.mu.Unlock()
	if dir == "" || runID == "" || strings.ContainsAny(runID, `/\`) || runID == "." || runID == ".." {
		return "", false
	}
	return filepath.Join(dir, "manifests", runID+".json"), true
}

func (r *ManagedRunner) saveManifest(m RunManifest) error {
	path, ok := r.manifestPath(m.RunID)
	if !ok {
		return nil
	}
	m.Version = runManifestVersion
	m.UpdatedAt = time.Now().Unix()
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (r *ManagedRunner) deleteManifest(runID string) {
	path, ok := r.manifestPath(runID)
	if !ok {
		return
	}
	_ = os.Remove(path)
}

func (r *ManagedRunner) saveJobManifest(job *managedJob, held bool, lastClose string) {
	if r == nil || job == nil {
		return
	}
	job.mu.Lock()
	m := RunManifest{
		RunID:         job.id,
		OwnerID:       job.owner,
		SessionID:     job.session,
		Provider:      job.providerName,
		Cwd:           job.cwd,
		Mode:          job.mode,
		Phase:         job.phase,
		Activated:     job.activated,
		ShimSocket:    job.shimSocket,
		ShimPID:       job.shimPID,
		ShimStart:     job.shimStart,
		ProcessID:     job.processID,
		ProcessStart:  job.processStart,
		ThreadID:      job.threadID,
		TurnID:        job.turnID,
		Configuration: job.configuration,
		LastSeq:       job.lastSeq,
		CheckoutRoot:  job.checkout,
		WantsHarness:  job.wantsHarness,
		HarnessFile:   job.harnessFile,
		HarnessDigest: job.harnessDigest,
		Held:          held,
		HeldLastClose: lastClose,
		RevisableHold: job.revisableHold,
	}
	if job.materialised != nil {
		m.HarnessNonce = job.materialised.pending.Nonce
	}
	if d, ok := unwrapDetachable(job.provider); ok {
		if m.ShimSocket == "" {
			m.ShimSocket = d.SocketPath()
		}
		if m.ShimPID == 0 {
			m.ShimPID = d.ShimPID()
		}
		if m.ShimStart == "" {
			m.ShimStart = d.ShimStart()
		}
		if m.ProcessStart == "" {
			m.ProcessStart = d.ProviderStart()
		}
	}
	if m.ProcessID <= 0 && job.provider != nil {
		m.ProcessID = job.provider.PID()
	}
	if held {
		m.Phase = "held"
		m.HeldSince = time.Now().Unix()
	}
	job.mu.Unlock()
	_ = r.saveManifest(m)
}

func readManifestFile(path string) (RunManifest, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return RunManifest{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return RunManifest{}, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() > maxManifestBytes {
		return RunManifest{}, fmt.Errorf("%s exceeds max manifest size", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return RunManifest{}, err
	}
	var m RunManifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&m); err != nil {
		return RunManifest{}, err
	}
	if m.Version != runManifestVersion || m.RunID == "" {
		return RunManifest{}, errors.New("invalid run manifest")
	}
	return m, nil
}

// Adopt scans persisted run manifests on daemon startup, verifies shim and
// provider liveness, adopts live shims into ManagedRunner, reloads persisted
// checkout holds, and reconciles dead shims cleanly.
func (r *ManagedRunner) Adopt(ctx context.Context) (AdoptSummary, error) {
	var summary AdoptSummary
	if r == nil {
		return summary, nil
	}
	r.mu.Lock()
	dir := r.stateDir
	r.mu.Unlock()
	if dir == "" {
		return summary, nil
	}
	manifestsDir := filepath.Join(dir, "manifests")
	entries, err := os.ReadDir(manifestsDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return summary, nil
		}
		return summary, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(manifestsDir, entry.Name())
		m, err := readManifestFile(path)
		if err != nil {
			log.Printf("manvi serve: skipping unreadable run manifest %s: %v", entry.Name(), err)
			continue
		}
		if m.Held {
			if r.adoptHeldManifest(ctx, m) {
				summary.Held = append(summary.Held, m.RunID)
			} else {
				summary.Reconciled = append(summary.Reconciled, m.RunID)
			}
			continue
		}
		if m.ShimSocket != "" {
			if r.adoptLiveShim(ctx, m) {
				summary.Adopted = append(summary.Adopted, m.RunID)
				continue
			}
		}
		// Dead shim or manifest without live socket: check provider liveness and reconcile.
		if r.reconcileDeadManifest(ctx, m) {
			summary.Held = append(summary.Held, m.RunID)
		} else {
			summary.Reconciled = append(summary.Reconciled, m.RunID)
		}
	}
	return summary, nil
}

func (r *ManagedRunner) adoptHeldManifest(ctx context.Context, m RunManifest) bool {
	alive, err := processLivenessCheck(m.ProcessID, m.ProcessStart)
	if err != nil || alive {
		r.reloadCheckoutHold(m)
		return true
	}
	// Confirmed dead: clear checkout hold, restore pending harness block, and delete manifest.
	if m.CheckoutRoot != "" {
		_ = removeCheckoutHold(m.CheckoutRoot)
		if m.HarnessNonce != "" {
			_ = restoreHeldBlock(m.CheckoutRoot, m.HarnessNonce)
		}
	}
	r.reconcileStoreRun(ctx, m, "exited", "Managed provider process confirmed gone after daemon restart; task acceptance requires review")
	r.deleteManifest(m.RunID)
	return false
}

func (r *ManagedRunner) reloadCheckoutHold(m RunManifest) {
	if m.CheckoutRoot == "" {
		return
	}
	resolved, info, ok := resolvedCheckout(m.CheckoutRoot)
	if !ok {
		return
	}
	since := time.Now()
	if m.HeldSince > 0 {
		since = time.Unix(m.HeldSince, 0)
	}
	sess := &processHoldSession{pid: m.ProcessID, processStart: m.ProcessStart}
	b := &blockedCheckout{
		info:      info,
		block:     m.HarnessFile != "" && m.HarnessNonce != "",
		session:   sess,
		revisable: false,
		runID:     m.RunID,
		since:     since,
		root:      resolved,
		file:      m.HarnessFile,
		nonce:     m.HarnessNonce,
		interval:  reapInterval,
		attempts:  maxReapAttempts,
		lastClose: m.HeldLastClose,
	}
	_ = writeCheckoutHold(resolved, persistedCheckoutHold{
		RunID:        m.RunID,
		OwnerID:      m.OwnerID,
		ProcessID:    m.ProcessID,
		ProcessStart: m.ProcessStart,
		HarnessFile:  m.HarnessFile,
		HarnessNonce: m.HarnessNonce,
		Since:        since.Unix(),
	})
	r.mu.Lock()
	r.dropBlocked(info)
	r.blocked = append(r.blocked, b)
	if r.reapStop == nil {
		r.reapStop = make(chan struct{})
	}
	stop := r.reapStop
	r.mu.Unlock()
	go r.reap(b, stop)
}

func (r *ManagedRunner) adoptLiveShim(ctx context.Context, m RunManifest) bool {
	if m.ShimPID > 0 && m.ShimStart != "" {
		alive, err := processLivenessCheck(m.ShimPID, m.ShimStart)
		if err == nil && !alive {
			return false
		}
	}
	dialCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	client, st, err := DialShim(dialCtx, m.ShimSocket, m.LastSeq)
	if err != nil {
		return false
	}

	jctx, jcancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	close(ready)
	initDone := make(chan struct{})
	if st.Initialized {
		close(initDone)
	}
	var resolved string
	var info os.FileInfo
	if m.CheckoutRoot != "" {
		resolved, info, _ = resolvedCheckout(m.CheckoutRoot)
	} else if m.Cwd != "" {
		resolved, info, _ = resolvedCheckout(m.Cwd)
	}
	sup := newSupervisedSession(client, SupervisorConfig{
		RunID:   m.RunID,
		Pool:    r.budgetPool(),
		Steward: r.ResourceSteward(),
		Cancel:  jcancel,
	})
	phase := m.Phase
	if phase == "" {
		if m.Activated || st.TurnStarted {
			phase = "running"
		} else {
			phase = "awaiting_activation"
		}
	}
	job := &managedJob{
		id:            m.RunID,
		owner:         m.OwnerID,
		session:       m.SessionID,
		ctx:           jctx,
		cancel:        jcancel,
		ready:         ready,
		initDone:      initDone,
		done:          make(chan struct{}),
		provider:      sup,
		supervisor:    sup,
		providerName:  m.Provider,
		cwd:           m.Cwd,
		mode:          m.Mode,
		phase:         phase,
		activated:     m.Activated || st.TurnStarted,
		configuration: m.Configuration,
		threadID:      m.ThreadID,
		turnID:        m.TurnID,
		lastSeq:       m.LastSeq,
		shimSocket:    m.ShimSocket,
		shimPID:       st.ShimPID,
		shimStart:     st.ShimStart,
		processID:     st.ProviderPID,
		processStart:  st.ProviderStart,
		checkout:      resolved,
		checkoutInfo:  info,
		wantsHarness:  m.WantsHarness,
		harnessFile:   m.HarnessFile,
		harnessDigest: m.HarnessDigest,
		callbacks:     make(map[string]*managedCallback),
		wake:          make(chan struct{}, 1),
		streamNotify:  make(chan struct{}),
	}
	if job.processStart == "" {
		job.processStart = m.ProcessStart
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = client.Detach()
		jcancel()
		return false
	}
	r.jobs[job.id] = job
	r.mu.Unlock()

	if job.processID > 0 {
		r.memguardRegister(job.id, job.processID)
	}
	if job.activated {
		go r.driveAdopted(job, st)
	} else {
		// Still awaiting activation; guard with abandonment timer.
		go func() {
			timer := time.NewTimer(5 * time.Minute)
			defer timer.Stop()
			select {
			case <-job.done:
				return
			case <-jctx.Done():
			case <-timer.C:
			}
			if job.detached.Load() {
				job.mu.Lock()
				wasActivated := job.activated
				job.mu.Unlock()
				if !wasActivated {
					close(job.done)
				}
				return
			}
			job.mu.Lock()
			activated := job.activated
			if !activated {
				job.activated = true
			}
			job.mu.Unlock()
			if !activated {
				exit, closeErr := sup.Close()
				r.memguardUnregisterJob(job, sup.PID())
				_ = r.finish(job, "unresolved", nil, errors.Join(errors.New("adopted preparation ended before activation"), closeErr), "interrupted", unconfirmedSession(sup, exit))
				job.endContinuation()
				r.recordHistory(job)
				job.cancel()
				close(job.done)
			}
		}()
	}
	return true
}

func (r *ManagedRunner) reconcileDeadManifest(ctx context.Context, m RunManifest) bool {
	if m.ShimSocket != "" {
		// Clean up stale socket file if it's no longer served.
		uid := uint32(os.Geteuid()) // #nosec G115 -- unix uid
		_ = clearStaleSocket(ctx, m.ShimSocket, uid)
	}
	alive, lerr := processLivenessCheck(m.ProcessID, m.ProcessStart)
	if lerr != nil || alive {
		// Provider process is still alive or unconfirmed: hold checkout and block harness recovery.
		m.Held = true
		if m.HeldSince == 0 {
			m.HeldSince = time.Now().Unix()
		}
		if lerr != nil {
			m.HeldLastClose = lerr.Error()
		}
		_ = r.saveManifest(m)
		r.reloadCheckoutHold(m)
		r.reconcileStoreRun(ctx, m, "unresolved", "Supervisor shim died while provider process remained alive or unconfirmed; checkout is held")
		return true
	}
	// Provider confirmed dead: clear checkout hold, restore any pending harness block, reconcile store.
	if m.CheckoutRoot != "" {
		_ = removeCheckoutHold(m.CheckoutRoot)
		if m.HarnessNonce != "" {
			_ = restoreHeldBlock(m.CheckoutRoot, m.HarnessNonce)
		}
	}
	r.reconcileStoreRun(ctx, m, "unresolved", "Supervisor shim and provider process exited while manvi serve was offline; task acceptance requires review")
	r.deleteManifest(m.RunID)
	return false
}

func (r *ManagedRunner) reconcileStoreRun(ctx context.Context, m RunManifest, outcome, reason string) {
	if r.client == nil || m.RunID == "" {
		return
	}
	storeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	run, _, err := r.run(storeCtx, m.RunID)
	if err != nil {
		return
	}
	if run.State != "preparing" && run.State != "running" {
		return
	}
	reqID, err := generationID()
	if err != nil {
		return
	}
	input, err := json.Marshal(struct {
		ID            string `json:"id"`
		Request       string `json:"request_id"`
		Revision      int64  `json:"expected_revision"`
		Owner         string `json:"owner_id"`
		Session       string `json:"session_id"`
		Outcome       string `json:"outcome"`
		Exit          *int   `json:"exit_code"`
		Reason        string `json:"reason"`
		ProviderState string `json:"provider_state,omitempty"`
	}{m.RunID, reqID, run.Revision, m.OwnerID, m.SessionID, outcome, nil, reason, "interrupted"})
	if err != nil {
		return
	}
	_, _ = r.client.Workbench(storeCtx, "runs.finish", input)
}

// driveAdopted resumes driving an already-running managed job adopted from a
// live supervisor shim, replaying buffered events and checkpointing output to
// the store without restarting the provider or repeating StartTurn.
func (r *ManagedRunner) driveAdopted(job *managedJob, st ShimStatus) {
	defer close(job.done)
	defer job.notifyStream()
	defer r.budgetPool().DetachRun(job.budgetGroup, job.id)
	defer r.memguardUnregisterJob(job, job.provider.PID())
	defer job.cancel()
	defer func() {
		if job.detached.Load() {
			return
		}
		job.endContinuation()
		r.recordHistory(job)
	}()

	ctx, cancel := context.WithTimeout(job.ctx, managedTurnBudget)
	defer func() { cancel() }()

	status := "failed"
	thread := job.threadID
	if thread == "" {
		thread = st.Effective.Thread.ID
	}
	configured := job.configuration != ""
	var turn *string
	if job.turnID != "" {
		v := job.turnID
		turn = &v
	}
	// Restore any previously checkpointed output and protocol identity from the
	// store so post-restart checkpoints append to prior output rather than
	// overwriting it.
	if r.client != nil {
		if storedRun, rawRun, rerr := r.run(ctx, job.id); rerr == nil {
			if thread == "" && storedRun.Thread != "" {
				thread = storedRun.Thread
			}
			if turn == nil && storedRun.Turn != nil && *storedRun.Turn != "" {
				v := *storedRun.Turn
				turn = &v
			}
			if !configured && storedRun.Configuration != "" {
				job.configuration = storedRun.Configuration
				configured = true
			}
			var prev struct {
				Item struct {
					Output          string `json:"output"`
					OutputTruncated bool   `json:"output_truncated"`
				} `json:"item"`
			}
			if json.Unmarshal(rawRun, &prev) == nil && prev.Item.Output != "" {
				job.output.WriteString(prev.Item.Output)
				job.truncated = prev.Item.OutputTruncated
			}
		}
	}
	if !configured && st.Initialized {
		if encoded, merr := json.Marshal(struct {
			codingagent.Effective
			HarnessDigest string `json:"harness_digest,omitempty"`
		}{st.Effective, job.harnessDigest}); merr == nil {
			job.configuration = string(encoded)
			configured = true
		}
	}

	var err error
	lastCheckpoint := time.Time{}
	for err == nil {
		e, readErr := r.await(ctx, job)
		if readErr != nil {
			if job.detached.Load() {
				return
			}
			if ctx.Err() != nil {
				err = ctx.Err()
				break
			}
			if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
				if err = r.decisions(ctx, job); err != nil {
					break
				}
				if err = r.callbackExpiry(job); err != nil {
					break
				}
				continue
			}
			err = readErr
			break
		}
		changed := false
		if e.Text != "" {
			remaining := job.outputLimit() - job.output.Len()
			if remaining < 0 {
				remaining = 0
			}
			text := e.Text
			if len(text) > remaining {
				text = codingagent.CutNeutralised(text, remaining)
				job.truncated = true
			}
			if text != "" {
				job.output.WriteString(text)
				changed = true
			}
		}
		if noteTools(job, e.Tools) {
			changed = true
		}
		checkpointed := false
		if e.TurnID != "" && turn == nil {
			v := e.TurnID
			turn = &v
			job.mu.Lock()
			job.turnID = v
			job.mu.Unlock()
			if configured {
				err = r.protocol(ctx, job, "running", thread, turn)
				checkpointed = true
				lastCheckpoint = time.Now()
				r.saveJobManifest(job, false, "")
				if err != nil {
					break
				}
			}
		}
		if e.Request != nil {
			if turn == nil && e.Request.TurnID != "" {
				v := e.Request.TurnID
				turn = &v
				job.mu.Lock()
				job.turnID = v
				job.mu.Unlock()
				if configured {
					err = r.protocol(ctx, job, "running", thread, turn)
					checkpointed = true
					lastCheckpoint = time.Now()
					if err != nil {
						break
					}
				}
			}
			id, eid := generationID()
			if eid != nil {
				err = eid
				break
			}
			requestID, eid := generationID()
			if eid != nil {
				err = eid
				break
			}
			capture := store.DecisionRequest{ID: id, RequestID: requestID, RunID: job.id, OwnerID: job.owner, SessionID: job.session, ProviderThreadID: e.Request.ThreadID, ProviderTurnID: e.Request.TurnID, ProtocolRequestID: e.Request.ID, Kind: e.Request.Kind, Payload: e.Request.Payload, Deadline: e.Request.ExpiresAt.Unix()}
			_, err = r.client.CreateDecision(ctx, capture)
			if err != nil {
				break
			}
			job.mu.Lock()
			job.callbacks[e.Request.ID] = &managedCallback{request: *e.Request, captured: capture}
			job.mu.Unlock()
			if err = r.decisions(ctx, job); err != nil {
				break
			}
		}
		if e.Text != "" || len(e.Tools) > 0 || e.Request != nil || e.ResolvedID != "" || e.CancelledID != "" || e.Status != "" || e.TurnID != "" {
			se := ManagedStreamEvent{
				TurnID:           e.TurnID,
				Text:             e.Text,
				Status:           e.Status,
				ResolvedID:       e.ResolvedID,
				CancelledID:      e.CancelledID,
				Tools:            append([]codingagent.Tool(nil), e.Tools...),
				CostUSD:          e.CostUSD,
				TruncatedBySteps: e.TruncatedBySteps,
			}
			job.pushStreamEvent(se)
		}
		if e.ResolvedID != "" {
			if callback := job.callbacks[e.ResolvedID]; callback != nil {
				if err = r.resolve(ctx, job, callback, "resolved", "Provider confirmed callback resolution"); err != nil {
					break
				}
				job.mu.Lock()
				delete(job.callbacks, e.ResolvedID)
				job.mu.Unlock()
			}
		}
		if e.CancelledID != "" {
			if callback := job.callbacks[e.CancelledID]; callback != nil && !callback.delivered {
				if err = r.resolve(ctx, job, callback, "cancelled", withdrawnReason); err != nil {
					break
				}
				job.mu.Lock()
				delete(job.callbacks, e.CancelledID)
				job.mu.Unlock()
			}
		}
		if job.pending.Load() {
			if err = r.decisions(ctx, job); err != nil {
				break
			}
		}
		if e.Status != "" {
			status = e.Status
			break
		}
		if configured && turn != nil && changed && !checkpointed && time.Since(lastCheckpoint) >= outputCheckpoint {
			if err = r.protocol(ctx, job, "running", thread, turn); err != nil {
				break
			}
			lastCheckpoint = time.Now()
			r.saveJobManifest(job, false, "")
		}
	}
	if job.detached.Load() {
		return
	}
	if errors.Is(err, io.EOF) && status == "completed" {
		err = nil
	}
	exit, closeErr := job.provider.Close()
	err = errors.Join(err, closeErr)
	receiptCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if settleErr := r.settleCallbacks(receiptCtx, job, "The managed connection ended; callback delivery may be uncertain"); settleErr != nil {
		err = errors.Join(err, settleErr)
	}
	if err != nil {
		status = "failed"
		if errors.Is(err, context.Canceled) {
			status = "interrupted"
		}
	}
	finalState := status
	if configured {
		if protocolErr := r.protocol(receiptCtx, job, status, thread, turn); protocolErr != nil {
			err = errors.Join(err, protocolErr)
		}
		finalState = ""
	}
	outcome, code := runOutcome(exit, closeErr)
	job.mu.Lock()
	job.revisableHold = true
	job.mu.Unlock()
	_ = r.finish(job, outcome, code, err, finalState, unconfirmedSession(job.provider, exit))
}

// Detach closes the runner cleanly for a planned daemon upgrade (SIGTERM/SIGINT
// in socket mode): shim-backed managed jobs are detached without terminating
// their supervisor shims or provider process groups, while non-shim jobs are
// closed normally.
func (r *ManagedRunner) Detach() error {
	r.mu.Lock()
	r.closed = true
	mg := r.memguard
	refresher := r.forgeRefresher
	r.forgeRefresher = nil
	if r.reapStop != nil {
		r.stopOnce.Do(func() { close(r.reapStop) })
	}
	var detachJobs []*managedJob
	var detachSessions []detachableSession
	var closeJobs []*managedJob
	for _, j := range r.jobs {
		j.mu.Lock()
		d, isShim := unwrapDetachable(j.provider)
		j.mu.Unlock()
		if isShim {
			j.detached.Store(true)
			detachJobs = append(detachJobs, j)
			detachSessions = append(detachSessions, d)
		} else {
			j.cancel()
			closeJobs = append(closeJobs, j)
		}
	}
	r.mu.Unlock()
	for i, j := range detachJobs {
		r.saveJobManifest(j, false, "")
		_ = detachSessions[i].Detach()
		j.cancel()
	}
	refresher.Stop()
	maviEntries := r.closeMaviSessions()
	if mg != nil {
		_ = mg.Close()
	}
	deadline := time.NewTimer(managedCloseWait())
	defer deadline.Stop()
	for _, j := range detachJobs {
		select {
		case <-j.done:
		case <-deadline.C:
			return fmt.Errorf("managed detach timed out for run %s", j.id)
		}
	}
	for _, j := range closeJobs {
		select {
		case <-j.done:
		case <-deadline.C:
			return fmt.Errorf("managed shutdown remains unresolved for run %s", j.id)
		}
	}
	for _, entry := range maviEntries {
		select {
		case <-entry.done:
		case <-deadline.C:
			return fmt.Errorf("managed shutdown remains unresolved for mavi session %s", entry.id)
		}
	}
	return nil
}

// launchShimSession spawns a per-run supervisor shim for job and returns the
// connected ShimClient plus its ShimReady metadata.
func (r *ManagedRunner) launchShimSession(ctx context.Context, job *managedJob, options codingagent.Options) (*ShimClient, ShimReady, error) {
	r.mu.Lock()
	shimDir := r.shimDir
	selfProgram := r.shimProgram
	launcher := r.shimLauncher
	r.mu.Unlock()
	if launcher == nil {
		launcher = StartShimProcess
	}
	sockPath, err := shimSocketPath(shimDir, job.id)
	if err != nil {
		return nil, ShimReady{}, err
	}
	options.BindParentDeath = true
	cfg := ShimLaunchConfig{
		RunID:      job.id,
		OwnerID:    job.owner,
		SessionID:  job.session,
		SocketPath: sockPath,
		Options:    options,
	}
	client, ready, err := launcher(ctx, selfProgram, cfg)
	if err != nil {
		return nil, ShimReady{}, err
	}
	if ready.ProviderStart == "" && ready.ProviderPID > 0 {
		if st, serr := codingagent.ProcessStart(ready.ProviderPID); serr == nil {
			ready.ProviderStart = strconv.FormatInt(st, 10)
		}
	}
	return client, ready, nil
}
