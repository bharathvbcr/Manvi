package devcouncil

import (
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/flags"
)

type testPolicySettings struct {
	reg *flags.Registry
}

func (a testPolicySettings) Posture() (string, error) {
	v, _, err := a.reg.String(flags.HarnessPosture)
	return v, err
}

func (a testPolicySettings) FileMode() (string, string, error) {
	m, origin, err := flags.EffectiveGateMode(a.reg, flags.PolicyFileMode)
	return m, string(origin), err
}

func (a testPolicySettings) CommandMode() (string, string, error) {
	m, origin, err := flags.EffectiveGateMode(a.reg, flags.PolicyCommandMode)
	return m, string(origin), err
}

func (a testPolicySettings) HardRules() (bool, string, error) {
	on, origin, err := flags.EffectiveHardRules(a.reg)
	return on, string(origin), err
}

func (a testPolicySettings) AllowNeighbors() (bool, error) {
	v, _, err := a.reg.Bool(flags.PolicyNeighborScope)
	return v, err
}

func (a testPolicySettings) AllowSameDir() (bool, error) {
	v, _, err := a.reg.Bool(flags.PolicyScopeSameDir)
	return v, err
}

func (a testPolicySettings) GrantsEnabled() (bool, error) {
	v, _, err := a.reg.Bool(flags.GrantsEnabled)
	return v, err
}

func (a testPolicySettings) GrantsAgentEnabled() (bool, error) {
	v, _, err := a.reg.Bool(flags.GrantsAgentEnabled)
	return v, err
}

func (a testPolicySettings) GrantsRequireReason() (bool, error) {
	v, _, err := a.reg.Bool(flags.GrantsRequireReason)
	return v, err
}

func (a testPolicySettings) GrantsAgentMaxTTL() (time.Duration, error) {
	v, _, err := a.reg.Duration(flags.GrantsAgentMaxTTL)
	return v, err
}

func (a testPolicySettings) GrantsHumanMaxTTL() (time.Duration, error) {
	v, _, err := a.reg.Duration(flags.GrantsHumanMaxTTL)
	return v, err
}

func (a testPolicySettings) GrantsAgentCommands() (bool, error) {
	v, _, err := a.reg.Bool(flags.GrantsAgentCommands)
	return v, err
}

func (a testPolicySettings) Weakened() []gate.WeakenedSetting {
	weak := a.reg.Weakened()
	out := make([]gate.WeakenedSetting, 0, len(weak))
	for _, v := range weak {
		out = append(out, gate.WeakenedSetting{
			Key:    v.Key,
			Value:  v.Raw,
			Origin: string(v.Origin),
		})
	}
	return out
}
