import asyncio
from dataclasses import dataclass, field
from itertools import count
from unittest.mock import AsyncMock, MagicMock, patch

import pytest
import pytest_asyncio
from ray.exceptions import ActorDiedError, ActorUnavailableError
from ray.serve._private.common import (
    DeploymentHandleSource,
    DeploymentID,
    ReplicaID,
    ReplicaQueueLengthInfo,
    RequestMetadata,
)
from ray.serve._private.replica_result import ReplicaResult
from ray.serve._private.request_router.common import PendingRequest
from ray.serve._private.router import AsyncioRouter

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


@pytest_asyncio.fixture
async def routers():
    created = []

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
        replicas = [Replica(ReplicaID(str(i), scheduler._deployment_id)) for i in range(count)]
        before = asyncio.all_tasks()
        scheduler.update_replicas(replicas)
        await asyncio.gather(*(asyncio.all_tasks() - before))
        for replica in replicas:
            replica.deadlines.clear()
        created.append(scheduler)
        return scheduler, replicas, clock

    yield make
    for scheduler in created:
        tasks = list(scheduler._routing_tasks)
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)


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


async def test_valid_cache_needs_no_probe_and_preserves_affinity(routers):
    scheduler, replicas, _ = await routers()
    for replica in replicas:
        scheduler._replica_queue_len_cache.update(replica.replica_id, 2)
    pending = request()
    selected = await scheduler.choose_replicas(replicas, pending)
    assert selected[0][0].replica_id == ring_owner(scheduler, pending)
    assert all(not replica.deadlines for replica in replicas)


@pytest.mark.parametrize("failure", ["timeout", "unavailable", "dead", "error"])
async def test_failed_probe_is_excluded_from_load_and_fallback(routers, failure):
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
    # With two known replicas, load 2 accepts the next request; counting the unknown
    # third replica in the average would incorrectly force fallback.
    for replica in replicas:
        if replica is not failed:
            scheduler._replica_queue_len_cache.update(replica.replica_id, 2)
    with patch.object(scheduler, "_check_load_with_snapshot", wraps=scheduler._check_load_with_snapshot) as check:
        selected = await scheduler.choose_replicas(replicas, pending)
    assert selected[0][0] is not failed
    assert check.call_args.args[1] == {r.replica_id: 2 for r in replicas if r is not failed}
    assert check.call_count == 1


async def test_all_unknown_retries_with_bounded_probe_deadline_and_recovers(routers):
    scheduler, replicas, _ = await routers(count=1)
    replica = replicas[0]
    replica.error = RuntimeError("temporary failure")
    scheduler._replica_queue_len_cache.invalidate_key(replica.replica_id)
    for _ in range(5):
        assert await scheduler.choose_replicas(replicas, request()) == [[]]
    assert replica.deadlines == [0.01, 0.02, 0.04, 0.04, 0.04]
    replica.error = None
    assert await scheduler.choose_replicas(replicas, request()) == [[replica]]
    scheduler._replica_queue_len_cache.invalidate_key(replica.replica_id)
    await scheduler.choose_replicas(replicas, request())
    assert replica.deadlines[-1] == 0.01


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


async def test_new_replica_probe_failure_does_not_route_as_zero(routers):
    scheduler, replicas, _ = await routers(count=1)
    replica = Replica(ReplicaID("new", scheduler._deployment_id), error=RuntimeError("starting"))
    before = asyncio.all_tasks()
    scheduler.update_replicas(replicas + [replica])
    await asyncio.gather(*(asyncio.all_tasks() - before))
    selected = await scheduler.choose_replicas(replicas + [replica], request())
    assert selected == [replicas]


async def test_no_candidates_returns_empty(routers):
    scheduler, _, _ = await routers(count=0)
    assert await scheduler.choose_replicas([], request()) == [[]]


async def test_zero_cache_ttl_uses_successful_probe_in_current_iteration(routers):
    scheduler, replicas, _ = await routers(count=1)
    cache = scheduler._replica_queue_len_cache
    cache._staleness_timeout_s = 0
    cache._get_curr_time_s = lambda: next(ticks)
    ticks = count(100)
    assert await scheduler.choose_replicas(replicas, request()) == [replicas]
    assert replicas[0].deadlines == [0.01]


