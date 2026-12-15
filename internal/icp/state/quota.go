package state

import (
	"errors"
	"iter"
	"sync/atomic"

	"github.com/neutree-ai/neutree/internal/icp/event"
)

// The dimensions belong to the configured rule. A wildcard quota is shared
// across every endpoint matching the rule, just like the usage ledger.
type QuotaBucket struct {
	KeyID    string `json:"key_id,omitempty"`
	OwnerID  string `json:"owner_id,omitempty"`
	Model    string `json:"model,omitempty"`
	Type     string `json:"type,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
}

func (k *APIKey) QuotaBuckets() iter.Seq[QuotaBucket] {
	return func(yield func(QuotaBucket) bool) {
		perModel := false

		for _, rule := range k.AllowedModels {
			if rule.TokenLimit != nil {
				perModel = true

				if !yield(QuotaBucket{KeyID: k.ID, Model: rule.Model, Type: rule.Type, Endpoint: rule.EndpointName}) {
					return
				}
			}
		}

		if !perModel && k.TokenQuota != nil && k.TokenQuota.Limit > 0 {
			if !yield(QuotaBucket{KeyID: k.ID}) {
				return
			}
		}

		if k.GroupTokenPool && k.OwnerID != "" {
			yield(QuotaBucket{OwnerID: k.OwnerID})
		}
	}
}

type QuotaTable map[QuotaBucket]*atomic.Int64

func (s *Store) Balances() QuotaTable {
	if p := s.quota.Load(); p != nil {
		return *p
	}

	return nil
}

const QuotaReplace event.Kind = "quota.snapshot"

func QuotaSnapshotEvent(levels map[QuotaBucket]int64) event.Event {
	return event.Event{Kind: QuotaReplace, Value: levels}
}

func (s *Store) ApplyQuota(e event.Event) error {
	levels, ok := e.Value.(map[QuotaBucket]int64)
	if e.Kind != QuotaReplace || !ok {
		return errors.New("expected quota snapshot")
	}

	next := make(QuotaTable, len(levels))

	for bucket, level := range levels {
		v := new(atomic.Int64)
		v.Store(level)
		next[bucket] = v
	}

	s.quota.Store(&next)

	return nil
}
