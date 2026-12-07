package lease

import (
	"context"
	"sync"
	"time"

	"k8s.io/utils/clock"
)

// InMemory keeps leases in this process. It serves deployments with a single
// replica, such as Docker Compose, and tests.
type InMemory struct {
	clock clock.PassiveClock

	mu     sync.Mutex
	leases map[string]*memoryLease
}

type memoryLease struct {
	holder           string
	expiresAt        time.Time
	releaseRequested bool
}

var _ Backend = (*InMemory)(nil)

func NewInMemory() *InMemory {
	return newInMemory(clock.RealClock{})
}

func newInMemory(clk clock.PassiveClock) *InMemory {
	return &InMemory{clock: clk, leases: map[string]*memoryLease{}}
}

func (m *InMemory) Acquire(_ context.Context, key, owner string, ttl time.Duration) (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.clock.Now()
	l, ok := m.leases[key]

	switch {
	case !ok || !l.expiresAt.After(now):
		m.leases[key] = &memoryLease{holder: owner, expiresAt: now.Add(ttl)}
		return State{Acquired: true, Holder: owner, ExpiresAt: now.Add(ttl)}, nil
	case l.holder == owner:
		l.expiresAt = now.Add(ttl)
		return State{Acquired: true, Holder: owner, ExpiresAt: l.expiresAt, ReleaseRequested: l.releaseRequested}, nil
	default:
		return State{Holder: l.holder, ExpiresAt: l.expiresAt, ReleaseRequested: l.releaseRequested}, nil
	}
}

func (m *InMemory) Renew(_ context.Context, key, owner string, ttl time.Duration) (RenewResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.clock.Now()

	l, ok := m.leases[key]
	if !ok || l.holder != owner || !l.expiresAt.After(now) {
		return RenewResult{}, nil
	}

	l.expiresAt = now.Add(ttl)

	return RenewResult{Renewed: true, ReleaseRequested: l.releaseRequested}, nil
}

func (m *InMemory) Release(_ context.Context, key, owner string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	l, ok := m.leases[key]
	if !ok || l.holder != owner {
		return false, nil
	}

	delete(m.leases, key)

	return true, nil
}

func (m *InMemory) RequestRelease(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	l, ok := m.leases[key]
	if !ok || !l.expiresAt.After(m.clock.Now()) {
		return false, nil
	}

	l.releaseRequested = true

	return true, nil
}

// CleanupExpired drops leases that expired more than olderThan ago and returns
// how many it dropped.
func (m *InMemory) CleanupExpired(_ context.Context, olderThan time.Duration) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.clock.Now()
	deleted := 0

	for key, l := range m.leases {
		if !l.expiresAt.Add(olderThan).After(now) {
			delete(m.leases, key)

			deleted++
		}
	}

	return deleted, nil
}
