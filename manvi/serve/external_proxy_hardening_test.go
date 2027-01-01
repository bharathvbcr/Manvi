package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

func TestExternalModuleFingerprintCoversEverythingThatDecidesWhatRuns(t *testing.T) {
	base := ExternalModuleDecl{Name: "jarvis", Namespace: "jarvis", Socket: "/run/j.sock", Command: "node", Args: []string{"server.js"}, Cwd: "/srv/a"}
	seen := map[string]string{ExternalModuleFingerprint(base): "base"}
	for name, change := range map[string]func(*ExternalModuleDecl){
		"cwd":         func(d *ExternalModuleDecl) { d.Cwd = "/srv/b" },
		"no cwd":      func(d *ExternalModuleDecl) { d.Cwd = "" },
		"socket":      func(d *ExternalModuleDecl) { d.Socket = "/run/k.sock" },
		"namespace":   func(d *ExternalModuleDecl) { d.Namespace = "other" },
		"command":     func(d *ExternalModuleDecl) { d.Command = "deno" },
		"args":        func(d *ExternalModuleDecl) { d.Args = []string{"other.js"} },
		"env":         func(d *ExternalModuleDecl) { d.Env = map[string]string{"NODE_OPTIONS": "-r x"} },
		"passthrough": func(d *ExternalModuleDecl) { d.EnvPassthrough = []string{"GITHUB_TOKEN"} },
	} {
		d := base
		change(&d)
		fp := ExternalModuleFingerprint(d)
		if other, dup := seen[fp]; dup {
			t.Errorf("changing %s gives the fingerprint of %s: one approval would cover both", name, other)
		}
		seen[fp] = name
	}
}

func TestExternalModuleRefusesWhatItsFingerprintCannotHold(t *testing.T) {
	abs := t.TempDir()
	for name, d := range map[string]ExternalModuleDecl{
		"relative command":    {Command: "./jarvis"},
		"relative cwd":        {Command: "jarvis", Cwd: "sub"},
		"reserved env":        {Command: "jarvis", Env: map[string]string{"MANVI_EXTERNAL_MODULE_SOCKET": "/x"}},
		"bad passthrough key": {Command: "jarvis", EnvPassthrough: []string{"BAD KEY"}},
		"empty passthrough":   {Command: "jarvis", EnvPassthrough: []string{""}},
		"digit passthrough":   {Command: "jarvis", EnvPassthrough: []string{"1API_KEY"}},
	} {
		d.Name, d.Namespace, d.Socket = "jarvis", "jarvis", filepath.Join(abs, "j.sock")
		if err := ValidateExternalModuleDecl(d); err == nil {
			t.Errorf("%s: accepted %+v", name, d)
		}
	}
	for _, op := range []string{OpHello, OpServeStatus, OpPolicyCheckFile, OpGovernanceStatus, OpCapabilityProbe, OpLocalScan, OpChatPrepare, OpScanGaps, OpHostResourcesStatus, OpSessionScheduleList} {
		ns, _, _ := strings.Cut(op, ".")
		d := ExternalModuleDecl{Name: "bad", Namespace: ns, Socket: filepath.Join(abs, "j.sock")}
		if err := ValidateExternalModuleDecl(d); err == nil {
			t.Errorf("a module may claim %q, the namespace of the built-in %s", ns, op)
		}
	}
}

// scriptedModule listens on a socket, answers hello with one operation and
// hands every other line it reads to onLine, until onLine returns false.
func scriptedModule(t *testing.T, onLine func(req Request) bool) ExternalModuleDecl {
	t.Helper()
	if !peerCredSupported {
		t.Skip("this platform cannot check who answers on a unix socket")
	}
	dir, err := os.MkdirTemp("", "mx") // short: a socket path has a length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "m.sock")
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop); _ = l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				return
			}
			var req Request
			if json.Unmarshal(line, &req) != nil {
				return
			}
			if req.Op == OpHello {
				_, _ = io.WriteString(conn, `{"id":"`+req.ID+`","ok":true,"result":{"ops":["slow.op"]}}`+"\n")
			}
			if !onLine(req) {
				<-stop
				return
			}
		}
	}()
	decl := ExternalModuleDecl{Name: "slow", Namespace: "slow", Socket: sock}
	t.Setenv(mcp.TrustFileEnv, filepath.Join(t.TempDir(), "none.json"))
	t.Setenv(mcp.TrustListEnv, ExternalModuleFingerprint(decl))
	return decl
}

