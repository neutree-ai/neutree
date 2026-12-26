package gateway

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kong/go-kong/kong"
	"github.com/pkg/errors"
	"go.openly.dev/pointy"
)

// BenchmarkIdentity is the gateway credential of one benchmark. It reaches one
// endpoint only, and its requests are not metered.
type BenchmarkIdentity struct {
	BenchmarkID int
	Workspace   string
	Endpoint    string
	Key         string
	// TTL counts from the creation of the key; later syncs do not extend it.
	TTL time.Duration
}

func benchmarkConsumerName(benchmarkID int) string {
	return "neutree-benchmark-" + strconv.Itoa(benchmarkID)
}

// SyncBenchmarkIdentity creates what is missing. The key comes last, so it
// never works before the consumer is unmetered and limited to its endpoint.
func (k *Kong) SyncBenchmarkIdentity(identity *BenchmarkIdentity) error {
	ctx := context.Background()
	name := benchmarkConsumerName(identity.BenchmarkID)

	if identity.Key == "" || identity.TTL < time.Second {
		return errors.Errorf("%s needs a key and a TTL", name)
	}

	consumer, err := k.kongClient.Consumers.Get(ctx, &name)

	switch {
	case isResourceNotFoundError(err):
		consumer, err = k.kongClient.Consumers.Create(ctx, &kong.Consumer{
			Username: &name,
			Tags:     []*string{pointy.String(UnmeteredConsumerTag)},
		})
		if err != nil {
			return errors.Wrapf(err, "failed to create consumer %s", name)
		}
	case err != nil:
		return errors.Wrapf(err, "failed to get consumer %s", name)
	case !slices.ContainsFunc(consumer.Tags, func(tag *string) bool { return tag != nil && *tag == UnmeteredConsumerTag }):
		consumer.Tags = append(consumer.Tags, pointy.String(UnmeteredConsumerTag))

		if consumer, err = k.kongClient.Consumers.Update(ctx, consumer); err != nil {
			return errors.Wrapf(err, "failed to tag consumer %s", name)
		}
	}

	groups, _, err := k.kongClient.ACLs.ListForConsumer(ctx, consumer.ID, nil)
	if err != nil {
		return errors.Wrapf(err, "failed to list the ACL groups of %s", name)
	}

	missing, _ := diffNeutreeACLGroups(groups, []string{
		BuildNeutreeACLGroup(identity.Workspace, ACLResourceEndpoint, identity.Endpoint),
	})

	for _, group := range missing {
		if _, err := k.kongClient.ACLs.Create(ctx, consumer.ID, &kong.ACLGroup{Group: pointy.String(group)}); err != nil {
			return errors.Wrapf(err, "failed to add an ACL group to %s", name)
		}
	}

	keyAuths, _, err := k.kongClient.KeyAuths.ListForConsumer(ctx, consumer.ID, nil)
	if err != nil {
		return errors.Wrapf(err, "failed to list the keys of %s", name)
	}

	if slices.ContainsFunc(keyAuths, func(keyAuth *kong.KeyAuth) bool { return keyAuth.Key != nil && *keyAuth.Key == identity.Key }) {
		return nil
	}

	if _, err := k.kongClient.KeyAuths.Create(ctx, consumer.ID, &kong.KeyAuth{
		Key: &identity.Key,
		TTL: pointy.Int(int(identity.TTL.Seconds())),
	}); err != nil {
		// Kong quotes the key when it reports a conflict.
		return errors.Errorf("failed to add the key of %s: %s", name, strings.ReplaceAll(err.Error(), identity.Key, "[redacted]"))
	}

	return nil
}

// DeleteBenchmarkIdentity removes the consumer and with it the key. Deleting
// an identity that does not exist succeeds.
func (k *Kong) DeleteBenchmarkIdentity(benchmarkID int) error {
	name := benchmarkConsumerName(benchmarkID)

	err := k.kongClient.Consumers.Delete(context.Background(), &name)
	if err != nil && !isResourceNotFoundError(err) {
		return errors.Wrapf(err, "failed to delete consumer %s", name)
	}

	return nil
}
