package budget

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// Stack returns an Authorizer that admits an attempt only when every layer
// does, and reports each attempt's transport result, settlement and retention
// to every layer. It is how a narrower envelope (one review's ceiling) is
// added inside an authority already in force (the process's spend caps or a
// host's budget brokering) without replacing it: neither can be bypassed by
// the other.
//
// Layers are asked in order. When a later layer refuses, every earlier layer's
// reservation is released as not sent, and the refusal is returned.
func Stack(layers ...Authorizer) Authorizer {
	kept := make([]Authorizer, 0, len(layers))
	for _, a := range layers {
		if a != nil {
			kept = append(kept, a)
		}
	}
	return &stacked{layers: kept, ids: make(map[uint64][]uint64)}
}

type stacked struct {
	layers []Authorizer

	mu   sync.Mutex
	next uint64
	ids  map[uint64][]uint64
}

func (s *stacked) Reserve(ctx context.Context, req ReserveRequest) (uint64, error) {
	if len(s.layers) == 0 {
		return 0, errors.New("budget: stacked authorizer has no layers")
	}
	ids := make([]uint64, 0, len(s.layers))
	for i, layer := range s.layers {
		id, err := layer.Reserve(ctx, req)
		if err != nil {
			var release error
			for j := range ids {
				release = errors.Join(release, s.layers[j].TransportResult(ctx, ids[j], transport.AttemptResult{State: transport.AttemptNotSent}, false))
			}
			if release != nil {
				return 0, errors.Join(err, fmt.Errorf("budget: releasing the reservations layer %d's refusal left: %w", i, release))
			}
			return 0, err
		}
		ids = append(ids, id)
	}
	s.mu.Lock()
	s.next++
	id := s.next
	s.ids[id] = ids
	s.mu.Unlock()
	return id, nil
}

// layerIDs is the per-layer attempt IDs of id; done forgets them, for a
// result after which the attempt has nothing more to resolve.
func (s *stacked) layerIDs(id uint64, done bool) ([]uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids, ok := s.ids[id]
	if !ok {
		return nil, fmt.Errorf("budget: no stacked attempt %d", id)
	}
	if done {
		delete(s.ids, id)
	}
	return ids, nil
}

func (s *stacked) TransportResult(ctx context.Context, id uint64, r transport.AttemptResult, refund bool) error {
	ids, err := s.layerIDs(id, r.State != transport.AttemptAccepted)
	if err != nil {
		return err
	}
	for i, layer := range s.layers {
		err = errors.Join(err, layer.TransportResult(ctx, ids[i], r, refund))
	}
	return err
}

// Settle settles the attempt on every layer and returns the first layer's
// settled cost: the outermost authority's figure is the one it charged.
func (s *stacked) Settle(ctx context.Context, req SettleRequest) (int64, error) {
	ids, err := s.layerIDs(req.AttemptID, true)
	if err != nil {
		return 0, err
	}
	var first int64
	for i, layer := range s.layers {
		r := req
		r.AttemptID = ids[i]
		n, lerr := layer.Settle(ctx, r)
		if i == 0 {
			first = n
		}
		err = errors.Join(err, lerr)
	}
	return first, err
}

func (s *stacked) Retain(ctx context.Context, req RetainRequest) error {
	ids, err := s.layerIDs(req.AttemptID, true)
	if err != nil {
		return err
	}
	for i, layer := range s.layers {
		r := req
		r.AttemptID = ids[i]
		err = errors.Join(err, layer.Retain(ctx, r))
	}
	return err
}

// SettledCost is the first layer's that can report one.
func (s *stacked) SettledCost(model string, u llm.Usage) (int64, bool) {
	for _, layer := range s.layers {
		if reporter, ok := layer.(CostReporter); ok {
			return reporter.SettledCost(model, u)
		}
	}
	return 0, false
}

// PricePolicy is the first layer's that has one, as SettledCost is: the outermost
// authority's prices are the ones it charges. A model any layer's policy declines
// has no price. It is nil when no layer has a policy.
func (s *stacked) PricePolicy() PricePolicy {
	var policies []PricePolicy
	for _, layer := range s.layers {
		if pp, ok := layer.(pricePolicyProvider); ok {
			if policy := pp.PricePolicy(); policy != nil {
				policies = append(policies, policy)
			}
		}
	}
	if len(policies) == 0 {
		return nil
	}
	return PricePolicyFunc(func(model string) (Prices, bool) {
		first, ok := policies[0].PriceOf(model)
		for _, policy := range policies[1:] {
			if _, priced := policy.PriceOf(model); !priced {
				ok = false
			}
		}
		if !ok {
			return Prices{}, false
		}
		return first, true
	})
}

// Authority is the Authorizer p meters against: its Authorizer, else its
// Ledger, else nil.
func (p *Provider) Authority() Authorizer { return p.authorizer() }

// EffectivePricePolicy is the PricePolicy p prices with, wherever it is set, or
// nil when p uses the inner provider's own table. A caller that rebuilds p around
// another Authorizer hands it on.
func (p *Provider) EffectivePricePolicy() PricePolicy { return p.pricePolicy() }
