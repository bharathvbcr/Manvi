//go:build darwin || linux || freebsd || netbsd || openbsd

package credentials

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Environment variables naming the per-VM ephemeral credential broker endpoint.
//
// Host launchers should pass a pre-connected, authenticated Unix socketpair
// descriptor via BrokerFDEnv (MANVI_CRED_BROKER_FD). The filesystem socket path
// (BrokerSocketEnv / WaylodeBrokerSocketEnv) and role token
// (BrokerTokenEnv / WaylodeBrokerTokenEnv) variables are deprecated because
// same-UID child processes can dial a discovered filesystem socket path.
// All six variables are unset at startup by NewBrokerClientFromEnv and stripped
// by manvi/childenv and manvi/sandbox.
const (
	BrokerSocketEnv        = "MANVI_CRED_BROKER_SOCKET" //nolint:gosec // G101: deprecated socket path env var name, not a secret
	BrokerFDEnv            = "MANVI_CRED_BROKER_FD"     //nolint:gosec // G101: inherited socketpair fd env var name, not a secret
	BrokerTokenEnv         = "MANVI_CRED_BROKER_TOKEN"  //nolint:gosec // G101: deprecated role token env var name, not a secret
	WaylodeBrokerSocketEnv = "WAYLODE_CRED_BROKER_SOCKET"
	WaylodeBrokerFDEnv     = "WAYLODE_CRED_BROKER_FD"
	WaylodeBrokerTokenEnv  = "WAYLODE_CRED_BROKER_TOKEN"

	// BrokerFDOnlyEnv (and its Waylode alias) enables strict descriptor-only
	// mode when set to a truthy value (1/true/yes/on), refusing deprecated
	// filesystem socket-path handoff and requiring an inherited socketpair FD.
	BrokerFDOnlyEnv        = "MANVI_CRED_BROKER_FD_ONLY"
	WaylodeBrokerFDOnlyEnv = "WAYLODE_CRED_BROKER_FD_ONLY"
)

var brokerEnvVars = []string{
	BrokerSocketEnv,
	BrokerFDEnv,
	BrokerTokenEnv,
	WaylodeBrokerSocketEnv,
	WaylodeBrokerFDEnv,
	WaylodeBrokerTokenEnv,
}

var brokerFDOnly atomic.Bool

// SetBrokerFDOnly enables or disables strict descriptor-only credential broker
// mode. When enabled, NewBrokerClientFromEnv rejects filesystem socket-path
// handoff (MANVI_CRED_BROKER_SOCKET / WAYLODE_CRED_BROKER_SOCKET) and requires
// an inherited socketpair descriptor via MANVI_CRED_BROKER_FD.
func SetBrokerFDOnly(strict bool) {
	brokerFDOnly.Store(strict)
}

// BrokerFDOnlyEnabled reports whether strict descriptor-only broker mode is
// enabled programmatically via SetBrokerFDOnly.
func BrokerFDOnlyEnabled() bool {
	return brokerFDOnly.Load()
}

// MaxBrokerFrameBytes bounds every length-prefixed JSON frame exchanged with
// the ephemeral credential broker (64 KiB).
const MaxBrokerFrameBytes = 64 * 1024

const brokerIOTimeout = 250 * time.Millisecond

type brokerRequest struct {
	Op        string `json:"op"`
	Scope     string `json:"scope,omitempty"`
	Key       string `json:"key,omitempty"`
	RoleToken string `json:"role_token,omitempty"`
}

