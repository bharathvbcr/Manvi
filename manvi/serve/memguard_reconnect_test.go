package serve

import (
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestMemguardClientSurvivesRegisterDuringDisconnect drives registrations while
// memguard drops every connection the moment it is accepted. The client's
// sender goroutine and Register/Unregister race on the per-connection send
// queue; a queue that is closed while a caller still holds it panics the whole
// serve process with "send on closed channel".
func TestMemguardClientSurvivesRegisterDuringDisconnect(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "manvi-mgr-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "mg.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	client := NewMemguardClient(sock, nil)
	t.Cleanup(func() { _ = client.Close() })

	deadline := time.Now().Add(1500 * time.Millisecond)
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := 0; time.Now().Before(deadline); i++ {
				id := "job-" + string(rune('a'+w))
				client.Register(id, 1000+w, time.Second)
				client.Unregister(id, 1000+w)
			}
		})
	}
	wg.Wait()
}
