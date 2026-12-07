// Package lease provides time-bounded locks shared by neutree-api replicas.
// Leases live in the database and are reached through the api.lease_* RPCs of
// PostgREST; the database clock decides when a lease expires.
package lease

import (
	"fmt"
	"time"

	"github.com/pkg/errors"
)

// Caller calls a PostgREST RPC. storage.Storage implements it.
type Caller interface {
	CallDatabaseFunction(name string, params map[string]interface{}, result interface{}) error
}

// State is the result of Acquire. When Acquired is false, Holder and ExpiresAt
// describe the current holder; both are zero if the lease vanished meanwhile.
type State struct {
	Acquired         bool      `json:"acquired"`
	Holder           string    `json:"holder"`
	ExpiresAt        time.Time `json:"expires_at"`
	ReleaseRequested bool      `json:"release_requested"`
}

// RenewResult is the result of Renew. Renewed is false when the lease expired
// or another owner holds it: the caller has lost it.
type RenewResult struct {
	Renewed          bool      `json:"renewed"`
	ExpiresAt        time.Time `json:"expires_at"`
	ReleaseRequested bool      `json:"release_requested"`
}

// Client wraps the lease RPCs.
type Client struct {
	caller Caller
}

func NewClient(caller Caller) *Client {
	return &Client{caller: caller}
}

// Acquire takes the lease if it is free or expired. If owner already holds it,
// Acquire extends it like Renew.
func (c *Client) Acquire(key, owner string, ttl time.Duration) (State, error) {
	if err := checkTTL(ttl); err != nil {
		return State{}, err
	}

	var rows []State
	if err := c.caller.CallDatabaseFunction("lease_acquire", map[string]interface{}{
		"p_key":    key,
		"p_owner":  owner,
		"p_ttl_ms": ttl.Milliseconds(),
	}, &rows); err != nil {
		return State{}, errors.Wrapf(err, "failed to acquire lease %s", key)
	}

	if len(rows) == 0 {
		return State{}, nil
	}

	return rows[0], nil
}

// Renew extends a live lease held by owner.
func (c *Client) Renew(key, owner string, ttl time.Duration) (RenewResult, error) {
	if err := checkTTL(ttl); err != nil {
		return RenewResult{}, err
	}

	var rows []RenewResult
	if err := c.caller.CallDatabaseFunction("lease_renew", map[string]interface{}{
		"p_key":    key,
		"p_owner":  owner,
		"p_ttl_ms": ttl.Milliseconds(),
	}, &rows); err != nil {
		return RenewResult{}, errors.Wrapf(err, "failed to renew lease %s", key)
	}

	if len(rows) == 0 {
		return RenewResult{}, nil
	}

	return rows[0], nil
}

// Release deletes the lease if owner holds it, and reports whether it did.
func (c *Client) Release(key, owner string) (bool, error) {
	var released bool
	if err := c.caller.CallDatabaseFunction("lease_release", map[string]interface{}{
		"p_key":   key,
		"p_owner": owner,
	}, &released); err != nil {
		return false, errors.Wrapf(err, "failed to release lease %s", key)
	}

	return released, nil
}

// RequestRelease marks a live lease so that its holder sees the request on its
// next renew. It reports whether there was a live holder to ask.
func (c *Client) RequestRelease(key string) (bool, error) {
	var requested bool
	if err := c.caller.CallDatabaseFunction("lease_request_release", map[string]interface{}{
		"p_key": key,
	}, &requested); err != nil {
		return false, errors.Wrapf(err, "failed to request release of lease %s", key)
	}

	return requested, nil
}

func checkTTL(ttl time.Duration) error {
	if ttl < time.Millisecond {
		return fmt.Errorf("lease ttl must be at least 1ms, got %s", ttl)
	}

	return nil
}