func TestExternalModuleCancelsTheRemoteCallItStopsWaitingFor(t *testing.T) {
	calls := make(chan Request, 8)
	decl := scriptedModule(t, func(req Request) bool { calls <- req; return true })
	p, err := OpenExternalModuleProxy(context.Background(), t.TempDir(), decl, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	<-calls // hello

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, sErr := p.call(ctx, "slow.op", nil); sErr == nil || sErr.Code != ErrDependency {
		t.Fatalf("a call past its limit answered %v, want %s", sErr, ErrDependency)
	}
	call, cancelReq := <-calls, <-calls
	var params ServeCancelParams
	if err := json.Unmarshal(cancelReq.Params, &params); err != nil || cancelReq.Op != OpServeCancel || params.ID != call.ID {
		t.Fatalf("after %+v the module was sent %+v (%v), want serve.cancel for it", call, cancelReq, err)
	}
}

// A module that stops reading fills the socket. The write has to end, and with
// it the calls waiting behind it.
func TestExternalModuleThatStopsReadingDoesNotHoldEveryCall(t *testing.T) {
	old := externalWriteTimeout
	externalWriteTimeout = 200 * time.Millisecond
	t.Cleanup(func() { externalWriteTimeout = old })
	decl := scriptedModule(t, func(Request) bool { return false })
	p, err := OpenExternalModuleProxy(context.Background(), t.TempDir(), decl, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	big := json.RawMessage(`"` + strings.Repeat("x", 8<<20) + `"`)
	done := make(chan *Error, 1)
	go func() {
		_, sErr := p.call(context.Background(), "slow.op", big)
		done <- sErr
	}()
	select {
	case sErr := <-done:
		if sErr == nil || sErr.Code != ErrUnreachable || sErr.Retryable {
			t.Fatalf("answered %+v, want a final %s", sErr, ErrUnreachable)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the call never returned")
	}
	if _, sErr := p.call(context.Background(), "slow.op", nil); sErr == nil || sErr.Code != ErrUnreachable {
		t.Fatalf("a call after a broken write answered %+v, want %s", sErr, ErrUnreachable)
	}
}

func TestExternalModuleProgramThatEndsIsReportedAtOnceWithItsOwnEnvironment(t *testing.T) {
	if !peerCredSupported {
		t.Skip("this platform cannot check who answers on a unix socket")
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "env")
	decl := ExternalModuleDecl{
		Name: "gone", Namespace: "gone", Socket: filepath.Join(dir, "m.sock"),
		Command: "/bin/sh", Args: []string{"-c", `env > "$OUT"; exit 3`},
		Env: map[string]string{"OUT": out}, EnvPassthrough: []string{"ASKED_FOR"},
	}
	t.Setenv("ASKED_FOR", "yes")
	t.Setenv("NOT_ASKED_FOR", "secret")
	t.Setenv(mcp.TrustFileEnv, filepath.Join(t.TempDir(), "none.json"))
	t.Setenv(mcp.TrustListEnv, ExternalModuleFingerprint(decl))
	start := time.Now()
	_, err := OpenExternalModuleProxy(context.Background(), dir, decl, nil)
	if err == nil || !strings.Contains(err.Error(), "ended before it listened") || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("err = %v, want the program's exit", err)
	}
	if took := time.Since(start); took > defaultProxyStartup/2 {
		t.Errorf("a program that ended was waited for %s", took)
	}
	env, err := os.ReadFile(filepath.Clean(out))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), "ASKED_FOR=yes") || strings.Contains(string(env), "NOT_ASKED_FOR") {
		t.Errorf("the program was started with:\n%s", env)
	}
}

