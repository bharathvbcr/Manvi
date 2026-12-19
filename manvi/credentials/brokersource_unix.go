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
	"syscall"
	"time"
)

// Non-secret environment variables naming the per-VM ephemeral credential
// broker endpoint (POSIX Unix domain socket or inherited socketpair FD).
const (
	BrokerSocketEnv        = "MANVI_CRED_BROKER_SOCKET" //nolint:gosec // G101: socket path env var name, not a secret
	BrokerFDEnv            = "MANVI_CRED_BROKER_FD"     //nolint:gosec // G101: inherited fd env var name, not a secret
	BrokerTokenEnv         = "MANVI_CRED_BROKER_TOKEN"  //nolint:gosec // G101: role token env var name, not a secret
	WaylodeBrokerSocketEnv = "WAYLODE_CRED_BROKER_SOCKET"
	WaylodeBrokerFDEnv     = "WAYLODE_CRED_BROKER_FD"
	WaylodeBrokerTokenEnv  = "WAYLODE_CRED_BROKER_TOKEN"
)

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
// in-memory credential broker over a 0600 Unix domain socket or an inherited
// pre-connected socketpair FD. It implements Fallback so any Resolver can
// consume broker-held credentials without touching disk or environment
// variables.
type BrokerClient struct {
	socketPath string
	roleToken  string

	fdMu   sync.Mutex
	fdConn net.Conn
}

// NewBrokerClientForSocket creates a broker client targeting a 0600 Unix
// domain socket path inside a 0700 runtime directory.
func NewBrokerClientForSocket(socketPath, roleToken string) *BrokerClient {
	return &BrokerClient{
		socketPath: strings.TrimSpace(socketPath),
		roleToken:  strings.TrimSpace(roleToken),
	}
}

// NewBrokerClientForFD wraps a pre-connected inherited Unix socketpair FD (>= 3).
func NewBrokerClientForFD(fd int, roleToken string) (*BrokerClient, error) {
	if fd < 3 {
		return nil, fmt.Errorf("credential broker: inherited descriptor must be >= 3")
	}
	f := os.NewFile(uintptr(fd), "cred-broker-fd")
	if f == nil {
		return nil, errors.New("credential broker: inherited descriptor is not open")
	}
	conn, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("credential broker: inherited descriptor is not a connected socket: %w", err)
	}
	return &BrokerClient{
		roleToken: strings.TrimSpace(roleToken),
		fdConn:    conn,
	}, nil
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
func NewBrokerClientFromEnv() (*BrokerClient, bool, error) {
	token := firstNonEmptyEnv(BrokerTokenEnv, WaylodeBrokerTokenEnv)
	if sock := firstNonEmptyEnv(BrokerSocketEnv, WaylodeBrokerSocketEnv); sock != "" {
		return NewBrokerClientForSocket(sock, token), true, nil
	}
	if fdRaw := firstNonEmptyEnv(BrokerFDEnv, WaylodeBrokerFDEnv); fdRaw != "" {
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
	return nil, false, nil
}

// InstallBrokerFallbackFromEnv installs the ephemeral credential broker as the
// package-wide Fallback when configured via environment variables. It runs a
// locked-memory preflight check first so constrained containers receive clear
// RLIMIT_MEMLOCK remediation steps before attempting to seal secrets.
func InstallBrokerFallbackFromEnv() (bool, error) {
	client, configured, err := NewBrokerClientFromEnv()
	if !configured || err != nil {
		return configured, err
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
