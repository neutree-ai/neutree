import asyncio
import sys
from types import SimpleNamespace
from unittest.mock import AsyncMock, patch

import pytest


# Limit Ray placeholders to the import so other tests see their original modules.
with patch.dict(sys.modules, {
    "ray.serve._private.common": SimpleNamespace(ReplicaID=str),
    "ray.serve._private.constants": SimpleNamespace(SERVE_LOGGER_NAME="serve"),
    "ray.serve._private.request_router.common": SimpleNamespace(PendingRequest=object),
    "ray.serve._private.request_router.request_router": SimpleNamespace(RequestRouter=object),
    "ray.serve._private.request_router.replica_wrapper": SimpleNamespace(RunningReplica=object),
}):
    from chwbl_scheduler import ConsistentHashReplicaScheduler


@pytest.fixture
def scheduler():
    policy = ConsistentHashReplicaScheduler()
    policy._use_replica_queue_len_cache = True
    policy.replica_queue_len_cache = {}
    policy._replicas = {key: SimpleNamespace(replica_id=key) for key in "abc"}
    # The request hash wraps to a, followed by b and c.
    policy._sorted_hashes = [10, 20, 30]
    policy._hash_to_replica_id = {10: "a", 20: "b", 30: "c"}
    return policy


@pytest.mark.parametrize(
    "cached,probed,expected",
    [
        ({"a": 0, "b": 0, "c": 0}, {}, "a"),
        ({"b": 0, "c": 0}, {"a": 2}, "b"),
        ({"b": 0, "c": 0}, {"a": None}, "b"),
        # Counting c in the average would lower the threshold from 3.75 to
        # 2.5, causing a fallback to a instead of accepting b.
        ({"a": 3, "b": 2}, {"c": None}, "b"),
        ({}, {"a": None, "b": None, "c": None}, None),
    ],
)
def test_choose_replicas(scheduler, cached, probed, expected):
    replicas = scheduler._replicas
    scheduler.replica_queue_len_cache.update(cached)
    scheduler._probe_queue_lens = AsyncMock(
        return_value=[(replicas[key], load) for key, load in probed.items()]
    )
    pending = SimpleNamespace(
        args=[{"messages": [{"role": "user", "content": "hello"}]}],
        metadata=SimpleNamespace(request_id="request"),
        routing_context=SimpleNamespace(should_backoff=False),
    )

    result = asyncio.run(scheduler.choose_replicas(list(replicas.values()), pending))

    assert result == ([[]] if expected is None else [[replicas[expected]]])
    if probed:
        scheduler._probe_queue_lens.assert_awaited_once_with(
            [replicas[key] for key in probed], backoff_index=0
        )
    else:
        scheduler._probe_queue_lens.assert_not_awaited()
    assert pending.routing_context.should_backoff


@pytest.mark.parametrize("use_cache", [True, False])
def test_snapshot_excludes_failed_and_removed_replicas(scheduler, use_cache):
    a, b, c = scheduler._replicas.values()
    scheduler._use_replica_queue_len_cache = use_cache
    if not use_cache:
        scheduler.replica_queue_len_cache.update(a=1, b=1, c=1)

    async def probe(replicas, backoff_index):
        assert replicas == [a, b, c]
        # Another request refreshes a while this round's probe fails.
        scheduler.replica_queue_len_cache["a"] = 1
        scheduler._replicas.pop("b")
        scheduler._remove_replica_from_ring("b")
        return [(c, 0), (a, None), (b, 1)]

    scheduler._probe_queue_lens = probe
    assert asyncio.run(scheduler._create_load_snapshot([a, b, c])) == {"c": 0}


@pytest.mark.parametrize(
    "limit,expected",
    [
        (0, "system:help|user_0:first"),
        (1, "system:help|user_0:first"),
        (2, "system:help|user_0:first|user_1:second"),
    ],
)
def test_cache_key_uses_system_and_first_user_messages(limit, expected):
    scheduler = ConsistentHashReplicaScheduler()
    scheduler.initialize_state(max_user_messages_for_cache=limit)
    payload = {"messages": [
        {"role": "system", "content": "help"},
        {"role": "user", "content": "first"},
        {"role": "assistant", "content": "reply"},
        {"role": "user", "content": "second"},
        {"role": "user", "content": "third"},
    ]}
    assert scheduler._extract_cache_key((payload,), "id") == expected


@pytest.mark.parametrize(
    "payload,expected",
    [
        (None, "id"),
        ([], "id"),
        ({"messages": None}, "id"),
        ("text", "text"),
        ({"messages": []}, "{'messages': []}"),
        (
            {"messages": [None, {"role": "system"}, {"role": "user", "content": "hi"}]},
            "user_0:hi",
        ),
    ],
)
def test_cache_key_fallbacks(payload, expected):
    scheduler = ConsistentHashReplicaScheduler()
    assert scheduler._extract_cache_key(payload, "id") == expected