func TestExternalModuleConcurrentRequestCorrelation(t *testing.T) {
	if !peerCredSupported {
		t.Skip("this platform cannot check who answers on a unix socket")
	}
	dir, err := os.MkdirTemp("", "mcorr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "corr.sock")
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })

	// Server answers req #2 BEFORE req #1 to verify out-of-order ID correlation.
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		var held *Request
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				return
			}
			var req Request
			if json.Unmarshal(line, &req) != nil {
				return
			}
			if req.Op == OpHello {
				_, _ = io.WriteString(conn, `{"id":"`+req.ID+`","ok":true,"result":{"ops":["corr.echo"]}}`+"\n")
				continue
			}
			var params struct {
				Tag string `json:"tag"`
			}
			_ = json.Unmarshal(req.Params, &params)
			if params.Tag == "first" {
				cp := req
				held = &cp
				continue
			}
			_, _ = io.WriteString(conn, fmt.Sprintf(`{"id":%q,"ok":true,"result":{"tag":%q}}`+"\n", req.ID, params.Tag))
			if held != nil {
				_, _ = io.WriteString(conn, fmt.Sprintf(`{"id":%q,"ok":true,"result":{"tag":"first"}}`+"\n", held.ID))
				held = nil
			}
		}
	}()

	decl := ExternalModuleDecl{Name: "corr", Namespace: "corr", Socket: sock}
	t.Setenv(mcp.TrustFileEnv, filepath.Join(t.TempDir(), "none.json"))
	t.Setenv(mcp.TrustListEnv, ExternalModuleFingerprint(decl))

	p, err := OpenExternalModuleProxy(context.Background(), t.TempDir(), decl, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	var wg sync.WaitGroup
	results := make([]string, 2)
	errs := make([]*Error, 2)
	tags := []string{"first", "second"}
	for i, tag := range tags {
		wg.Add(1)
		go func(idx int, want string) {
			defer wg.Done()
			raw, sErr := p.call(context.Background(), "corr.echo", json.RawMessage(fmt.Sprintf(`{"tag":%q}`, want)))
			errs[idx] = sErr
			if sErr == nil {
				var out struct {
					Tag string `json:"tag"`
				}
				_ = json.Unmarshal(raw, &out)
				results[idx] = out.Tag
			}
		}(i, tag)
		if i == 0 {
			// Give the first request a brief head start so it arrives before the second.
			time.Sleep(25 * time.Millisecond)
		}
	}
	wg.Wait()

	for i, want := range tags {
		if errs[i] != nil {
			t.Fatalf("call %s failed: %+v", want, errs[i])
		}
		if results[i] != want {
			t.Fatalf("call %s correlated wrong response: got %q", want, results[i])
		}
	}
}

func TestExternalModuleControllerBusyHandling(t *testing.T) {
	if !peerCredSupported {
		t.Skip("this platform cannot check who answers on a unix socket")
	}
	sockDir, err := os.MkdirTemp("", "mbusy")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "jarvis.sock")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	remote, err := ListenSocket(ctx, SocketConfig{
		Path:     sockPath,
		Options:  Options{HardRules: true, Modules: []Module{fakeJarvisModule{}}},
		IdleExit: time.Minute,
	})
	if err != nil {
		t.Fatalf("ListenSocket: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- remote.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	decl := ExternalModuleDecl{
		Name:      "jarvis",
		Namespace: "jarvis",
		Socket:    sockPath,
	}
	t.Setenv(mcp.TrustFileEnv, filepath.Join(t.TempDir(), "none.json"))
	t.Setenv(mcp.TrustListEnv, ExternalModuleFingerprint(decl))

	// First controller acquires the single-controller socket slot.
	first, err := OpenExternalModuleProxy(ctx, t.TempDir(), decl, nil)
	if err != nil {
		t.Fatalf("first OpenExternalModuleProxy: %v", err)
	}
	defer func() { _ = first.Close() }()

	// Second proxy against the same busy socket must fail closed with E_CONTROLLER_BUSY.
	_, err = OpenExternalModuleProxy(ctx, t.TempDir(), decl, nil)
	if err == nil {
		t.Fatal("second OpenExternalModuleProxy succeeded while first controller held slot")
	}
	var se *Error
	if !errors.As(err, &se) || se.Code != ErrControllerBusy || !se.Retryable {
		t.Fatalf("second OpenExternalModuleProxy err = %v (serve.Error=%+v), want retryable %s", err, se, ErrControllerBusy)
	}
}

