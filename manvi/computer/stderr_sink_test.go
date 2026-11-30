package computer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// noisyBroker is a stand-in broker that complains on stderr and then waits.
func noisyBroker(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in broker is a shell script")
	}
	bin := filepath.Join(t.TempDir(), "manvi-desktop")
	script := "#!/bin/sh\nprintf 'broker: screen recording not permitted\\n' >&2\nread line\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- a stand-in executable under t.TempDir must be executable
		t.Fatal(err)
	}
	return bin
}

func waitFor(t *testing.T, buf *lockedBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(buf.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("%q never reached the sink; got %q", want, buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBrokerStderrGoesToTheRegisteredSink(t *testing.T) {
	var sink lockedBuffer
	restore := SetStderrSink(&sink)
	c, err := Start(context.Background(), noisyBroker(t))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, &sink, "broker: screen recording not permitted\n")
	_ = c.Close()
	restore()

	// With the sink gone, a new broker's stderr is discarded again.
	c, err = Start(context.Background(), noisyBroker(t))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	_ = c.Close()
	if strings.Count(sink.String(), "screen recording") != 1 {
		t.Errorf("a broker started after restore still reached the sink: %q", sink.String())
	}
}

// An earlier registration's restore must not remove a later one.
func TestStaleRestoreDoesNotRemoveALaterSink(t *testing.T) {
	var first, second lockedBuffer
	restoreFirst := SetStderrSink(&first)
	restoreSecond := SetStderrSink(&second)
	defer restoreSecond()
	restoreFirst()
	c, err := Start(context.Background(), noisyBroker(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	waitFor(t, &second, "screen recording")
	if first.String() != "" {
		t.Errorf("the first sink received %q", first.String())
	}
}
