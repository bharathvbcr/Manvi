package budget

import (
	"errors"
	"fmt"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// ErrLeaseCapExceeded reports that a local attempt reservation would exceed
// the broker-assigned per-lease remaining balance. It wraps ErrExhausted so
// callers checking errors.Is(err, budget.ErrExhausted) handle both uniformly.
var ErrLeaseCapExceeded = fmt.Errorf("lease spend cap: %w", ErrExhausted)

// LeaseCap enforces an in-memory per-lease spend ceiling matching the remaining
// balance reported by an STS token broker. Unlike a file-backed Ledger, it is
// scoped to the active credential lease and halts further attempts as soon as
// local reservations reach the broker-assigned limit.
type LeaseCap struct {
	mu       sync.Mutex
	limit    int64
	spent    int64
	retained int64
	nextID   uint64
	inFlight map[uint64]int64
}

// NewLeaseCap returns a per-lease cap for limitNanoUSD. A non-positive limit
// admits zero attempts.
func NewLeaseCap(limitNanoUSD int64) *LeaseCap {
	if limitNanoUSD < 0 {
		limitNanoUSD = 0
	}
	return &LeaseCap{
		limit:    limitNanoUSD,
		inFlight: map[uint64]int64{},
	}
}

// Limit returns the lease cap in nano-USD.
func (c *LeaseCap) Limit() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.limit
}

// Committed returns the sum of settled, retained, and in-flight nano-USD.
func (c *LeaseCap) Committed() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.committedLocked()
}

// Remaining returns the unreserved balance left under this lease cap.
func (c *LeaseCap) Remaining() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remainingLocked()
}

func (c *LeaseCap) committedLocked() int64 {
	total := c.spent + c.retained
	for _, amt := range c.inFlight {
		total += amt
	}
	return total
}

func (c *LeaseCap) remainingLocked() int64 {
	rem := c.limit - c.committedLocked()
	if rem < 0 {
		return 0
	}
	return rem
}

func (c *LeaseCap) reserve(amount int64) (uint64, error) {
	if amount <= 0 {
		return 0, fmt.Errorf("budget: lease reservation %d must be positive", amount)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	rem := c.remainingLocked()
	if amount > rem {
		return 0, fmt.Errorf("%w: need %s, lease remaining %s of %s",
			ErrLeaseCapExceeded, USD(amount), USD(rem), USD(c.limit))
	}
	c.nextID++
	id := c.nextID
	c.inFlight[id] = amount
	return id, nil
}

func (c *LeaseCap) release(id uint64) {
	if id == 0 {
		return
	}
	c.mu.Lock()
	delete(c.inFlight, id)
	c.mu.Unlock()
}

func (c *LeaseCap) transportResult(id uint64, r transport.AttemptResult, unbilled bool) {
	if id == 0 {
		return
	}
	if r.State == transport.AttemptNotSent || unbilled {
		c.release(id)
	}
}

func (c *LeaseCap) settle(id uint64, charge int64) {
	if id == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.inFlight[id]; !ok {
		return
	}
	delete(c.inFlight, id)
	if charge > 0 {
		c.spent += charge
	}
}

func (c *LeaseCap) retain(id uint64) {
	c.retainAt(id, -1)
}

func (c *LeaseCap) retainAt(id uint64, bound int64) {
	if id == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	amt, ok := c.inFlight[id]
	if !ok {
		return
	}
	delete(c.inFlight, id)
	if bound > 0 && bound < amt {
		c.retained += bound
	} else {
		c.retained += amt
	}
}

// IsLeaseCapExceeded reports whether err was caused by a LeaseCap refusal.
func IsLeaseCapExceeded(err error) bool {
	return errors.Is(err, ErrLeaseCapExceeded)
}