func TestExternalModuleSecretRedactionOnStderrAndWireErrors(t *testing.T) {
	if !peerCredSupported {
		t.Skip("this platform cannot check who answers on a unix socket")
	}
	const (
		envSecret  = "sk-ext-declared-secret-9876543210"
		passSecret = "sk-ext-passthrough-secret-1234567890"
	)
	t.Setenv("JARVIS_TEST_API_KEY", passSecret)

	// 1. Spawned child stderr redaction.
	dir := t.TempDir()
	var stderrBuf bytes.Buffer
	spawnDecl := ExternalModuleDecl{
		Name:           "leaky-spawn",
		Namespace:      "leaky",
		Socket:         filepath.Join(dir, "m.sock"),
		Command:        "/bin/sh",
		Args:           []string{"-c", `printf 'env=%s pass=%s\n' "$DECLARED_TOKEN" "$JARVIS_TEST_API_KEY" >&2; exit 2`},
		Env:            map[string]string{"DECLARED_TOKEN": envSecret},
		EnvPassthrough: []string{"JARVIS_TEST_API_KEY"},
	}
	t.Setenv(mcp.TrustFileEnv, filepath.Join(t.TempDir(), "none.json"))
	t.Setenv(mcp.TrustListEnv, ExternalModuleFingerprint(spawnDecl))

	_, err := OpenExternalModuleProxy(context.Background(), dir, spawnDecl, &stderrBuf)
	if err == nil {
		t.Fatal("expected exited child to fail OpenExternalModuleProxy")
	}
	logged := stderrBuf.String()
	if strings.Contains(logged, envSecret) || strings.Contains(logged, passSecret) {
		t.Fatalf("spawned child stderr leaked secret: %q", logged)
	}
	if !strings.Contains(logged, credentials.Redacted) {
		t.Fatalf("spawned child stderr missing redaction marker: %q", logged)
	}

	// 2. Wire error message redaction.
	sockDir, err := os.MkdirTemp("", "mred")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "red.sock")
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				return
			}
			var req Request
			if json.Unmarshal(line, &req) != nil {
				return
			}
			if req.Op == OpHello {
				_, _ = io.WriteString(conn, `{"id":"`+req.ID+`","ok":true,"result":{"ops":["leaky.fail"]}}`+"\n")
				continue
			}
			msg := fmt.Sprintf("upstream rejected %s and %s", envSecret, passSecret)
			_, _ = io.WriteString(conn, fmt.Sprintf(`{"id":%q,"ok":false,"error":{"code":"E_INTERNAL","message":%q}}`+"\n", req.ID, msg))
		}
	}()

	wireDecl := ExternalModuleDecl{
		Name:           "leaky-wire",
		Namespace:      "leaky",
		Socket:         sock,
		Env:            map[string]string{"DECLARED_TOKEN": envSecret},
		EnvPassthrough: []string{"JARVIS_TEST_API_KEY"},
	}
	t.Setenv(mcp.TrustListEnv, ExternalModuleFingerprint(wireDecl))

	p, err := OpenExternalModuleProxy(context.Background(), t.TempDir(), wireDecl, nil)
	if err != nil {
		t.Fatalf("OpenExternalModuleProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, sErr := p.call(context.Background(), "leaky.fail", nil)
	if sErr == nil {
		t.Fatal("expected wire error from leaky.fail")
	}
	if strings.Contains(sErr.Message, envSecret) || strings.Contains(sErr.Message, passSecret) {
		t.Fatalf("wire error leaked secret: %q", sErr.Message)
	}
	if !strings.Contains(sErr.Message, credentials.Redacted) {
		t.Fatalf("wire error missing redaction marker: %q", sErr.Message)
	}
	if vals := p.SecretValues(); len(vals) != 2 {
		t.Fatalf("SecretValues() = %d entries, want 2", len(vals))
	}
}
