import asyncio
from dataclasses import dataclass, field
from itertools import count

import pytest
from ray.exceptions import ActorDiedError, ActorUnavailableError
from ray.serve._private.common import (
    DeploymentHandleSource,
    DeploymentID,
    ReplicaID,
    RequestMetadata,
)
from ray.serve._private.request_router.common import PendingRequest

from chwbl_scheduler import ConsistentHashReplicaScheduler


pytestmark = pytest.mark.asyncio


@dataclass
class Replica:
    replica_id: ReplicaID
    load: int = 0
    max_ongoing_requests: int = 100
    error: Exception = None
    gate: asyncio.Event = None
    deadlines: list = field(default_factory=list)

    async def get_queue_len(self, *, deadline_s):
        self.deadlines.append(deadline_s)
        if self.gate is not None:
            await self.gate.wait()
        if self.error is not None:
            raise self.error
        return self.load


def request(key="shared", internal_id="request"):
    return PendingRequest(
        args=[{"messages": [{"role": "user", "content": key}]}],
        kwargs={},
        metadata=RequestMetadata(request_id=internal_id, internal_request_id=internal_id),
    )


def ring_owner(scheduler, pending_request):
    key = scheduler._extract_cache_key(
        pending_request.args, pending_request.metadata.request_id
    )
    point, _ = scheduler._search(scheduler._hash(key))
    return scheduler._hash_to_replica_id[point]


@pytest.fixture
def routers():
    async def make(count=3, *, use_cache=True):
        clock = [0.0]
        scheduler = ConsistentHashReplicaScheduler(
            deployment_id=DeploymentID("backend", "test"),
            handle_source=DeploymentHandleSource.UNKNOWN,
            use_replica_queue_len_cache=use_cache,
            get_curr_time_s=lambda: clock[0],
        )
        scheduler.queue_len_response_deadline_s = 0.01
        scheduler.max_queue_len_response_deadline_s = 0.04
        replicas = [
            Replica(ReplicaID(str(i), scheduler._deployment_id)) for i in range(count)
        ]
        scheduler.update_replicas(replicas)
        async with asyncio.timeout(1):
            while any(
                scheduler.replica_queue_len_cache.get(r.replica_id) is None
                for r in replicas
            ):
                await asyncio.sleep(0)
        for replica in replicas:
            replica.deadlines.clear()
        return scheduler, replicas, clock

    return make


@pytest.mark.parametrize("expired", [False, True])
async def test_unknown_load_is_probed_before_hash_decision(routers, expired):
    scheduler, replicas, clock = await routers()
    pending = request()
    owner = ring_owner(scheduler, pending)
    for replica in replicas:
        replica.load = 8 if replica.replica_id == owner else 1
        scheduler._replica_queue_len_cache.update(replica.replica_id, replica.load)
    if expired:
        clock[0] = 11
        for replica in replicas:
            if replica.replica_id != owner:
                scheduler._replica_queue_len_cache.update(replica.replica_id, replica.load)
    else:
        scheduler._replica_queue_len_cache.invalidate_key(owner)

    selected = await scheduler.choose_replicas(replicas, pending)

    assert selected[0][0].replica_id != owner
    assert next(r for r in replicas if r.replica_id == owner).deadlines == [0.01]
    assert all(not r.deadlines for r in replicas if r.replica_id != owner)


@pytest.mark.parametrize("use_cache", [True, False])
async def test_affinity_respects_ray_cache_setting(routers, use_cache):
    scheduler, replicas, _ = await routers(use_cache=use_cache)
    pending = request()
    owner = ring_owner(scheduler, pending)
    for replica in replicas:
        scheduler.replica_queue_len_cache.update(replica.replica_id, 2)
        replica.load = 8 if replica.replica_id == owner else 1
    selected = await scheduler.choose_replicas(replicas, pending)
    assert (selected[0][0].replica_id == owner) == use_cache
    assert all(bool(replica.deadlines) != use_cache for replica in replicas)


