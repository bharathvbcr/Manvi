package computer

import (
	"context"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// headlessDesktop stands in for the desktop of a run whose steps never touch
// one. It moves the control epoch, so a pause fences the run as a broker's would,
// and refuses everything that would need a screen.
type headlessDesktop struct{}

func (headlessDesktop) refuse() error {
	return &BrokerError{Code: "unsupported", Delivery: "not_sent", Message: "this run has no desktop"}
}

func (d headlessDesktop) Observe(context.Context, Session) (Observation, error) {
	return Observation{}, d.refuse()
}

func (d headlessDesktop) Resolve(context.Context, Session, string, Selector) (Node, error) {
	return Node{}, d.refuse()
}

func (d headlessDesktop) Act(_ context.Context, _ Session, a Action) (Receipt, error) {
	return Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, d.refuse()
}

func (d headlessDesktop) Approve(context.Context, Session, Action) (string, error) {
	return "", d.refuse()
}

func (headlessDesktop) Control(_ context.Context, s Session, _ string) (Session, error) {
	s.Epoch++
	return s, nil
}

func (headlessDesktop) Resume(_ context.Context, s Session, _ string) (Session, error) {
	s.Epoch++
	return s, nil
}

func (d headlessDesktop) HumanAct(_ context.Context, _ Session, a Action) (Receipt, error) {
	return Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, d.refuse()
}

func isHeadless(d Desktop) bool {
	_, ok := d.(headlessDesktop)
	return ok
}

// workTimeout bounds one launched command. A step that no broker serves has a
// timeout of its own, which this has to outlast: ending it early would turn a
// request that was still allowed to take its time into an unknown outcome.
func workTimeout(opts RunOptions, command workflow.Command) time.Duration {
	const margin = 5 * time.Second
	switch {
	case command.Kind == "run_script" && opts.ScriptRunner != nil:
		return opts.ScriptRunner.timeout() + margin
	case command.Kind == "act" && workflow.IsOffDesktopStepKind(command.Step.Kind):
		millis := 0
		if command.Step.HTTP != nil {
			millis = command.Step.HTTP.TimeoutMillis
		} else if command.Step.Script != nil {
			millis = command.Step.Script.TimeoutMillis
		}
		return stepTimeout(millis, opts.OffDesktop) + margin
	}
	return runnerWorkTimeout
}
