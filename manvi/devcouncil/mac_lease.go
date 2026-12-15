package devcouncil

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const macLeaseProtocolVersion = 1

// macLeaseRequest matches forge-sched/internal/lease.Request (protocol v1)
// so Manvi speaks directly to the Mac host lease broker over Unix sockets
// without adding an external module dependency.
type macLeaseRequest struct {
	V          int    `json:"v,omitempty"`
	Op         string `json:"op"`
	Class      string `json:"class,omitempty"`
	Priority   string `json:"priority,omitempty"`
	Holder     string `json:"holder,omitempty"`
	PID        int    `json:"pid,omitempty"`
	Wait       bool   `json:"wait,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
	ID         string `json:"id,omitempty"`
}

// macLeaseInfo matches forge-sched/internal/lease.LeaseInfo.
type macLeaseInfo struct {
	ID         string            `json:"id"`
	Class      string            `json:"class"`
	Slot       string            `json:"slot"`
	Holder     string            `json:"holder"`
	PID        int               `json:"pid"`
	UID        uint32            `json:"uid"`
	Cgroup     string            `json:"cgroup,omitempty"`
	Unit       string            `json:"unit,omitempty"`
	Tier       string            `json:"tier,omitempty"`
	Sizing     map[string]string `json:"sizing,omitempty"`
	AcquiredAt time.Time         `json:"acquired_at"`
	For        string            `json:"for,omitempty"`
}

// macLeaseWaiterInfo matches forge-sched/internal/lease.WaiterInfo.
type macLeaseWaiterInfo struct {
	ID       string `json:"id"`
	Class    string `json:"class"`
	Priority string `json:"priority"`
	Holder   string `json:"holder"`
	PID      int    `json:"pid"`
	Waiting  string `json:"waiting"`
}

// macLeaseOffloadInfo matches forge-sched/internal/lease.OffloadInfo.
type macLeaseOffloadInfo struct {
	ID        string    `json:"id,omitempty"`
	Repo      string    `json:"repo,omitempty"`
	Class     string    `json:"class,omitempty"`
	Priority  string    `json:"priority,omitempty"`
	Holder    string    `json:"holder,omitempty"`
	Route     string    `json:"route"`
	Reason    string    `json:"reason,omitempty"`
	JobID     string    `json:"job_id,omitempty"`
	DecidedAt time.Time `json:"decided_at"`
}

// macLeaseResponse matches forge-sched/internal/lease.Response.
type macLeaseResponse struct {
	V           int                   `json:"v"`
	OK          bool                  `json:"ok"`
	Error       string                `json:"error,omitempty"`
	Code        int                   `json:"code,omitempty"`
	Lease       *macLeaseInfo         `json:"lease,omitempty"`
	Released    bool                  `json:"released,omitempty"`
	Tier        string                `json:"tier,omitempty"`
	RawTier     string                `json:"raw_tier,omitempty"`
	Reasons     []string              `json:"reasons,omitempty"`
	Slots       map[string]int        `json:"slots_in_force,omitempty"`
	Leases      []macLeaseInfo        `json:"leases,omitempty"`
	Waiting     []macLeaseWaiterInfo  `json:"waiting,omitempty"`
	Offloads    []macLeaseOffloadInfo `json:"offloads,omitempty"`
	RunningJobs int                   `json:"running_jobs,omitempty"`
}

type macLeaseClient struct {
	socket string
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
		return macLeaseResponse{}, err
	}

	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		if ctx.Err() != nil {
			return macLeaseResponse{}, ctx.Err()
		}
		return macLeaseResponse{}, fmt.Errorf("read lease broker response: %w", err)
	}
	var resp macLeaseResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return macLeaseResponse{}, fmt.Errorf("decode lease broker response: %w", err)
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

var (
	reGoTest      = regexp.MustCompile(`\bgo\s+test\b`)
	reCargoClippy = regexp.MustCompile(`\bcargo\s+clippy\b`)
)

// macLeaseClass selects "heavy" for full builds/tests and "light" for narrow or
// quick commands.
func macLeaseClass(command string) string {
	if looksOffloadableCommand(command) {
		if reCargoClippy.MatchString(command) {
			return "light"
		}
		if reGoTest.MatchString(command) && !strings.Contains(command, "-race") && !strings.Contains(command, "./...") {
			return "light"
		}
		return "heavy"
	}
	return "light"
}

func macLeasePriority(defaultPriority string) string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MANVI_LEASE_PRIORITY"))) {
	case "land", "gate", "adhoc":
		return strings.ToLower(strings.TrimSpace(os.Getenv("MANVI_LEASE_PRIORITY")))
	}
	if defaultPriority != "" {
		return defaultPriority
	}
	return "gate"
}

// acquireMacLease acquires a PID-bound Mac host build slot from the broker
// outside containedShellArgv. It is a no-op when the host broker is not
// configured. If the broker daemon is not running, it fails open cleanly with a
// status note rather than deadlocking the developer workflow.
func (r *Registry) acquireMacLease(ctx context.Context, command, defaultPriority, holder string) (release func(), degradedNote string, err error) {
	noop := func() {}
	sock := r.macLeaseBrokerSock()
	if sock == "" {
		return noop, "", nil
	}

	timeoutSec := 0
	if dl, ok := ctx.Deadline(); ok {
		if rem := int(time.Until(dl).Seconds()); rem > 0 {
			timeoutSec = rem
		}
	}
	req := macLeaseRequest{
		Op:         "acquire",
		Class:      macLeaseClass(command),
		Priority:   macLeasePriority(defaultPriority),
		Holder:     holder,
		PID:        os.Getpid(),
		Wait:       true,
		TimeoutSec: timeoutSec,
	}
	resp, callErr := macLeaseClient{socket: sock}.do(ctx, req)
	if callErr != nil {
		if ctx.Err() != nil {
			return noop, "", ctx.Err()
		}
		return noop, fmt.Sprintf("mac lease broker unreachable (%s): %v; running without host lease", sock, callErr), nil
	}
	if !resp.OK || resp.Lease == nil {
		return noop, fmt.Sprintf("mac lease broker refused acquire (%s): %s; running without host lease", sock, resp.Error), nil
	}

	leaseID := resp.Lease.ID
	var once sync.Once
	return func() {
		once.Do(func() {
			relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = macLeaseClient{socket: sock}.do(relCtx, macLeaseRequest{
				Op: "release",
				ID: leaseID,
			})
		})
	}, "", nil
}

// stripLeaseShimDirsFromPATH removes Waylode/GitPulse lease-shim directories
// from a PATH string when the host lease broker is active.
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
