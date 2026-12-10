package broker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

// Options configures a local MCP catalog broker Server.
type Options struct {
	// SocketPath is the Unix domain socket path. Defaults to DefaultSocketPath().
	SocketPath string
	// IdleTimeout shuts the broker down cleanly after this duration with zero
	// active connections. Zero disables idle shutdown.
	IdleTimeout time.Duration
	// TrustPollInterval controls how frequently TrustWatcher checks stat
	// signatures on mcp-trust.json. Defaults to 100ms.
	TrustPollInterval time.Duration
}

// DefaultSocketPath returns the per-user Unix socket path for the local broker.
func DefaultSocketPath() (string, error) {
	if p := strings.TrimSpace(os.Getenv(SocketEnv)); p != "" {
		if !filepath.IsAbs(p) {
			return "", fmt.Errorf("broker: %s must be an absolute path, got %q", SocketEnv, p)
		}
		return filepath.Clean(p), nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("broker: resolving user cache dir: %w", err)
	}
	return filepath.Join(dir, "manvi", "mcp-broker.sock"), nil
}

type workspaceKey struct {
	root       string
	configPath string
	declared   bool
}

type subscriber struct {
	mu   sync.Mutex
	conn net.Conn
	enc  *json.Encoder
}

func (s *subscriber) sendEvent(event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if len(raw) > MaxPayloadBytes-512 {
		return fmt.Errorf("broker: event payload %d bytes exceeds %d-byte cap", len(raw), MaxPayloadBytes)
	}
	env := Envelope{Event: event, Result: raw}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enc.Encode(env)
}

type workspaceSlot struct {
	root    string
	mgr     *mcp.Manager
	watcher *mcp.TrustWatcher

	mu          sync.RWMutex
	revision    int64
	index       map[string]CatalogServer
	subscribers map[*subscriber]struct{}
	closed      bool
}

// Server is the persistent local MCP catalog broker.
type Server struct {
	opts     Options
	listener net.Listener

	mu           sync.Mutex
	slots        map[workspaceKey]*workspaceSlot
	prebound     map[string]*mcp.Manager // canonical root -> pre-registered manager (for tests/embedding)
	activeConns  int64
	lastActivity atomic.Int64
	closed       bool
	doneCh       chan struct{}
}

// NewServer creates and binds a local MCP catalog broker on a 0600 Unix socket.
func NewServer(opts Options) (*Server, error) {
	if opts.SocketPath == "" {
		p, err := DefaultSocketPath()
		if err != nil {
			return nil, err
		}
		opts.SocketPath = p
	}
	if opts.TrustPollInterval <= 0 {
		opts.TrustPollInterval = 100 * time.Millisecond
	}
	dir := filepath.Dir(opts.SocketPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("broker: creating socket dir %s: %w", dir, err)
	}
	// Remove stale socket file if present and not actively accepting connections.
	if _, err := os.Lstat(opts.SocketPath); err == nil {
		if testConn, dialErr := net.DialTimeout("unix", opts.SocketPath, 200*time.Millisecond); dialErr == nil {
			_ = testConn.Close()
			return nil, fmt.Errorf("broker: another broker is already listening on %s", opts.SocketPath)
		}
		_ = os.Remove(opts.SocketPath)
	}
	ln, err := net.Listen("unix", opts.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("broker: listening on %s: %w", opts.SocketPath, err)
	}
	if err := os.Chmod(opts.SocketPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(opts.SocketPath)
		return nil, fmt.Errorf("broker: setting socket permissions on %s: %w", opts.SocketPath, err)
	}

	s := &Server{
		opts:     opts,
		listener: ln,
		slots:    make(map[workspaceKey]*workspaceSlot),
		prebound: make(map[string]*mcp.Manager),
		doneCh:   make(chan struct{}),
	}
	s.touch()
	return s, nil
}

// SocketPath returns the bound Unix domain socket path.
func (s *Server) SocketPath() string { return s.opts.SocketPath }

// RegisterWorkspaceManager attaches a pre-configured mcp.Manager to a workspace
// root (used by tests and embedders that register program-origin servers).
func (s *Server) RegisterWorkspaceManager(root string, mgr *mcp.Manager) error {
	canon, err := canonicalRoot(root)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prebound[canon] = mgr
	return nil
}

// Serve accepts authenticated local IPC connections until Close or idle timeout.
func (s *Server) Serve(ctx context.Context) error {
	defer close(s.doneCh)
	if ctx != nil {
		go func() {
			<-ctx.Done()
			_ = s.Close()
		}()
	}
	if s.opts.IdleTimeout > 0 {
		go s.idleLoop()
	}

	for {
		conn, err := s.listener.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if err := verifyPeerUID(conn); err != nil {
			_ = conn.Close()
			continue
		}
		s.touch()
		atomic.AddInt64(&s.activeConns, 1)
		go func(c net.Conn) {
			defer func() {
				_ = c.Close()
				atomic.AddInt64(&s.activeConns, -1)
				s.touch()
			}()
			s.handleConn(c)
		}(conn)
	}
}

