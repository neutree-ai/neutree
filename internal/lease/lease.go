// Package lease provides time-bounded locks shared by the replicas of a
// component. In Kubernetes each lease is a coordination.k8s.io Lease object;
// elsewhere there is a single replica and an in-process backend is enough.
package lease

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// State is the result of Acquire. When Acquired is false, Holder and ExpiresAt
// describe the current holder; both are zero if the lease vanished meanwhile.
// ExpiresAt is the earliest time at which this process could take over.
type State struct {
	Acquired         bool
	Holder           string
	ExpiresAt        time.Time
	ReleaseRequested bool
}

// RenewResult is the result of Renew. Renewed is false when the lease expired
// or another owner holds it: the caller has lost it.
type RenewResult struct {
	Renewed          bool
	ReleaseRequested bool
}

// Held is a live lease as ListHeld reports it.
type Held struct {
	Key       string
	Holder    string
	ExpiresAt time.Time
}

// Group returns the group of key, the part before its last "/", or "" if key
// has no "/". ListHeld finds the leases of a group in one read.
func Group(key string) string {
	i := strings.LastIndex(key, "/")
	if i < 0 {
		return ""
	}

	return key[:i]
}

// Backend stores leases.
//
// A backend must not let another owner take a lease earlier than TTL after the
// start of the holder's last successful Acquire or Renew. Hold relies on this
// to stop the holder in time.
type Backend interface {
	// Acquire takes the lease if it is free or expired. If owner already holds
	// it, Acquire extends it like Renew. Taking over clears a release request.
	Acquire(ctx context.Context, key, owner string, ttl time.Duration) (State, error)
	// Renew extends a live lease held by owner.
	Renew(ctx context.Context, key, owner string, ttl time.Duration) (RenewResult, error)
	// Release deletes the lease if owner holds it, and reports whether it did.
	Release(ctx context.Context, key, owner string) (bool, error)
	// RequestRelease marks a live lease so that its holder sees the request on
	// its next renew. It reports whether there was a live holder to ask.
	RequestRelease(ctx context.Context, key string) (bool, error)
	// ListHeld returns the live leases in group, judged expired as Acquire
	// judges them. The read is consistent: a lease acquired before the call
	// and still live is in the result.
	ListHeld(ctx context.Context, group string) ([]Held, error)
}

// Client holds leases in a Backend.
type Client struct {
	backend Backend
}

func NewClient(backend Backend) *Client {
	return &Client{backend: backend}
}

func (c *Client) Acquire(ctx context.Context, key, owner string, ttl time.Duration) (State, error) {
	if err := checkTTL(ttl); err != nil {
		return State{}, err
	}

	return c.backend.Acquire(ctx, key, owner, ttl)
}

func (c *Client) Renew(ctx context.Context, key, owner string, ttl time.Duration) (RenewResult, error) {
	if err := checkTTL(ttl); err != nil {
		return RenewResult{}, err
	}

	return c.backend.Renew(ctx, key, owner, ttl)
}

func (c *Client) Release(ctx context.Context, key, owner string) (bool, error) {
	return c.backend.Release(ctx, key, owner)
}

func (c *Client) RequestRelease(ctx context.Context, key string) (bool, error) {
	return c.backend.RequestRelease(ctx, key)
}

func (c *Client) ListHeld(ctx context.Context, group string) ([]Held, error) {
	if group == "" {
		return nil, fmt.Errorf("lease group must not be empty")
	}

	return c.backend.ListHeld(ctx, group)
}

func checkTTL(ttl time.Duration) error {
	if ttl < time.Millisecond {
		return fmt.Errorf("lease ttl must be at least 1ms, got %s", ttl)
	}

	return nil
}
