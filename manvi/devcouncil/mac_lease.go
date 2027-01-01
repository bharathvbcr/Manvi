package devcouncil

import (
	"bufio"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry/cmdclassify"
	"github.com/bharathvbcr/Manvi/hosttelemetry/workloadid"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/unixpeer"
)

const (
	macLeaseProtocolVersion      = 1
	maxMacLeaseReplyBytes        = 64 * 1024
	maxMacLeaseAcquireWait       = 10 * time.Minute
	defaultMacLeaseTTL           = 60 * time.Second
	defaultMacLeaseRenewInterval = 20 * time.Second
)

var (
	macLeaseTTL           = defaultMacLeaseTTL
	macLeaseRenewInterval = defaultMacLeaseRenewInterval
)

// macLeaseRetryableError marks a lease broker failure (refusal, timeout,
// malformed reply, version mismatch, or untrusted socket) as retryable so
// callers do not execute the command without a lease.
type macLeaseRetryableError struct {
	err error
}

func (e *macLeaseRetryableError) Error() string {
	return fmt.Sprintf("retryable: %v", e.err)
}

func (e *macLeaseRetryableError) Unwrap() error {
	return e.err
}

func (e *macLeaseRetryableError) Retryable() bool {
	return true
}

// macLeaseLostError is the cancellation cause of a lease context whose lease is
// gone: the broker refused a renewal (code 2 or 75), or renewals failed for
// longer than the lease's TTL.
type macLeaseLostError struct {
	reason string
}

func (e *macLeaseLostError) Error() string { return e.reason }