// Close shuts down the broker cleanly, terminating all warm MCP servers and
// trust watchers and removing the IPC socket.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	slots := make([]*workspaceSlot, 0, len(s.slots))
	for _, sl := range s.slots {
		slots = append(slots, sl)
	}
	s.slots = make(map[workspaceKey]*workspaceSlot)
	s.mu.Unlock()

	err := s.listener.Close()
	_ = os.Remove(s.opts.SocketPath)
	for _, sl := range slots {
		sl.close()
	}
	return err
}

// Done returns a channel closed when Serve exits.
func (s *Server) Done() <-chan struct{} { return s.doneCh }

func (s *Server) touch() {
	s.lastActivity.Store(time.Now().UnixNano())
}

func (s *Server) idleLoop() {
	interval := s.opts.IdleTimeout / 4
	if interval < 25*time.Millisecond {
		interval = 25 * time.Millisecond
	}
	if interval > time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.doneCh:
			return
		case <-ticker.C:
			if atomic.LoadInt64(&s.activeConns) > 0 {
				s.touch()
				continue
			}
			last := time.Unix(0, s.lastActivity.Load())
			if time.Since(last) >= s.opts.IdleTimeout {
				_ = s.Close()
				return
			}
		}
	}
}

func (s *Server) getOrCreateSlot(root string, cfgSrc mcp.ConfigSource) (*workspaceSlot, error) {
	canon, err := canonicalRoot(root)
	if err != nil {
		return nil, err
	}
	key := workspaceKey{
		root:       canon,
		configPath: cfgSrc.Path,
		declared:   cfgSrc.Declared,
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, fmt.Errorf("broker: server is closed")
	}
	if existing, ok := s.slots[key]; ok {
		s.mu.Unlock()
		return existing, nil
	}
	mgr, hasPrebound := s.prebound[canon]
	if !hasPrebound {
		mgr = mcp.NewManager(canon)
		if err := mgr.Discover(context.Background(), cfgSrc); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	slot := &workspaceSlot{
		root:        canon,
		mgr:         mgr,
		index:       make(map[string]CatalogServer),
		subscribers: make(map[*subscriber]struct{}),
	}
	slot.attachWatchers(s.opts.TrustPollInterval)
	s.slots[key] = slot
	s.mu.Unlock()
	return slot, nil
}

func (sl *workspaceSlot) attachWatchers(pollInterval time.Duration) {
	sl.watcher = mcp.NewTrustWatcher(sl.root, pollInterval, func() {
		revoked := sl.mgr.ReconcileTrust()
		// Also drop any previously indexed server that is no longer authorized,
		// even if it was not currently running as a live child process.
		sl.mu.RLock()
		for name := range sl.index {
			if !sl.mgr.IsAuthorized(name) {
				found := false
				for _, r := range revoked {
					if r == name {
						found = true
						break
					}
				}
				if !found {
					revoked = append(revoked, name)
				}
			}
		}
		sl.mu.RUnlock()
		if len(revoked) > 0 {
			sort.Strings(revoked)
			sl.handleRevoked(revoked)
		}
	})
	sl.mgr.AttachTrustWatcher(sl.watcher)
	sl.mgr.SetOnToolsChanged(func(serverName string) {
		sl.refreshServer(context.Background(), serverName)
	})
}

func (sl *workspaceSlot) close() {
	sl.mu.Lock()
	if sl.closed {
		sl.mu.Unlock()
		return
	}
	sl.closed = true
	subs := make([]*subscriber, 0, len(sl.subscribers))
	for sub := range sl.subscribers {
		subs = append(subs, sub)
	}
	sl.subscribers = make(map[*subscriber]struct{})
	sl.mu.Unlock()

	if sl.watcher != nil {
		sl.watcher.Close()
	}
	if sl.mgr != nil {
		sl.mgr.CloseAll()
	}
	for _, sub := range subs {
		_ = sub.conn.Close()
	}
}

func (sl *workspaceSlot) snapshotLocked(revoked []string) CatalogSnapshot {
	names := sl.mgr.ServerNames()
	servers := make([]CatalogServer, 0, len(names))
	for _, name := range names {
		if !sl.mgr.IsAuthorized(name) {
			continue
		}
		if entry, ok := sl.index[name]; ok {
			servers = append(servers, entry)
		}
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i].Server < servers[j].Server })
	snap := CatalogSnapshot{
		WorkspaceRoot: sl.root,
		Revision:      sl.revision,
		Servers:       servers,
		Revoked:       revoked,
	}
	return BoundCatalogSnapshot(snap, MaxPayloadBytes)
}

