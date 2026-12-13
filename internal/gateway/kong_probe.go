package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"

	"github.com/kong/go-kong/kong"
	"github.com/pkg/errors"
	"go.openly.dev/pointy"
)

const (
	// ProbeConsumerUsername is the Kong consumer alert probes authenticate as.
	ProbeConsumerUsername = "neutree-alert-probe"
	// ProbeACLGroup is allowed on every endpoint route, so the probe consumer
	// reaches every endpoint without holding per-endpoint groups. It lacks the
	// nt: prefix, so API key ACL sync never touches it.
	ProbeACLGroup = "neutree-alert-probe"
	// UnmeteredConsumerTag makes the neutree plugins leave a consumer's
	// requests out of usage records, billing and AI traces. Must match
	// UNMETERED_TAG in the neutree-ai-gateway and neutree-ai-statistics plugins.
	UnmeteredConsumerTag = "neutree-unmetered"
)

// NewProbeKey returns a random credential for the probe consumer.
func NewProbeKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}

	return "probe_" + hex.EncodeToString(b), nil
}

// syncProbeConsumer makes the probe consumer exist with k.probeKey as its only
// credential. Each leader brings its own key, so a former leader's key stops working.
func (k *Kong) syncProbeConsumer() error {
	ctx := context.Background()

	consumer, err := k.kongClient.Consumers.Get(ctx, pointy.String(ProbeConsumerUsername))

	switch {
	case isResourceNotFoundError(err):
		consumer, err = k.kongClient.Consumers.Create(ctx, &kong.Consumer{
			Username: pointy.String(ProbeConsumerUsername),
			Tags:     []*string{pointy.String(UnmeteredConsumerTag)},
		})
		if err != nil {
			return errors.Wrap(err, "failed to create the probe consumer")
		}
	case err != nil:
		return errors.Wrap(err, "failed to get the probe consumer")
	case !slices.ContainsFunc(consumer.Tags, ptrEquals(UnmeteredConsumerTag)):
		consumer.Tags = append(consumer.Tags, pointy.String(UnmeteredConsumerTag))

		if consumer, err = k.kongClient.Consumers.Update(ctx, consumer); err != nil {
			return errors.Wrap(err, "failed to tag the probe consumer")
		}
	}

	keyAuths, _, err := k.kongClient.KeyAuths.ListForConsumer(ctx, consumer.ID, nil)
	if err != nil {
		return errors.Wrap(err, "failed to list the probe consumer credentials")
	}

	isProbeKey := func(a *kong.KeyAuth) bool { return ptrEquals(k.probeKey)(a.Key) }

	for _, keyAuth := range keyAuths {
		if isProbeKey(keyAuth) {
			continue
		}

		if err := k.kongClient.KeyAuths.Delete(ctx, consumer.ID, keyAuth.ID); err != nil {
			return errors.Wrap(err, "failed to delete a stale probe credential")
		}
	}

	if !slices.ContainsFunc(keyAuths, isProbeKey) {
		if _, err := k.kongClient.KeyAuths.Create(ctx, consumer.ID, &kong.KeyAuth{Key: pointy.String(k.probeKey)}); err != nil {
			return errors.Wrap(err, "failed to create the probe credential")
		}
	}

	groups, _, err := k.kongClient.ACLs.ListForConsumer(ctx, consumer.ID, nil)
	if err != nil {
		return errors.Wrap(err, "failed to list the probe consumer ACL groups")
	}

	if !slices.ContainsFunc(groups, func(g *kong.ACLGroup) bool { return ptrEquals(ProbeACLGroup)(g.Group) }) {
		if _, err := k.kongClient.ACLs.Create(ctx, consumer.ID, &kong.ACLGroup{Group: pointy.String(ProbeACLGroup)}); err != nil {
			return errors.Wrap(err, "failed to add the probe consumer ACL group")
		}
	}

	return nil
}

func ptrEquals(want string) func(*string) bool {
	return func(s *string) bool { return s != nil && *s == want }
}
