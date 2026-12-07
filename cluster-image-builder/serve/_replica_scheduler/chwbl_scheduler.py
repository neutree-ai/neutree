import hashlib
import logging
import bisect
from typing import Dict, List, Set, Tuple, Optional

from ray.serve._private.common import ReplicaID
from ray.serve._private.constants import SERVE_LOGGER_NAME
from ray.serve._private.request_router.common import (
    PendingRequest,
)
from ray.serve._private.request_router.request_router import RequestRouter
from ray.serve._private.request_router.replica_wrapper import RunningReplica

logger = logging.getLogger(SERVE_LOGGER_NAME)


class ConsistentHashReplicaScheduler(RequestRouter):
    """A scheduler that routes requests using consistent hashing with bounded loads.

    This scheduler ensures that similar payloads are routed to the same replica
    while maintaining load balance and minimizing disruption when replicas are added or removed.

    The implementation uses Consistent Hashing with Bounded Loads (CHWBL) to balance
    between consistent routing and load distribution.
    """

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)

        # Consistent hashing settings (defaults, overridden by initialize_state)
        self._virtual_nodes = 100
        self._load_factor = 1.25

        # Cache key extraction settings for chat completions
        self._max_user_messages_for_cache = 2

        # Hash ring data structures
        self._hash_to_replica_id: Dict[int, ReplicaID] = {}  # Maps hash points to replica IDs
        self._sorted_hashes: List[int] = []  # Sorted list of hash points for binary search

        self._load_probe_backoff_index = 0

    def initialize_state(
        self,
        virtual_nodes_per_replica: int = 100,
        load_factor: float = 1.25,
        max_user_messages_for_cache: int = 2,
    ):
        """Initialize custom scheduler state from request_router_kwargs."""
        self._virtual_nodes = virtual_nodes_per_replica
        self._load_factor = load_factor
        self._max_user_messages_for_cache = max_user_messages_for_cache

        logger.info(
            f"Initialized ConsistentHashReplicaScheduler with "
            f"{virtual_nodes_per_replica} virtual nodes per replica, "
            f"load factor of {load_factor}, "
            f"max_user_messages_for_cache={max_user_messages_for_cache}"
        )

    async def _create_load_snapshot(
        self, candidate_replicas: List[RunningReplica]
    ) -> Dict[ReplicaID, int]:
        """Probe unknown loads before taking a snapshot of live candidates."""
        missing = [
            replica for replica in candidate_replicas
            if replica.replica_id in self._replicas
            and self._replica_queue_len_cache.get(replica.replica_id) is None
        ]
        probed = {}
        if missing:
            probed = {
                replica.replica_id: load
                for replica, load in await self._probe_queue_lens(
                    missing, self._load_probe_backoff_index
                )
            }
            if any(load is not None for load in probed.values()):
                self._load_probe_backoff_index = 0
            elif (
                self.queue_len_response_deadline_s > 0
                and self.queue_len_response_deadline_s * 2**self._load_probe_backoff_index
                < self.max_queue_len_response_deadline_s
            ):
                self._load_probe_backoff_index += 1

        # Probing yields to replica updates, so neither the candidates nor the ring
        # captured before the RPC can be assumed to still be current.
        ring_ids = set(self._hash_to_replica_id.values())
        snapshot = {}
        for replica in candidate_replicas:
            replica_id = replica.replica_id
            if replica_id not in self._replicas or replica_id not in ring_ids:
                continue
            load = self._replica_queue_len_cache.get(replica_id)
            if load is None:
                # A successful RPC is usable in this iteration even with cache TTL 0.
                load = probed.get(replica_id)
            if load is not None:
                snapshot[replica_id] = load
        return snapshot

    async def choose_replicas(
        self,
        candidate_replicas: List[RunningReplica],
        pending_request: Optional[PendingRequest] = None,
    ) -> List[List[RunningReplica]]:
        """Choose a replica based on consistent hashing with bounded load."""
        if not candidate_replicas:
            logger.warning("No candidate replicas available for consistent hash scheduling")
            return [[]]

        if pending_request is None:
            return [candidate_replicas]

        load_snapshot = await self._create_load_snapshot(candidate_replicas)
        if not load_snapshot:
            # CHWBL has no locality ranks to try before Ray's retry backoff.
            pending_request.routing_context.should_backoff = True
            return [[]]
        candidate_map = {
            replica_id: self._replicas[replica_id] for replica_id in load_snapshot
        }

        # Extract the payload from the PendingRequest
        payload = pending_request.args
        request_id = pending_request.metadata.request_id

        # Extract cache key for OpenAI-compatible chat completions
        cache_key = self._extract_cache_key(payload, request_id)

        # Calculate a hash of the cache key
        payload_hash = self._hash(cache_key)

        # Find initial replica using consistent hashing
        replica_hash, replica_idx = self._search(payload_hash)
        initial_replica_id = self._hash_to_replica_id[replica_hash]

        logger.debug(
            f"CHWBL: Initial lookup for payload hash {payload_hash} -> "
            f"replica {initial_replica_id}"
        )

        # Start from the initial replica and check load constraints
        checked_replica_ids: Set[ReplicaID] = set()
        default_replica_id = None
        current_idx = replica_idx
        while len(checked_replica_ids) < len(candidate_map):
            current_hash = self._sorted_hashes[current_idx]
            current_replica_id = self._hash_to_replica_id[current_hash]

            # Skip duplicate replica IDs (from virtual nodes) and non-candidates
            if current_replica_id in checked_replica_ids or current_replica_id not in candidate_map:
                current_idx = (current_idx + 1) % len(self._sorted_hashes)
                continue

            checked_replica_ids.add(current_replica_id)

            if default_replica_id is None:
                default_replica_id = current_replica_id

            # Check if this replica meets the load constraints using snapshot
            if self._check_load_with_snapshot(current_replica_id, load_snapshot):
                logger.info(
                    f"CHWBL: Selected replica {current_replica_id} after checking "
                    f"{len(checked_replica_ids)} replicas for payload hash {payload_hash}, "
                    f"snapshot_load={load_snapshot[current_replica_id]}"
                )
                return [[candidate_map[current_replica_id]]]

            # Move to next replica
            current_idx = (current_idx + 1) % len(self._sorted_hashes)

        # All replicas overloaded, fallback to first candidate on ring to preserve affinity
        fallback_id = default_replica_id
        logger.warning(
            f"CHWBL: Using fallback replica {fallback_id} "
            f"as no replica met load factor for payload hash {payload_hash}, "
            f"snapshot_load={load_snapshot[fallback_id]}"
        )
        return [[candidate_map[fallback_id]]]

    def _check_load_with_snapshot(
        self, replica_id: ReplicaID, load_snapshot: Dict[ReplicaID, int]
    ) -> bool:
        """Check if the replica meets the load constraints using a load snapshot.

        Args:
            replica_id: The replica to check
            load_snapshot: Pre-captured snapshot of all replica loads

        Returns:
            True if the replica can accept the request, False otherwise
        """
        load = load_snapshot[replica_id]

        # Calculate average load across all replicas using snapshot
        total_load = sum(load_snapshot.values())
        avg_load = (total_load + 1) / len(load_snapshot)  # +1 for the current request

        # Apply load factor threshold
        threshold = avg_load * self._load_factor

        logger.debug(
            f"CHWBL: Replica {replica_id} load={load}, "
            f"total_load={total_load}, avg_load={avg_load:.2f}, threshold={threshold:.2f}"
        )

        # Check if this replica is under the threshold (including the current request)
        return (load + 1) <= threshold

    def _hash(self, key: str) -> int:
        """Hash a key to an integer value."""
        hash_obj = hashlib.md5(key.encode())
        return int(hash_obj.hexdigest()[:16], 16)

    def _search(self, key_hash: int) -> Tuple[int, int]:
        """Find the hash point and its index on the ring for a given key hash."""
        idx = bisect.bisect_left(self._sorted_hashes, key_hash)
        if idx >= len(self._sorted_hashes):
            idx = 0
        return self._sorted_hashes[idx], idx

    def _add_replica_to_ring(self, replica_id: ReplicaID):
        """Add a replica to the hash ring with virtual nodes."""
        replica_id_str = str(replica_id)
        for i in range(self._virtual_nodes):
            virtual_node_key = f"{replica_id_str}:{i}"
            hash_val = self._hash(virtual_node_key)
            self._hash_to_replica_id[hash_val] = replica_id
            bisect.insort(self._sorted_hashes, hash_val)
        logger.debug(f"Added replica {replica_id} to hash ring with {self._virtual_nodes} virtual nodes")

    def _remove_replica_from_ring(self, replica_id: ReplicaID):
        """Remove a replica from the hash ring."""
        hash_points_to_remove = [
            hash_val for hash_val, rid in self._hash_to_replica_id.items()
            if rid == replica_id
        ]
        for hash_val in hash_points_to_remove:
            del self._hash_to_replica_id[hash_val]
            idx = bisect.bisect_left(self._sorted_hashes, hash_val)
            if idx < len(self._sorted_hashes) and self._sorted_hashes[idx] == hash_val:
                self._sorted_hashes.pop(idx)
        logger.debug(f"Removed replica {replica_id} from hash ring")

    def update_replicas(self, replicas: List[RunningReplica]):
        """Update the list of available replicas and maintain hash ring."""
        # Track which replicas are no longer present
        old_replica_ids = set(self._replicas.keys())
        new_replica_ids = {r.replica_id for r in replicas}

        # Remove replicas that are no longer present from hash ring
        for replica_id in old_replica_ids - new_replica_ids:
            self._remove_replica_from_ring(replica_id)

        # Add new replicas to hash ring
        for replica in replicas:
            if replica.replica_id not in self._replicas:
                self._add_replica_to_ring(replica.replica_id)

        # Call parent's update_replicas to handle the rest
        super().update_replicas(replicas)

        logger.info(
            f"ConsistentHashScheduler: Updated replicas. Total: {len(self._replicas)}, "
            f"Hash ring size: {len(self._sorted_hashes)}"
        )

    def on_replica_actor_died(self, replica_id: ReplicaID):
        """Handle a replica that has died."""
        # Remove from hash ring
        self._remove_replica_from_ring(replica_id)
        # Call parent's handler
        super().on_replica_actor_died(replica_id)
        logger.warning(
            f"ConsistentHashScheduler: Replica {replica_id} died. "
            f"Remaining: {len(self._replicas)}"
        )

    def _extract_cache_key(self, payload, request_id: str) -> str:
        """Extract cache key from OpenAI-compatible chat completions payload.

        For chat completions, we want to hash based on:
        1. System prompt (if present)
        2. First N user messages (configurable)

        This ensures that similar conversation contexts are routed to the same replica.
        """
        if not payload:
            logger.info(f"No payload found, using request_id: {request_id}")
            return str(request_id)

        try:
            # Handle different payload formats (args could be tuple, list, or dict)
            if isinstance(payload, (tuple, list)) and len(payload) > 0:
                request_data = payload[0]
            elif isinstance(payload, dict):
                request_data = payload
            else:
                return str(payload)

            cache_components = []
            messages = request_data.get('messages', [])
            system_prompt = None
            user_messages = []

            for msg in messages:
                if isinstance(msg, dict):
                    role = msg.get('role', '')
                    content = msg.get('content', '')

                    if role == 'system':
                        system_prompt = content
                    elif role == 'user':
                        user_messages.append(content)
                        if len(user_messages) >= self._max_user_messages_for_cache:
                            break

            if system_prompt:
                cache_components.append(f"system:{system_prompt}")

            for i, user_msg in enumerate(user_messages):
                cache_components.append(f"user_{i}:{user_msg}")

            if cache_components:
                cache_key = "|".join(cache_components)
                logger.debug(f"Extracted cache key: {cache_key[:100]}...")
                return cache_key
            else:
                logger.info(f"No chat completions format detected, using payload string")
                return str(payload)

        except Exception as e:
            logger.warning(f"Error extracting cache key from payload: {e}, using request_id")
            return str(request_id)