func (sl *workspaceSlot) broadcast(revoked []string) {
	sl.mu.Lock()
	sl.revision++
	snap := sl.snapshotLocked(revoked)
	subs := make([]*subscriber, 0, len(sl.subscribers))
	for sub := range sl.subscribers {
		subs = append(subs, sub)
	}
	sl.mu.Unlock()

	for _, sub := range subs {
		if err := sub.sendEvent("catalog/updated", snap); err != nil {
			sl.removeSubscriber(sub)
		}
	}
}

func (sl *workspaceSlot) addSubscriber(sub *subscriber) CatalogSnapshot {
	sl.mu.Lock()
	sl.subscribers[sub] = struct{}{}
	snap := sl.snapshotLocked(nil)
	sl.mu.Unlock()
	return snap
}

func (sl *workspaceSlot) removeSubscriber(sub *subscriber) {
	sl.mu.Lock()
	delete(sl.subscribers, sub)
	sl.mu.Unlock()
}

// ensureIndexed populates the bounded schema index for authorized servers in
// this workspace without re-spawning already-warm servers.
func (sl *workspaceSlot) ensureIndexed(ctx context.Context) CatalogSnapshot {
	names := sl.mgr.ServerNames()
	var missing []string
	sl.mu.RLock()
	for _, name := range names {
		if !sl.mgr.IsAuthorized(name) {
			continue
		}
		if _, ok := sl.index[name]; !ok {
			missing = append(missing, name)
		}
	}
	sl.mu.RUnlock()

	if len(missing) > 0 {
		listed, err := sl.mgr.ListServerTools(ctx, missing)
		if err == nil {
			sl.mu.Lock()
			for _, st := range listed {
				if st.Error != "" {
					sl.index[st.Server] = CatalogServer{
						Server: st.Server,
						Error:  truncateString(st.Error, MaxCatalogDescBytes),
						Static: st.Static,
					}
					continue
				}
				bt := make([]CatalogTool, 0, len(st.Tools))
				for _, t := range st.Tools {
					bt = append(bt, BoundTool(st.Server, t))
				}
				sl.index[st.Server] = CatalogServer{
					Server: st.Server,
					Tools:  bt,
					Static: st.Static,
				}
			}
			sl.revision++
			sl.mu.Unlock()
		}
	}

	sl.mu.RLock()
	defer sl.mu.RUnlock()
	return sl.snapshotLocked(nil)
}

func (sl *workspaceSlot) refreshServer(ctx context.Context, serverName string) {
	if !sl.mgr.IsAuthorized(serverName) {
		sl.handleRevoked([]string{serverName})
		return
	}
	listed, err := sl.mgr.ListServerTools(ctx, []string{serverName})
	if err != nil || len(listed) == 0 {
		return
	}
	st := listed[0]
	entry := CatalogServer{
		Server: st.Server,
		Error:  truncateString(st.Error, MaxCatalogDescBytes),
		Static: st.Static,
	}
	if st.Error == "" {
		entry.Tools = make([]CatalogTool, 0, len(st.Tools))
		for _, t := range st.Tools {
			entry.Tools = append(entry.Tools, BoundTool(st.Server, t))
		}
	}
	sl.mu.Lock()
	sl.index[serverName] = entry
	sl.mu.Unlock()
	sl.broadcast(nil)
}

func (sl *workspaceSlot) handleRevoked(revoked []string) {
	if len(revoked) == 0 {
		return
	}
	sl.mu.Lock()
	for _, name := range revoked {
		delete(sl.index, name)
	}
	sl.mu.Unlock()
	sl.broadcast(revoked)
}

