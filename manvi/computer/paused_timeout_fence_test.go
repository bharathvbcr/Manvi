package computer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// busyTrackingDesktop mirrors the native broker's session.pending / session_busy
// contract: an Observe that times out on the client side leaves pending set
// until Control("pause") fences the session and increments its epoch.
type busyTrackingDesktop struct {
	*testDesktop

	mu             sync.Mutex
	initialPause   bool
	blockNextObs   bool
	pending        bool
	pauseCalls     int
	failNextPause  error
	sessionBusyErr int
}

func (d *busyTrackingDesktop) Focus(ctx context.Context, s Session) (Session, error) {
	d.mu.Lock()
	busy := d.pending
	d.mu.Unlock()
	if busy {
		d.mu.Lock()
		d.sessionBusyErr++
		d.mu.Unlock()
		return s, &BrokerError{Code: "session_busy", Delivery: "not_sent", Message: "A native operation is already in progress for this session"}
	}
	return d.testDesktop.Focus(ctx, s)
}

func (d *busyTrackingDesktop) Observe(ctx context.Context, s Session) (Observation, error) {
	d.mu.Lock()
	if d.pending {
		d.sessionBusyErr++
		d.mu.Unlock()
		return Observation{}, &BrokerError{Code: "session_busy", Delivery: "not_sent", Message: "A native operation is already in progress for this session"}
	}
	if d.initialPause {
		d.initialPause = false
		d.mu.Unlock()
		return Observation{}, &BrokerError{Code: "external_interaction", Delivery: "not_sent", Message: "external interaction"}
	}
	if d.blockNextObs {
		d.blockNextObs = false
		d.pending = true
		d.mu.Unlock()
		<-ctx.Done()
		return Observation{}, ctx.Err()
	}
	d.mu.Unlock()
	return d.testDesktop.Observe(ctx, s)
}

func (d *busyTrackingDesktop) Control(ctx context.Context, s Session, op string) (Session, error) {
	if op == "pause" {
		d.mu.Lock()
		d.pauseCalls++
		fail := d.failNextPause
		if fail == nil {
			d.pending = false
		}
		d.mu.Unlock()
		if fail != nil {
			return s, fail
		}
	}
	return d.testDesktop.Control(ctx, s, op)
}

func (d *busyTrackingDesktop) Resume(ctx context.Context, s Session, obsID string) (Session, error) {
	d.mu.Lock()
	busy := d.pending
	d.mu.Unlock()
	if busy {
		d.mu.Lock()
		d.sessionBusyErr++
		d.mu.Unlock()
		return s, &BrokerError{Code: "session_busy", Delivery: "not_sent", Message: "A native operation is already in progress for this session"}
	}
	return d.testDesktop.Resume(ctx, s, obsID)
}

func (d *busyTrackingDesktop) stats() (pauses int, pending bool, busyErrs int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pauseCalls, d.pending, d.sessionBusyErr
}

