// Package transporttest re-exports the shared deterministic clock from
// github.com/bharathvbcr/DevCouncil/backend/llm/transport/transporttest.
package transporttest

import (
	shared "github.com/bharathvbcr/DevCouncil/backend/llm/transport/transporttest"
)

type Clock = shared.Clock

var NewClock = shared.NewClock