func (s *Server) handleConn(conn net.Conn) {
	reader := bufio.NewReaderSize(conn, 64<<10)
	enc := json.NewEncoder(conn)
	var (
		slot *workspaceSlot
		sub  *subscriber
	)
	defer func() {
		if slot != nil && sub != nil {
			slot.removeSubscriber(sub)
		}
	}()

	writeResp := func(id int64, res any, err error) {
		env := Envelope{ID: id}
		if err != nil {
			env.Error = truncateString(err.Error(), MaxCatalogDescBytes)
		} else if res != nil {
			raw, mErr := json.Marshal(res)
			if mErr != nil {
				env.Error = fmt.Sprintf("broker: marshaling response: %v", mErr)
			} else if len(raw) > MaxPayloadBytes-512 {
				env.Error = fmt.Sprintf("broker: response %d bytes exceeds %d-byte cap", len(raw), MaxPayloadBytes)
			} else {
				env.Result = raw
			}
		}
		if sub != nil {
			sub.mu.Lock()
			_ = enc.Encode(env)
			sub.mu.Unlock()
		} else {
			_ = enc.Encode(env)
		}
	}

	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return
			}
			if len(line) == 0 {
				return
			}
		}
		s.touch()
		var req Envelope
		if err := json.Unmarshal(line, &req); err != nil {
			writeResp(0, nil, fmt.Errorf("broker: invalid JSON request: %w", err))
			continue
		}

		if req.Method == "session/register" {
			var p RegisterParams
			if err := json.Unmarshal(req.Params, &p); err != nil {
				writeResp(req.ID, nil, fmt.Errorf("broker: bad register params: %w", err))
				continue
			}
			sl, err := s.getOrCreateSlot(p.WorkspaceRoot, p.ConfigSource)
			if err != nil {
				writeResp(req.ID, nil, err)
				continue
			}
			slot = sl
			writeResp(req.ID, RegisterResult{
				WorkspaceRoot: slot.root,
				Servers:       slot.mgr.ServerNames(),
			}, nil)
			continue
		}

		if slot == nil {
			writeResp(req.ID, nil, fmt.Errorf("broker: session/register is required before %s", req.Method))
			continue
		}

		ctx := context.Background()
		switch req.Method {
		case "catalog/get":
			snap := slot.ensureIndexed(ctx)
			writeResp(req.ID, snap, nil)

		case "catalog/subscribe":
			snap := slot.ensureIndexed(ctx)
			sub = &subscriber{conn: conn, enc: enc}
			snap = slot.addSubscriber(sub)
			writeResp(req.ID, snap, nil)

		case "tools/list":
			var p ListToolsParams
			if len(req.Params) > 0 {
				if err := json.Unmarshal(req.Params, &p); err != nil {
					writeResp(req.ID, nil, fmt.Errorf("broker: bad tools/list params: %w", err))
					continue
				}
			}
			if p.ServerName != "" {
				client, err := slot.mgr.Client(ctx, p.ServerName)
				if err != nil {
					writeResp(req.ID, nil, err)
					continue
				}
				tList, err := client.ListTools(ctx)
				if err != nil {
					writeResp(req.ID, nil, err)
					continue
				}
				bounded, trunc := BoundServerTools([]mcp.ServerTools{{Server: p.ServerName, Tools: tList}}, MaxPayloadBytes)
				var toolsOut []mcp.Tool
				if len(bounded) > 0 {
					toolsOut = bounded[0].Tools
				}
				writeResp(req.ID, ListToolsResult{Tools: toolsOut, Truncated: trunc}, nil)
				continue
			}
			listed, err := slot.mgr.ListAllTools(ctx)
			if err != nil {
				writeResp(req.ID, nil, err)
				continue
			}
			bounded, trunc := BoundServerTools(listed, MaxPayloadBytes)
			writeResp(req.ID, ListToolsResult{Servers: bounded, Truncated: trunc}, nil)

		case "tools/call":
			var p CallToolParams
			if err := json.Unmarshal(req.Params, &p); err != nil {
				writeResp(req.ID, nil, fmt.Errorf("broker: bad tools/call params: %w", err))
				continue
			}
			res, err := slot.mgr.CallTool(ctx, p.ServerName, p.ToolName, p.Arguments)
			if err != nil {
				writeResp(req.ID, nil, err)
				continue
			}
			writeResp(req.ID, BoundCallToolResult(res, MaxPayloadBytes), nil)

		case "resources/list":
			var p ListResourcesParams
			if err := json.Unmarshal(req.Params, &p); err != nil {
				writeResp(req.ID, nil, fmt.Errorf("broker: bad resources/list params: %w", err))
				continue
			}
			client, err := slot.mgr.Client(ctx, p.ServerName)
			if err != nil {
				writeResp(req.ID, nil, err)
				continue
			}
			resources, err := client.ListResources(ctx)
			if err != nil {
				writeResp(req.ID, nil, err)
				continue
			}
			bounded, trunc := BoundResources(resources, MaxPayloadBytes)
			writeResp(req.ID, ListResourcesResult{Resources: bounded, Truncated: trunc}, nil)

		case "resources/read":
			var p ReadResourceParams
			if err := json.Unmarshal(req.Params, &p); err != nil {
				writeResp(req.ID, nil, fmt.Errorf("broker: bad resources/read params: %w", err))
				continue
			}
			contents, err := slot.mgr.ReadResource(ctx, p.ServerName, p.URI)
			if err != nil {
				writeResp(req.ID, nil, err)
				continue
			}
			bounded, trunc := BoundResourceContents(contents, MaxPayloadBytes)
			writeResp(req.ID, ReadResourceResult{Contents: bounded, Truncated: trunc}, nil)

		default:
			writeResp(req.ID, nil, fmt.Errorf("broker: unknown method %q", req.Method))
		}
	}
}

func canonicalRoot(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("broker: workspace root is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("broker: resolving workspace root %q: %w", root, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(abs), nil
}
