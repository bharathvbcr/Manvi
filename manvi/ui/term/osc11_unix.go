//go:build unix

package term

import (
	"errors"
	"io"
	"math"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// maxProbeBytes bounds what the probe will read while waiting for a reply.
const maxProbeBytes = 512

// probeBackground sends an OSC 11 query to out and polls in, for at most
// timeout, for the reply. It must be called with in in raw mode and before the
// input reader starts on in. Every wait is a poll(2) against the shared
// deadline, so a terminal that never answers costs timeout and nothing more.
func probeBackground(in, out *os.File, timeout time.Duration) (render.Color, bool) {
	if in == nil || out == nil || timeout <= 0 {
		return render.Default, false
	}
	rawFd := in.Fd()
	if rawFd > math.MaxInt32 {
		return render.Default, false
	}
	fd := int32(rawFd)

	// Prove the descriptor is pollable before writing the query, so a device
	// that cannot be polled is never asked something it would answer into a
	// blocking read.
	check := []unix.PollFd{{Fd: fd, Events: unix.POLLIN}}
	for {
		_, err := unix.Poll(check, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || check[0].Revents&(unix.POLLNVAL|unix.POLLERR) != 0 {
			return render.Default, false
		}
		break
	}

	if _, err := io.WriteString(out, osc11Query); err != nil {
		return render.Default, false
	}

	deadline := time.Now().Add(timeout)
	var acc []byte
	chunk := make([]byte, 128)
	for len(acc) < maxProbeBytes {
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		fds := []unix.PollFd{{Fd: fd, Events: unix.POLLIN}}
		n, err := unix.Poll(fds, max(int(rem.Milliseconds()), 1))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || n == 0 {
			break
		}
		rev := fds[0].Revents
		if rev&unix.POLLIN == 0 {
			if rev&(unix.POLLNVAL|unix.POLLERR|unix.POLLHUP) != 0 {
				break
			}
			continue
		}
		nr, rerr := unix.Read(int(fd), chunk)
		if nr > 0 {
			acc = append(acc, chunk[:nr]...)
			if c, ok := parseOSC11Reply(acc); ok {
				return c, true
			}
		}
		if rerr != nil && !errors.Is(rerr, unix.EINTR) {
			break
		}
	}
	return render.Default, false
}