async def test_all_failed_probes_enable_ray_routing_backoff(routers):
    scheduler, replicas, _ = await routers(count=1)
    replicas[0].error = RuntimeError("unavailable")
    scheduler._replica_queue_len_cache.invalidate_key(replicas[0].replica_id)

    class BackoffObserved(Exception):
        pass

    retrying = scheduler._choose_replicas_with_backoff(request())
    with patch("ray.serve._private.request_router.request_router.asyncio.sleep", AsyncMock(side_effect=BackoffObserved)) as sleep:
        with pytest.raises(BackoffObserved):
            async with asyncio.timeout(0.2):
                async for candidates in retrying:
                    assert not candidates
    sleep.assert_awaited_once_with(scheduler.initial_backoff_s)


async def test_cancelled_request_stops_routing_after_all_probes_fail(routers):
    scheduler, replicas, _ = await routers(count=1)
    replica = replicas[0]
    replica.error = RuntimeError("probe unavailable")
    scheduler._replica_queue_len_cache.invalidate_key(replica.replica_id)
    choosing = asyncio.create_task(scheduler._choose_replica_for_request(request()))
    async with asyncio.timeout(1):
        while len(replica.deadlines) < 2:
            await asyncio.sleep(0)
    choosing.cancel()
    with pytest.raises(asyncio.CancelledError):
        await choosing
    async with asyncio.timeout(1):
        while scheduler.num_pending_requests or scheduler.curr_num_routing_tasks:
            await asyncio.sleep(0.01)
    probes = len(replica.deadlines)
    await asyncio.sleep(0.05)
    assert len(replica.deadlines) == probes


def sending_router(scheduler, strict):
    router = AsyncioRouter.__new__(AsyncioRouter)
    router._request_router = scheduler
    router._metrics_manager = MagicMock()
    router._enable_strict_max_ongoing_requests = strict
    router._event_loop = asyncio.get_running_loop()
    return router


@pytest.mark.parametrize("strict", [False, True])
async def test_ray_completion_decrements_cache_once(routers, strict):
    scheduler, replicas, _ = await routers(count=1, use_cache=strict)
    replica = replicas[0]
    replica.is_cross_language = False
    scheduler._replica_queue_len_cache.update(replica.replica_id, 1)
    callbacks = []
    result = MagicMock(spec=ReplicaResult)
    result.add_done_callback.side_effect = callbacks.append
    result.get_rejection_response = AsyncMock(return_value=ReplicaQueueLengthInfo(True, 2))
    replica.try_send_request = MagicMock(return_value=result)
    pending = request()
    pending.resolved = True
    router = sending_router(scheduler, strict)
    assert await router._route_and_send_request_once(pending, "response", False) is result
    assert scheduler._replica_queue_len_cache.get(replica.replica_id) == (2 if strict else replica.load)
    for callback in callbacks:
        await asyncio.to_thread(callback, None)
    await asyncio.sleep(0)
    assert scheduler._replica_queue_len_cache.get(replica.replica_id) == (1 if strict else replica.load)


async def test_ray_rejected_attempt_keeps_reported_queue_length(routers):
    scheduler, replicas, _ = await routers(count=1)
    replica = replicas[0]
    replica.is_cross_language = False
    callbacks = []
    result = MagicMock(spec=ReplicaResult)
    result.add_done_callback.side_effect = callbacks.append
    result.get_rejection_response = AsyncMock(return_value=ReplicaQueueLengthInfo(False, 2))
    replica.try_send_request = MagicMock(return_value=result)
    pending = request()
    pending.resolved = True
    router = sending_router(scheduler, True)
    assert await router._route_and_send_request_once(pending, "response", False) is None
    for callback in callbacks:
        await asyncio.to_thread(callback, None)
    await asyncio.sleep(0)
    assert scheduler._replica_queue_len_cache.get(replica.replica_id) == 2
