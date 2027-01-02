package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// await polls in slices while a permission request is open, and goes on only on
// context.DeadlineExceeded. A shim that answers late must not look broken: that
// would end a run whose request is still valid.
func TestShimClientNextPastItsDeadlineIsADeadlineAndNotASocketError(t *testing.T) {
	t.Parallel()
	for name, late := range map[string]time.Duration{"late": 150 * time.Millisecond, "silent": time.Hour} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, err := os.MkdirTemp("", "shim") // t.TempDir is too long for a socket path
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "s"), Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = l.Close() })
			clientEnd, err := net.DialUnix("unix", nil, l.Addr().(*net.UnixAddr))
			if err != nil {
				t.Fatal(err)
			}
			shimEnd, err := l.Accept()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = clientEnd.Close(), shimEnd.Close() })
			go func() {
				rd := bufio.NewReader(shimEnd)
				if _, err := rd.ReadBytes('\n'); err != nil {
					return
				}
				select {
				case <-time.After(late):
					_ = json.NewEncoder(shimEnd).Encode(shimResponse{OK: true})
				case <-t.Context().Done():
				}
			}()
			c := &ShimClient{nextConn: clientEnd, nextRd: bufio.NewReader(clientEnd), nextEnc: json.NewEncoder(clientEnd)}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			if _, err := c.Next(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Next = %v, want context.DeadlineExceeded", err)
			}
		})
	}
}