func TestPausedControlTimeoutFencesBrokerAndAllowsRetry(t *testing.T) {
	for _, kind := range []string{"resume", "refresh"} {
		t.Run(kind, func(t *testing.T) {
			orig := runnerWorkTimeout
			runnerWorkTimeout = 50 * time.Millisecond
			t.Cleanup(func() { runnerWorkTimeout = orig })

			opts, base := runFixture(t, false)
			d := &busyTrackingDesktop{
				testDesktop:  base,
				initialPause: true,
				blockNextObs: true,
			}
			opts.Desktop = d

			refused := make(chan Record, 4)
			refreshed := make(chan Observation, 4)
			opts.OnRecord = func(r Record) error {
				if r.Kind == "control_refused" {
					select {
					case refused <- r:
					default:
					}
				}
				if r.Kind == "observation" && r.Stage == "refresh" && r.Observation != nil {
					select {
					case refreshed <- *r.Observation:
					default:
					}
				}
				return nil
			}

			ctx := safetyContext(t)
			run, err := StartRun(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}

			paused := waitPhase(t, ctx, run, workflow.Paused)
			preEpoch := paused.Epoch
			pausesBefore, _, _ := d.stats()

			if err := run.Send(ctx, Control{Kind: kind, Epoch: preEpoch}); err != nil {
				t.Fatalf("initial %s control rejected: %v", kind, err)
			}

			var rec Record
			select {
			case rec = <-refused:
			case <-ctx.Done():
				t.Fatalf("timed out waiting for control_refused after %s timeout", kind)
			}
			if !strings.Contains(rec.Reason, context.DeadlineExceeded.Error()) {
				t.Fatalf("control_refused reason = %q, want %q", rec.Reason, context.DeadlineExceeded)
			}

			pausesAfter, stillPending, busyErrs := d.stats()
			if pausesAfter <= pausesBefore {
				t.Fatalf("runner did not fence broker with Control(\"pause\") after %s timeout (pauses %d -> %d)", kind, pausesBefore, pausesAfter)
			}
			if stillPending {
				t.Fatalf("broker session.pending remained set after %s timeout", kind)
			}
			if busyErrs != 0 {
				t.Fatalf("unexpected session_busy errors before retry: %d", busyErrs)
			}

			afterFence := run.Snapshot()
			if afterFence.Phase != workflow.Paused {
				t.Fatalf("phase after timeout fence = %s, want %s", afterFence.Phase, workflow.Paused)
			}
			if afterFence.Epoch <= preEpoch {
				t.Fatalf("published epoch did not advance after pause fence: got %d, pre-fence %d", afterFence.Epoch, preEpoch)
			}

			// Stale epoch is refused with ErrStaleControlEpoch.
			if err := run.Send(ctx, Control{Kind: kind, Epoch: preEpoch}); !errors.Is(err, ErrStaleControlEpoch) {
				t.Fatalf("retry with stale epoch returned %v, want ErrStaleControlEpoch", err)
			}

			// Immediate retry on the published post-fence epoch succeeds without session_busy.
			if kind == "refresh" {
				if err := run.Send(ctx, Control{Kind: "refresh", Epoch: afterFence.Epoch}); err != nil {
					t.Fatalf("retry refresh on new epoch failed: %v", err)
				}
				select {
				case obs := <-refreshed:
					if obs.Epoch != afterFence.Epoch {
						t.Fatalf("refreshed observation epoch = %d, want %d", obs.Epoch, afterFence.Epoch)
					}
				case <-ctx.Done():
					t.Fatal("timed out waiting for retried refresh observation")
				}
			}

			if err := run.Send(ctx, Control{Kind: "resume", Epoch: afterFence.Epoch}); err != nil {
				t.Fatalf("resume on new epoch failed: %v", err)
			}
			result, err := run.Wait(ctx)
			if err != nil || result.State.Phase != workflow.Completed {
				t.Fatalf("run after retry: phase=%s err=%v", result.State.Phase, err)
			}
			if _, _, busyErrs := d.stats(); busyErrs != 0 {
				t.Fatalf("encountered %d session_busy errors during retry", busyErrs)
			}
		})
	}
}

func TestPausedControlTimeoutFenceFailureFailsClosed(t *testing.T) {
	orig := runnerWorkTimeout
	runnerWorkTimeout = 50 * time.Millisecond
	t.Cleanup(func() { runnerWorkTimeout = orig })

	opts, base := runFixture(t, false)
	d := &busyTrackingDesktop{
		testDesktop:  base,
		initialPause: true,
		blockNextObs: true,
	}
	opts.Desktop = d

	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}

	paused := waitPhase(t, ctx, run, workflow.Paused)
	fenceErr := errors.New("broker pause fence failed")
	d.mu.Lock()
	d.failNextPause = fenceErr
	d.mu.Unlock()

	if err := run.Send(ctx, Control{Kind: "refresh", Epoch: paused.Epoch}); err != nil {
		t.Fatalf("refresh control rejected: %v", err)
	}

	result, err := run.Wait(ctx)
	if !errors.Is(err, fenceErr) {
		t.Fatalf("run error = %v, want %v", err, fenceErr)
	}
	if result.State.Phase != workflow.Failed {
		t.Fatalf("run phase = %s, want %s", result.State.Phase, workflow.Failed)
	}
}

func TestRunnerWorkTimeoutExceedsBrokerHelperTimeout(t *testing.T) {
	brokerPath := filepath.Join("..", "..", "native", "crates", "manvi-desktop", "src", "broker.rs")
	raw, err := os.ReadFile(brokerPath) // #nosec G304 -- constant repository path in test
	if err != nil {
		t.Fatalf("read broker.rs: %v", err)
	}
	re := regexp.MustCompile(`const\s+HELPER_TIMEOUT\s*:\s*Duration\s*=\s*Duration::from_secs\((\d+)\);`)
	match := re.FindSubmatch(raw)
	if len(match) != 2 {
		t.Fatalf("could not parse HELPER_TIMEOUT from %s", brokerPath)
	}
	secs, err := strconv.Atoi(string(match[1]))
	if err != nil {
		t.Fatalf("parse HELPER_TIMEOUT seconds %q: %v", match[1], err)
	}
	helperTimeout := time.Duration(secs) * time.Second
	if runnerWorkTimeout <= helperTimeout {
		t.Fatalf("runnerWorkTimeout (%v) must be strictly greater than broker HELPER_TIMEOUT (%v)", runnerWorkTimeout, helperTimeout)
	}
	if runnerWorkTimeout-helperTimeout < 2*time.Second {
		t.Fatalf("runnerWorkTimeout (%v) must exceed broker HELPER_TIMEOUT (%v) by at least 2s", runnerWorkTimeout, helperTimeout)
	}
}