// macLeaseRequest matches forge-sched/internal/lease.Request (protocol v1)
// for the acquire and release operations Manvi speaks over Unix sockets.
type macLeaseRequest struct {
	V          int    `json:"v,omitempty"`
	Op         string `json:"op"`
	Class      string `json:"class,omitempty"`
	Priority   string `json:"priority,omitempty"`
	Holder     string `json:"holder,omitempty"`
	PID        int    `json:"pid,omitempty"`
	Wait       bool   `json:"wait,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
	TTLSec     int    `json:"ttl_sec,omitempty"`
	ID         string `json:"id,omitempty"`
	Repo       string `json:"repo,omitempty"`
	SHA        string `json:"sha,omitempty"`
	Subdir     string `json:"subdir,omitempty"`
	DedupeKey  string `json:"dedupe_key,omitempty"`
}

// macLeaseGrant is the subset of forge-sched/internal/lease.LeaseInfo Manvi
// needs to track and release a granted build slot.
type macLeaseGrant struct {
	ID     string `json:"id"`
	Class  string `json:"class,omitempty"`
	Slot   string `json:"slot,omitempty"`
	Holder string `json:"holder,omitempty"`
	PID    int    `json:"pid,omitempty"`
}

// macLeaseResponse is the subset of forge-sched/internal/lease.Response Manvi
// decodes for acquire and release replies.
type macLeaseResponse struct {
	V        int            `json:"v"`
	OK       bool           `json:"ok"`
	Error    string         `json:"error,omitempty"`
	Code     int            `json:"code,omitempty"`
	Lease    *macLeaseGrant `json:"lease,omitempty"`
	Released bool           `json:"released,omitempty"`
}

type macLeaseClient struct {
	socket  string
	peerUID func(*net.UnixConn) (uint32, error)
}

func (c macLeaseClient) do(ctx context.Context, req macLeaseRequest) (macLeaseResponse, error) {
	if c.socket == "" {
		return macLeaseResponse{}, errors.New("lease broker socket is empty")
	}
	var d net.Dialer
	d.Timeout = 5 * time.Second
	conn, err := d.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return macLeaseResponse{}, err
	}
	defer func() { _ = conn.Close() }()

	if err := unixpeer.VerifyPeerUID(conn, c.peerUID); err != nil {
		return macLeaseResponse{}, fmt.Errorf("untrusted lease broker peer (%s): %w", c.socket, err)
	}

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	req.V = macLeaseProtocolVersion
	b, err := json.Marshal(req)
	if err != nil {
		return macLeaseResponse{}, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		if ctx.Err() != nil {
			return macLeaseResponse{}, ctx.Err()
		}
		if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
			if _, hasDL := ctx.Deadline(); hasDL {
				return macLeaseResponse{}, context.DeadlineExceeded
			}
		}
		return macLeaseResponse{}, err
	}

	limited := io.LimitReader(conn, maxMacLeaseReplyBytes+1)
	line, err := bufio.NewReaderSize(limited, 4096).ReadBytes('\n')
	if len(line) > maxMacLeaseReplyBytes {
		return macLeaseResponse{}, fmt.Errorf("lease broker reply exceeded %d byte limit", maxMacLeaseReplyBytes)
	}
	if err != nil {
		if ctx.Err() != nil {
			return macLeaseResponse{}, ctx.Err()
		}
		if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
			if _, hasDL := ctx.Deadline(); hasDL {
				return macLeaseResponse{}, context.DeadlineExceeded
			}
		}
		return macLeaseResponse{}, fmt.Errorf("read lease broker response: %w", err)
	}
	var resp macLeaseResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return macLeaseResponse{}, fmt.Errorf("decode lease broker response: %w", err)
	}
	if resp.V != macLeaseProtocolVersion {
		return macLeaseResponse{}, fmt.Errorf("lease broker protocol version mismatch: got %d, want %d", resp.V, macLeaseProtocolVersion)
	}
	return resp, nil
}

// macLeaseBrokerEnvSock returns the configured Mac host lease broker socket
// from the environment, or "" when unset.
func macLeaseBrokerEnvSock() string {
	for _, key := range []string{"MANVI_LEASE_SOCK", "FORGE_MAC_LEASE_SOCK"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

func macLeaseBrokerEnvActive() bool {
	return macLeaseBrokerEnvSock() != ""
}

func (r *Registry) macLeaseBrokerSock() string {
	if r != nil && strings.TrimSpace(r.deps.LeaseBrokerSock) != "" {
		return strings.TrimSpace(r.deps.LeaseBrokerSock)
	}
	return macLeaseBrokerEnvSock()
}

func (r *Registry) macLeaseBrokerActive() bool {
	return r.macLeaseBrokerSock() != ""
}

// validateMacLeaseSockPath verifies that sock is an absolute path outside root
// (including after symlink resolution of sock or its parent directory).
func validateMacLeaseSockPath(sock, root string) error {
	if !filepath.IsAbs(sock) {
		return fmt.Errorf("lease broker socket %q must be an absolute path", sock)
	}
	if root != "" {
		if pathWithin(root, sock) || pathWithin(root, filepath.Dir(sock)) {
			return fmt.Errorf("lease broker socket %q must be outside repository root %q", sock, root)
		}
	}
	return nil
}

// macLeaseClass selects "heavy" for full builds/tests and "light" for narrow or
// quick commands by delegating to the shared hosttelemetry classifier.
func macLeaseClass(command string) string {
	return string(cmdclassify.MacLeaseClass(command, nil))
}

func macLeasePriority(defaultPriority string) string {
	switch p := strings.ToLower(strings.TrimSpace(os.Getenv("MANVI_LEASE_PRIORITY"))); p {
	case "land", "gate", "adhoc":
		return p
	}
	if defaultPriority != "" {
		return defaultPriority
	}
	return "gate"
}

// macLeaseHandle is an acquired Mac host build lease, or none at all when
// acquired is false. ctx is cancelled when the lease is lost, so a command run
// under it does not go on without one. release stops the renewals and gives the
// slot back; it may be called more than once.
type macLeaseHandle struct {
	ctx          context.Context
	release      func()
	acquired     bool
	degradedNote string
}

// lossErr says why the lease was lost, or nil while it is held and when it was
// released in the ordinary way.
func (h macLeaseHandle) lossErr() error {
	if lost, ok := errors.AsType[*macLeaseLostError](context.Cause(h.ctx)); ok {
		return lost
	}
	return nil
}

// endedCommand splits a lost lease into the two outcomes a caller reports.
// cancelled is set when the loss cut the command short. A command that ended by
// itself keeps its own result: warning then says its lease was lost before the
// end. Both are empty when the lease was held throughout.
func (h macLeaseHandle) endedCommand(exitCode int, runErr error) (warning string, cancelled error) {
	lost := h.lossErr()
	switch {
	case lost == nil:
		return "", nil
	case errors.Is(runErr, context.Canceled) || exitCode < 0:
		return "", lost
	}
	return fmt.Sprintf("mac lease lost as the command ended, so its last part ran without one: %v", lost), nil
}

// identityGit is the git the workload identity is read with. It runs before
// every leased command and outside containment, so it is this package's own git
// (gitSpec): found outside the repository, with git's allowlisted environment.
// The lease shims are taken off PATH too, since a shim's git would wait for the
// slot this lookup is part of asking for.
func identityGit(ctx context.Context, dir string, args ...string) (string, error) {
	path := stripLeaseShimDirsFromPATH(os.Getenv("PATH"), os.Getenv("WAYLODE_LEASE_BIN"), os.Getenv("GITPULSE_LEASE_BIN"))
	spec := gitSpec(dir, "", args)
	spec.searchPath = &path
	spec.env = childenv.Git("GIT_OPTIONAL_LOCKS=0") // status must not rewrite the index
	spec.stdoutLimit = maxGitCaptureBytes
	res := runProc(ctx, spec)
	switch {
	case res.timedOut:
		return "", context.DeadlineExceeded
	case res.err != nil:
		return "", res.err
	case res.stdoutNote != "":
		return "", errors.New(res.stdoutNote)
	}
	return strings.TrimSpace(string(res.stdout)), nil
}

// acquireMacLease acquires a PID-bound Mac host build slot from the broker
// outside containedShellArgv. It is a no-op when no broker socket is
// configured.
//
// Fail-open happens ONLY when the broker is absent (ENOENT or ECONNREFUSED),
// returning acquired=false with a Degraded note so the caller falls back to the
// legacy WAYLODE_LEASE_BIN/GITPULSE_LEASE_BIN shim. Refusals, timeouts,
// malformed replies, version mismatches, or untrusted socket paths/owners/peers
// return a retryable error and do not run the command.
func (r *Registry) acquireMacLease(ctx context.Context, command, defaultPriority, holder string) (macLeaseHandle, error) {
	noop := macLeaseHandle{
		ctx:     ctx,
		release: func() {},
	}
	sock := r.macLeaseBrokerSock()
	if sock == "" {
		return noop, nil
	}

	root := ""
	if r != nil {
		root = r.deps.Root
	}
	if err := validateMacLeaseSockPath(sock, root); err != nil {
		return noop, &macLeaseRetryableError{err: err}
	}

	info, statErr := os.Stat(sock)
	if statErr != nil {
		if isMacLeaseBrokerAbsent(statErr) {
			noop.degradedNote = fmt.Sprintf("mac lease broker absent (%s): %v; falling back to legacy lease shim", sock, statErr)
			return noop, nil
		}
		return noop, &macLeaseRetryableError{err: fmt.Errorf("stat lease broker socket %s: %w", sock, statErr)}
	}
	if ownerErr := unixpeer.VerifySocketOwner(info); ownerErr != nil {
		return noop, &macLeaseRetryableError{err: fmt.Errorf("untrusted lease broker socket %s: %w", sock, ownerErr)}
	}

	// Give acquire its own capped 10-minute wait independent of the command
	// execution timeout while still honoring earlier caller cancellation.
	acqCtx, acqCancel := context.WithTimeout(ctx, maxMacLeaseAcquireWait)
	defer acqCancel()

	timeoutSec := int(maxMacLeaseAcquireWait.Seconds())
	if dl, ok := acqCtx.Deadline(); ok {
		rem := int(time.Until(dl).Seconds())
		if rem < 1 {
			rem = 1
		}
		if rem < timeoutSec {
			timeoutSec = rem
		}
	}
	ttl := macLeaseTTL
	renewInterval := macLeaseRenewInterval
	ttlSec := 0
	if ttl > 0 {
		ttlSec = int(ttl / time.Second)
		if ttlSec < 1 {
			ttlSec = 1
		}
	}
	var wid workloadid.Identity
	if root != "" {
		inspectCtx, inspectCancel := context.WithTimeout(acqCtx, 2*time.Second)
		wid = workloadid.InspectLocalShellWith(inspectCtx, root, command, identityGit)
		inspectCancel()
	}
	req := macLeaseRequest{
		Op:         "acquire",
		Class:      macLeaseClass(command),
		Priority:   macLeasePriority(defaultPriority),
		Holder:     holder,
		PID:        os.Getpid(),
		Wait:       true,
		TimeoutSec: timeoutSec,
		TTLSec:     ttlSec,
		Repo:       wid.Repo,
		SHA:        wid.SHA,
		Subdir:     wid.Subdir,
		DedupeKey:  wid.DedupeKey,
	}
	resp, callErr := macLeaseClient{socket: sock}.do(acqCtx, req)
	for range 2 {
		if callErr != nil || resp.OK || resp.Code != 2 {
			break
		}
		if !stripUnknownMacLeaseFields(&req, resp.Error) {
			break
		}
		if req.TTLSec == 0 {
			ttlSec = 0
		}
		resp, callErr = macLeaseClient{socket: sock}.do(acqCtx, req)
	}
	if callErr != nil {
		if isMacLeaseBrokerAbsent(callErr) {
			noop.degradedNote = fmt.Sprintf("mac lease broker absent (%s): %v; falling back to legacy lease shim", sock, callErr)
			return noop, nil
		}
		return noop, &macLeaseRetryableError{err: callErr}
	}
	if !resp.OK || resp.Lease == nil || strings.TrimSpace(resp.Lease.ID) == "" {
		msg := strings.TrimSpace(resp.Error)
		if msg == "" {
			msg = "missing lease grant"
		}
		return noop, &macLeaseRetryableError{
			err: fmt.Errorf("mac lease broker refused acquire (%s): %s (code %d)", sock, msg, resp.Code),
		}
	}

	leaseID := resp.Lease.ID
	leaseCtx, cancelLease := context.WithCancelCause(ctx)
	lost := func(format string, args ...any) {
		cancelLease(&macLeaseLostError{reason: fmt.Sprintf("Mac build lease %s %s", leaseID, fmt.Sprintf(format, args...))})
	}
	var (
		stopRenew context.CancelFunc
		renewDone chan struct{}
	)
	if ttlSec > 0 && renewInterval > 0 {
		var renewCtx context.Context
		renewCtx, stopRenew = context.WithCancel(context.WithoutCancel(ctx))
		renewDone = make(chan struct{})
		grantedTTL := time.Duration(ttlSec) * time.Second
		lastRenewed := time.Now()
		go func() {
			defer close(renewDone)
			ticker := time.NewTicker(renewInterval)
			defer ticker.Stop()
			for {
				select {
				case <-renewCtx.Done():
					return
				case <-ticker.C:
					// The broker's TTL runs from when it handled the request,
					// which is never earlier than this.
					sentAt := time.Now()
					callCtx, callCancel := context.WithTimeout(renewCtx, 5*time.Second)
					rResp, rErr := macLeaseClient{socket: sock}.do(callCtx, macLeaseRequest{
						Op:     "renew",
						ID:     leaseID,
						TTLSec: ttlSec,
					})
					callCancel()
					if renewCtx.Err() != nil {
						return
					}
					if rErr == nil && rResp.OK {
						lastRenewed = sentAt
						continue
					}
					var detail string
					if rErr != nil {
						detail = rErr.Error()
					} else {
						detail = fmt.Sprintf("%s (code %d)", cmpOr(strings.TrimSpace(rResp.Error), "lease renewal refused"), rResp.Code)
						if rResp.Code == 2 || rResp.Code == 75 {
							lost("renewal rejected (%s): %s", sock, detail)
							return
						}
					}
					if time.Since(lastRenewed) >= grantedTTL {
						lost("renewal failed past TTL (%s): %s", grantedTTL, detail)
						return
					}
				}
			}
		}()
	}

	var once sync.Once
	releaseFn := func() {
		once.Do(func() {
			if stopRenew != nil {
				stopRenew()
				<-renewDone
			}
			cancelLease(nil)
			relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_, _ = macLeaseClient{socket: sock}.do(relCtx, macLeaseRequest{
				Op: "release",
				ID: leaseID,
			})
		})
	}
	return macLeaseHandle{
		ctx:      leaseCtx,
		release:  releaseFn,
		acquired: true,
	}, nil
}

// stripUnknownMacLeaseFields clears optional extension fields rejected by older
// forge-sched brokers that decode requests with json.RejectUnknownMembers(true).
// It reports whether at least one field was cleared so the caller can retry.
func stripUnknownMacLeaseFields(req *macLeaseRequest, errMsg string) bool {
	hasIdentity := req.Repo != "" || req.SHA != "" || req.Subdir != "" || req.DedupeKey != ""
	hasTTL := req.TTLSec > 0
	if !hasIdentity && !hasTTL {
		return false
	}

	changed := false
	if hasTTL && strings.Contains(errMsg, `"ttl_sec"`) {
		req.TTLSec = 0
		changed = true
	}
	if hasIdentity && (strings.Contains(errMsg, `"repo"`) ||
		strings.Contains(errMsg, `"sha"`) ||
		strings.Contains(errMsg, `"subdir"`) ||
		strings.Contains(errMsg, `"dedupe_key"`)) {
		req.Repo = ""
		req.SHA = ""
		req.Subdir = ""
		req.DedupeKey = ""
		changed = true
	}
	if !changed && (strings.Contains(errMsg, "unknown member") || strings.Contains(errMsg, "unknown field")) {
		if hasIdentity {
			req.Repo = ""
			req.SHA = ""
			req.Subdir = ""
			req.DedupeKey = ""
			changed = true
		}
		if hasTTL {
			req.TTLSec = 0
			changed = true
		}
	}
	return changed
}

// stripLeaseShimDirsFromPATH removes Waylode/GitPulse lease-shim directories
// from a PATH string when a host lease was acquired.
func stripLeaseShimDirsFromPATH(pathVal string, shimDirs ...string) string {
	var exclude []string
	for _, raw := range shimDirs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		clean := filepath.Clean(raw)
		exclude = append(exclude, clean)
		if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != clean {
			exclude = append(exclude, filepath.Clean(resolved))
		}
	}
	if len(exclude) == 0 || pathVal == "" {
		return pathVal
	}
	matches := func(entry string) bool {
		if entry == "" {
			return false
		}
		clean := filepath.Clean(entry)
		for _, ex := range exclude {
			if clean == ex {
				return true
			}
		}
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			resolved = filepath.Clean(resolved)
			for _, ex := range exclude {
				if resolved == ex {
					return true
				}
			}
		}
		return false
	}
	var kept []string
	for _, entry := range filepath.SplitList(pathVal) {
		if matches(entry) {
			continue
		}
		kept = append(kept, entry)
	}
	return strings.Join(kept, string(os.PathListSeparator))
}