type brokerResponse struct {
	OK      bool              `json:"ok"`
	Version uint32            `json:"version,omitempty"`
	Value   string            `json:"value,omitempty"`
	Values  map[string]string `json:"values,omitempty"`
	Present *bool             `json:"present,omitempty"`
	Code    string            `json:"code,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// BrokerClient fetches provider credentials from the per-VM ephemeral
// in-memory credential broker over an inherited pre-connected O_CLOEXEC
// Unix socketpair FD (preferred) or a deprecated 0600 Unix domain socket path.
// It implements Fallback so any Resolver can consume broker-held credentials
// without touching disk or environment variables.
//
// Host launchers should authenticate the socketpair peer out-of-band before
// exec and pass the client end via MANVI_CRED_BROKER_FD rather than exposing a
// filesystem socket path (MANVI_CRED_BROKER_SOCKET) and role token
// (MANVI_CRED_BROKER_TOKEN).
type BrokerClient struct {
	socketPath string
	roleToken  string

	fdMu   sync.Mutex
	fdConn net.Conn
}

// NewBrokerClientForSocket creates a broker client targeting a 0600 Unix
// domain socket path inside a 0700 runtime directory.
//
// Deprecated: Filesystem Unix sockets remain dialable by same-UID child
// processes if the path is discovered. Prefer NewBrokerClientForFD with an
// authenticated, pre-connected Unix socketpair descriptor.
func NewBrokerClientForSocket(socketPath, roleToken string) *BrokerClient {
	return &BrokerClient{
		socketPath: strings.TrimSpace(socketPath),
		roleToken:  strings.TrimSpace(roleToken),
	}
}

// NewBrokerClientForFD wraps a pre-connected inherited Unix socketpair FD (>= 3).
// It immediately sets FD_CLOEXEC on the inherited descriptor before calling
// net.FileConn, verifies that the duplicated connection carries FD_CLOEXEC so
// no child process can inherit the socketpair, and closes the raw descriptor
// on both success and every error path.
func NewBrokerClientForFD(fd int, roleToken string) (*BrokerClient, error) {
	if fd < 3 {
		return nil, fmt.Errorf("credential broker: inherited descriptor must be >= 3")
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("credential broker: inherited descriptor is not open: %w", err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, flags|unix.FD_CLOEXEC); err != nil {
			_ = unix.Close(fd)
			return nil, fmt.Errorf("credential broker: set FD_CLOEXEC on inherited descriptor: %w", err)
		}
	}
	f := os.NewFile(uintptr(fd), "cred-broker-fd")
	if f == nil {
		_ = unix.Close(fd)
		return nil, errors.New("credential broker: inherited descriptor is not open")
	}
	conn, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("credential broker: inherited descriptor is not a connected socket: %w", err)
	}
	if err := ensureConnCloseOnExec(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &BrokerClient{
		roleToken: strings.TrimSpace(roleToken),
		fdConn:    conn,
	}, nil
}

func ensureConnCloseOnExec(conn net.Conn) error {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return errors.New("credential broker: connection does not expose raw descriptor for FD_CLOEXEC verification")
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return fmt.Errorf("credential broker: access raw socket descriptor: %w", err)
	}
	var ctrlErr error
	if err := raw.Control(func(fd uintptr) {
		flags, err := unix.FcntlInt(fd, unix.F_GETFD, 0)
		if err != nil {
			ctrlErr = fmt.Errorf("credential broker: inspect FD_CLOEXEC on socket: %w", err)
			return
		}
		if flags&unix.FD_CLOEXEC == 0 {
			if _, err := unix.FcntlInt(fd, unix.F_SETFD, flags|unix.FD_CLOEXEC); err != nil {
				ctrlErr = fmt.Errorf("credential broker: enforce FD_CLOEXEC on socket: %w", err)
				return
			}
			flags, err = unix.FcntlInt(fd, unix.F_GETFD, 0)
			if err != nil || flags&unix.FD_CLOEXEC == 0 {
				ctrlErr = errors.New("credential broker: duplicated socket failed FD_CLOEXEC verification")
				return
			}
		}
	}); err != nil {
		return fmt.Errorf("credential broker: control raw socket descriptor: %w", err)
	}
	return ctrlErr
}

// Close releases any inherited socketpair connection held by the client.
func (c *BrokerClient) Close() error {
	c.fdMu.Lock()
	defer c.fdMu.Unlock()
	if c.fdConn != nil {
		err := c.fdConn.Close()
		c.fdConn = nil
		return err
	}
	return nil
}

// NewBrokerClientFromEnv constructs a BrokerClient when MANVI_CRED_BROKER_* or
// WAYLODE_CRED_BROKER_* environment variables are configured.
//
// It always unsets all six MANVI_CRED_BROKER_* and WAYLODE_CRED_BROKER_*
// variables from the process environment so child processes cannot inherit
// them, regardless of whether construction succeeds or fails.
//
// Inherited socketpair descriptors (MANVI_CRED_BROKER_FD /
// WAYLODE_CRED_BROKER_FD) take precedence over deprecated filesystem socket
// paths (MANVI_CRED_BROKER_SOCKET / WAYLODE_CRED_BROKER_SOCKET). When strict
// descriptor-only mode is enabled (MANVI_CRED_BROKER_FD_ONLY=1 or
// SetBrokerFDOnly(true)), filesystem socket-path handoff is rejected;
// otherwise, socket-path mode remains supported with a deprecation warning on
// stderr for backward compatibility during migration.
func NewBrokerClientFromEnv() (*BrokerClient, bool, error) {
	return newBrokerClientFromEnv(os.Stderr)
}

func newBrokerClientFromEnv(warn io.Writer) (*BrokerClient, bool, error) {
	token := firstNonEmptyEnv(BrokerTokenEnv, WaylodeBrokerTokenEnv)
	fdRaw := firstNonEmptyEnv(BrokerFDEnv, WaylodeBrokerFDEnv)
	sock := firstNonEmptyEnv(BrokerSocketEnv, WaylodeBrokerSocketEnv)
	strictFDOnly := brokerFDOnly.Load() || parseEnvOptIn(firstNonEmptyEnv(BrokerFDOnlyEnv, WaylodeBrokerFDOnlyEnv))

	if err := unsetBrokerEnv(); err != nil {
		return nil, fdRaw != "" || sock != "", err
	}

	if fdRaw != "" {
		fd, err := strconv.Atoi(fdRaw)
		if err != nil || fd < 3 {
			return nil, true, fmt.Errorf("credential broker: invalid descriptor %q", fdRaw)
		}
		client, err := NewBrokerClientForFD(fd, token)
		if err != nil {
			return nil, true, err
		}
		return client, true, nil
	}
	if sock != "" {
		if strictFDOnly {
			return nil, true, fmt.Errorf(
				"credential broker: filesystem socket handoff (%s/%s) is disabled in strict descriptor-only mode (%s); pass an inherited socketpair descriptor via %s",
				BrokerSocketEnv, WaylodeBrokerSocketEnv, BrokerFDOnlyEnv, BrokerFDEnv,
			)
		}
		if warn != nil {
			_, _ = fmt.Fprintf(
				warn,
				"manvi: WARNING: credential broker socket-path handoff (%s / %s) is deprecated; migrate host launcher to an inherited O_CLOEXEC socketpair descriptor via %s (set %s=1 to enforce descriptor-only mode).\n",
				BrokerSocketEnv, WaylodeBrokerSocketEnv, BrokerFDEnv, BrokerFDOnlyEnv,
			)
		}
		return NewBrokerClientForSocket(sock, token), true, nil
	}
	return nil, false, nil
}

func unsetBrokerEnv() error {
	var firstErr error
	for _, name := range brokerEnvVars {
		if err := os.Unsetenv(name); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("credential broker: cannot remove %s from the environment: %w", name, err)
		}
	}
	return firstErr
}

// InstallBrokerFallbackFromEnv installs the ephemeral credential broker as the
// package-wide Fallback when configured via environment variables. It unsets
// all six broker environment variables at startup, runs a locked-memory
// preflight check first so constrained containers receive clear RLIMIT_MEMLOCK
// remediation steps before attempting to seal secrets, and verifies broker
// liveness via Ping.
func InstallBrokerFallbackFromEnv() (bool, error) {
	client, configured, err := NewBrokerClientFromEnv()
	if !configured || err != nil {
		return configured, err
	}
	if client == nil {
		return true, errors.New("credential broker: configured, but no client was built")
	}
	if err := CheckLockedMemoryPreflight(1); err != nil {
		_ = client.Close()
		return true, err
	}
	if err := client.Ping(); err != nil {
		_ = client.Close()
		return true, err
	}
	SetFallback(client)
	return true, nil
}

func firstNonEmptyEnv(names ...string) string {
	for _, name := range names {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

// Ping verifies broker liveness and socket security without requesting any secret.
func (c *BrokerClient) Ping() error {
	resp, err := c.roundTrip(brokerRequest{Op: "ping"})
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("credential broker health probe refused: %s", resp.Error)
	}
	return nil
}

// FetchProvider retrieves and seals all credential variables for provider from
// the broker's `manvi_provider` scope.
func (c *BrokerClient) FetchProvider(provider string) (map[string]Secret, bool, error) {
	resp, err := c.roundTrip(brokerRequest{
		Op:        "get",
		Scope:     "manvi_provider",
		Key:       provider,
		RoleToken: c.roleToken,
	})
	if err != nil {
		return nil, false, err
	}
	if !resp.OK {
		if resp.Code == "not_found" {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("credential broker denied provider %q (%s): %s", provider, resp.Code, resp.Error)
	}
	if len(resp.Values) == 0 {
		return nil, false, nil
	}
	out := make(map[string]Secret, len(resp.Values))
	for envVar, raw := range resp.Values {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		sealed, err := seal(trimmed, "credential broker ("+envVar+")")
		if err != nil {
			return nil, false, err
		}
		out[envVar] = sealed
	}
	if len(out) == 0 {
		return nil, false, nil
	}
	return out, true, nil
}

// Resolve implements Fallback, returning the primary credential for provider
// from the broker's `manvi_provider` scope.
func (c *BrokerClient) Resolve(provider string) (Secret, bool, error) {
	vars, ok, err := c.FetchProvider(provider)
	if err != nil || !ok {
		return Secret{}, ok, err
	}
	// Prefer declared EnvVars order for known providers so the primary key wins.
	for _, req := range DefaultRequirements() {
		if req.Provider == provider {
			for _, name := range req.EnvVars {
				if s, found := vars[name]; found && s.Present() {
					return s, true, nil
				}
			}
		}
	}
	// Deterministic fallback order for custom provider requirements.
	names := make([]string, 0, len(vars))
	for name := range vars {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if s := vars[name]; s.Present() {
			return s, true, nil
		}
	}
	return Secret{}, false, nil
}

// Status implements Fallback without fetching secret bytes (uses `op: "exists"`).
func (c *BrokerClient) Status(provider string) (string, bool, bool, error) {
	resp, err := c.roundTrip(brokerRequest{
		Op:        "exists",
		Scope:     "manvi_provider",
		Key:       provider,
		RoleToken: c.roleToken,
	})
	if err != nil {
		return "credential broker", false, true, err
	}
	if !resp.OK {
		return "credential broker", false, true, fmt.Errorf("credential broker status error (%s): %s", resp.Code, resp.Error)
	}
	present := resp.Present != nil && *resp.Present
	return "credential broker", present, true, nil
}

func (c *BrokerClient) roundTrip(req brokerRequest) (brokerResponse, error) {
	if c.socketPath != "" {
		if err := verifyBrokerSocketSecurity(c.socketPath); err != nil {
			return brokerResponse{}, err
		}
		conn, err := net.DialTimeout("unix", c.socketPath, brokerIOTimeout)
		if err != nil {
			return brokerResponse{}, fmt.Errorf("credential broker unreachable at %s: %w", c.socketPath, err)
		}
		defer func() { _ = conn.Close() }()
		return exchangeFrame(conn, req)
	}
	c.fdMu.Lock()
	defer c.fdMu.Unlock()
	if c.fdConn == nil {
		return brokerResponse{}, errors.New("credential broker is not configured")
	}
	return exchangeFrame(c.fdConn, req)
}

func exchangeFrame(conn net.Conn, req brokerRequest) (brokerResponse, error) {
	_ = conn.SetDeadline(time.Now().Add(brokerIOTimeout))
	payload, err := json.Marshal(req)
	if err != nil {
		return brokerResponse{}, fmt.Errorf("credential broker marshal request: %w", err)
	}
	if len(payload) == 0 || len(payload) > MaxBrokerFrameBytes {
		return brokerResponse{}, errors.New("credential broker request exceeds maximum frame size")
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := conn.Write(hdr[:]); err != nil {
		return brokerResponse{}, fmt.Errorf("credential broker write header: %w", err)
	}
	if _, err := conn.Write(payload); err != nil {
		return brokerResponse{}, fmt.Errorf("credential broker write payload: %w", err)
	}

	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return brokerResponse{}, fmt.Errorf("credential broker read response header: %w", err)
	}
	respLen := int(binary.BigEndian.Uint32(hdr[:]))
	if respLen <= 0 || respLen > MaxBrokerFrameBytes {
		return brokerResponse{}, fmt.Errorf("credential broker response frame length %d outside 1..=%d", respLen, MaxBrokerFrameBytes)
	}
	buf := make([]byte, respLen)
	if _, err := io.ReadFull(io.LimitReader(conn, int64(respLen)), buf); err != nil {
		return brokerResponse{}, fmt.Errorf("credential broker read response payload: %w", err)
	}
	var resp brokerResponse
	if err := json.Unmarshal(buf, &resp); err != nil {
		return brokerResponse{}, errors.New("credential broker returned malformed JSON")
	}
	return resp, nil
}

// verifyBrokerSocketSecurity fails closed if the broker socket is a symlink,
// not a Unix socket, owned by another UID, or more permissive than 0600 inside
// a 0700 directory owned by the current effective UID.
func verifyBrokerSocketSecurity(path string) error {
	myUID := uint32(os.Geteuid())
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("credential broker socket unreachable (%s): %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("credential broker path %s is not a Unix domain socket", path)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != myUID {
		return fmt.Errorf("credential broker socket %s is owned by uid %d, expected %d", path, st.Uid, myUID)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		return fmt.Errorf("credential broker socket %s has mode %04o, required 0600", path, perm)
	}
	parent := filepath.Dir(path)
	pinfo, err := os.Lstat(parent)
	if err != nil {
		return fmt.Errorf("credential broker runtime directory unreadable (%s): %w", parent, err)
	}
	if pinfo.Mode()&os.ModeSymlink != 0 || !pinfo.IsDir() {
		return fmt.Errorf("credential broker runtime directory %s must not be a symlink", parent)
	}
	if pst, ok := pinfo.Sys().(*syscall.Stat_t); ok && pst.Uid != myUID {
		return fmt.Errorf("credential broker runtime directory %s is owned by uid %d, expected %d", parent, pst.Uid, myUID)
	}
	if pperm := pinfo.Mode().Perm(); pperm != 0o700 {
		return fmt.Errorf("credential broker runtime directory %s has mode %04o, required 0700", parent, pperm)
	}
	return nil
}
