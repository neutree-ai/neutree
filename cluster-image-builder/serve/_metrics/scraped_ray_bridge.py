"""Export the metrics page of an engine process through Ray's metric API."""

import asyncio
import logging
import os
from typing import Iterable, List, Tuple

import aiohttp
from prometheus_client.parser import text_string_to_metric_families

from serve._metrics.sglang_ray_bridge import PromToRayBridge

logger = logging.getLogger("ray.serve")


class _Families:
    """The families of the last scrape, in the shape of a registry."""

    def __init__(self) -> None:
        self.families: List = []

    def collect(self) -> Iterable:
        return self.families


class ScrapedPromToRayBridge(PromToRayBridge):
    def __init__(
        self,
        session: aiohttp.ClientSession,
        url: str,
        prefix_allowlist: Tuple[str, ...],
        interval_s: float = 5.0,
    ) -> None:
        super().__init__(prefix_allowlist, interval_s, registry=_Families())
        self._session = session
        self._url = url
        if self._extra_tags:
            # The same labels NeutreeRayStatLogger adds for the in-process engines.
            self._extra_tags["engine"] = os.environ.get("ENGINE_NAME", "unknown")
            self._extra_tags["engine_version"] = os.environ.get("ENGINE_VERSION", "unknown")
            self._extra_tag_keys = tuple(self._extra_tags)

    async def run(self) -> None:
        while True:
            try:
                await self.scrape()
                self._tick()
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                logger.warning("engine metrics scrape failed: %r", exc)
            await asyncio.sleep(self.interval)

    async def scrape(self) -> None:
        headers = {"Accept": "text/plain"}
        async with self._session.get(self._url, headers=headers, timeout=aiohttp.ClientTimeout(total=10)) as resp:
            resp.raise_for_status()
            text = await resp.text()
        families = list(text_string_to_metric_families(text))
        for family in families:
            family.samples = [
                sample._replace(labels={k: v for k, v in sample.labels.items() if k not in self._extra_tags})
                for sample in family.samples
            ]
        self.registry.families = families