@pytest.mark.parametrize("failure", ["timeout", "unavailable", "dead", "error"])
async def test_failed_owner_is_excluded_from_fallback(routers, failure):
    scheduler, replicas, _ = await routers()
    pending = request()
    failed = next(r for r in replicas if r.replica_id == ring_owner(scheduler, pending))
    scheduler._replica_queue_len_cache.invalidate_key(failed.replica_id)
    if failure == "timeout":
        failed.gate = asyncio.Event()
    else:
        failed.error = {
            "unavailable": ActorUnavailableError("network unavailable", None),
            "dead": ActorDiedError(),
            "error": RuntimeError("queue probe failed"),
        }[failure]
    # With two idle replicas the threshold is below one, forcing fallback.
    selected = await scheduler.choose_replicas(replicas, pending)
    assert selected[0][0] is not failed
    assert (failed.replica_id in scheduler.curr_replicas) == (failure != "dead")


async def test_failed_replica_does_not_lower_the_load_threshold(routers):
    scheduler, replicas, _ = await routers()
    pending = request()
    owner = ring_owner(scheduler, pending)
    available, failed = [r for r in replicas if r.replica_id != owner]
    cache = scheduler.replica_queue_len_cache
    cache.update(owner, 3)
    cache.update(available.replica_id, 2)
    cache.invalidate_key(failed.replica_id)
    failed.error = RuntimeError("unavailable")
    # The correct threshold is 3.75. Counting the failed replica yields 2.5
    # and would fall back to the owner instead of selecting the lighter replica.
    assert await scheduler.choose_replicas(replicas, pending) == [[available]]


async def test_failed_probe_skips_only_the_current_round(routers):
    scheduler, replicas, _ = await routers(count=1)
    replica = replicas[0]
    replica.error = RuntimeError("temporary failure")
    scheduler._replica_queue_len_cache.invalidate_key(replica.replica_id)
    pending = request()
    assert await scheduler.choose_replicas(replicas, pending) == [[]]
    assert pending.routing_context.should_backoff
    assert replica.deadlines == [0.01]
    replica.error = None
    assert await scheduler.choose_replicas(replicas, pending) == [[replica]]
    assert replica.deadlines == [0.01, 0.01]


async def test_failed_probe_excluded_even_if_another_request_refreshes_cache(routers):
    scheduler, replicas, _ = await routers(count=1)
    replica = replicas[0]
    replica.gate = asyncio.Event()
    replica.error = RuntimeError("probe failed")
    scheduler._replica_queue_len_cache.invalidate_key(replica.replica_id)
    choosing = asyncio.create_task(scheduler.choose_replicas(replicas, request()))
    async with asyncio.timeout(1):
        while not replica.deadlines:
            await asyncio.sleep(0)
    scheduler.replica_queue_len_cache.update(replica.replica_id, 1)
    replica.gate.set()
    assert await choosing == [[]]
    assert await scheduler.choose_replicas(replicas, request()) == [replicas]


async def test_full_candidate_allows_ray_to_back_off(routers):
    scheduler, replicas, _ = await routers(count=1)
    replica = replicas[0]
    scheduler.replica_queue_len_cache.update(
        replica.replica_id, replica.max_ongoing_requests
    )
    pending = request()
    assert await scheduler.choose_replicas(replicas, pending) == [replicas]
    assert pending.routing_context.should_backoff


async def test_probe_removal_rechecks_ring_after_await(routers):
    scheduler, replicas, _ = await routers(count=1)
    replica = replicas[0]
    replica.gate = asyncio.Event()
    scheduler._replica_queue_len_cache.invalidate_key(replica.replica_id)
    choosing = asyncio.create_task(scheduler.choose_replicas(replicas, request()))
    async with asyncio.timeout(1):
        while not replica.deadlines:
            await asyncio.sleep(0)
    scheduler.update_replicas([])
    replica.gate.set()
    assert await choosing == [[]]


async def test_new_replica_is_not_idle_when_warmup_and_probe_fail(routers):
    scheduler, _, _ = await routers(count=0)
    replica = Replica(
        ReplicaID("new", scheduler._deployment_id), error=RuntimeError("starting")
    )
    scheduler.update_replicas([replica])
    assert await scheduler.choose_replicas([replica], request()) == [[]]
    assert len(replica.deadlines) == 2


async def test_zero_cache_ttl_uses_successful_probe_in_current_iteration(routers):
    scheduler, replicas, _ = await routers(count=1)
    cache = scheduler._replica_queue_len_cache
    cache._staleness_timeout_s = 0
    ticks = count(100)
    cache._get_curr_time_s = lambda: next(ticks)
    assert await scheduler.choose_replicas(replicas, request()) == [replicas]
    assert replicas[0].deadlines == [0.01]
