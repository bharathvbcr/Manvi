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

// probeBackground sends an OSC 11 query to out and polls in up to timeout for
// an rgb:rrrr/gggg/bbbb response. It must only be called while in is in raw
// mode and before input.Reader begins reading from in.
func probeBackground(in, out *os.File, timeout time.Duration) (render.Color, bool) {
	if in == nil || out == nil || timeout <= 0 {
		return render.Default, false
	}
	rawFd := in.Fd()
	if rawFd > math.MaxInt32 {
		return render.Default, false
	}
	fd := int32(rawFd)

	// Verify poll(2) works on this descriptor before emitting the query so we
	// never risk blocking on an unpollable device.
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
	const maxProbeBytes = 512

	for len(acc) < maxProbeBytes {
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		ms := int(rem.Milliseconds())
		if ms < 1 {
			ms = 1
		}
		fds := []unix.PollFd{{Fd: fd, Events: unix.POLLIN}}
		n, err := unix.Poll(fds, ms)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			break
		}
		if n == 0 {
			break
		}
		if fds[0].Revents&(unix.POLLNVAL|unix.POLLERR|unix.POLLHUP) != 0 && fds[0].Revents&unix.POLLIN == 0 {
			break
		}
		if fds[0].Revents&unix.POLLIN == 0 {
			continue
		}
		nr, rerr := unix.Read(int(fd), chunk)
		if nr > 0 {
			acc = append(acc, chunk[:nr]...)
			if c, ok := parseOSC11Reply(acc); ok {
				return c, true
			}
		}
		if rerr != nil {
			if errors.Is(rerr, unix.EINTR) {
				continue
			}
			break
		}
	}

	return render.Default, false
}
