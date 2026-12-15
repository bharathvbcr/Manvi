package main

import (
	"context"
	"os"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// The end-of-turn verification reporter and optional TurnStopping policy seam
// are owned by internal/harnessrun so `manvi` and `manvibench` execute the
// exact same gate code. The types and helpers below are thin wrappers for
// package main callers and tests.

// TurnStoppingPolicy is an alias for harnessrun.TurnStoppingPolicy.
type TurnStoppingPolicy = harnessrun.TurnStoppingPolicy

type pathVerifier = harnessrun.PathVerifier

type sensor struct {
	native  pathVerifier
	log     *session.Log
	flags   *flags.Registry
	policy  TurnStoppingPolicy
	command string
	inner   *harnessrun.Sensor

	// captureTurn and capture mirror the shared sensor's most recent
	// baseline capture (set through its OnCaptureStart hook), so callers in
	// this package can wait on it as they did before the sensor moved.
	captureTurn int
	capture     *baselineCapture
}

// baselineCapture is this package's view of one pre-turn baseline capture:
// done is closed when the capture finishes.
type baselineCapture struct {
	done <-chan struct{}
}

func (s *sensor) shared() *harnessrun.Sensor {
	if s == nil {
		return nil
	}
	if s.inner == nil {
		s.inner = &harnessrun.Sensor{}
	}
	s.inner.Native = s.native
	s.inner.Log = s.log
	s.inner.Flags = s.flags
	s.inner.Policy = s.policy
	s.inner.Command = s.command
	s.inner.OnCaptureStart = func(turn int, done <-chan struct{}) {
		s.captureTurn, s.capture = turn, &baselineCapture{done: done}
	}
	return s.inner
}

const verifyCommandEnv = harnessrun.VerifyCommandEnv

func operatorVerifyCommand() string {
	return harnessrun.OperatorVerifyCommand()
}

// fetchHostsEnv is the only place the documentation-lookup allowlist is read
// from, for the same reason as verifyCommandEnv: a settings file inside the
// repository is a file the agent can write under a relaxed posture.
const fetchHostsEnv = "MANVI_FETCH_HOSTS"

// operatorFetchHosts returns the hosts this harness may reach, comma or
// space separated. Empty means no network access, which is the default.
func operatorFetchHosts() []string {
	raw := os.Getenv(fetchHostsEnv)
	var hosts []string
	for _, field := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	}) {
		if host := strings.TrimSpace(field); host != "" {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

func attachSensor(b *bus.Bus, s *sensor) error {
	if s == nil {
		return nil
	}
	return harnessrun.AttachSensor(b, s.shared())
}

func (s *sensor) check(ctx context.Context, e *agent.TurnStopping) error {
	return s.shared().Check(ctx, e)
}

func (s *sensor) begin(ctx context.Context, e *agent.TurnStarting) error {
	return s.shared().Begin(ctx, e)
}

func (s *sensor) dispatching(ctx context.Context, e *agent.ToolsDispatching) error {
	return s.shared().Dispatching(ctx, e)
}

func (s *sensor) ended(ctx context.Context, e *agent.TurnEnded) error {
	return s.shared().Ended(ctx, e)
}

func (s *sensor) await(ctx context.Context, turn int) (devcouncil.Baseline, error) {
	return s.shared().Await(ctx, turn)
}

func (s *sensor) baselineFor(ctx context.Context, turn int) devcouncil.Baseline {
	return s.shared().BaselineFor(ctx, turn)
}

func postTurnPolicyFromSpec(cfg *harness.PostTurnPolicy, reg *flags.Registry) TurnStoppingPolicy {
	return harnessrun.PostTurnPolicyFromSpec(cfg, reg)
}

func verdictOf(report devcouncil.PathReport) agent.SensorVerdict {
	return harnessrun.VerdictOf(report)
}
