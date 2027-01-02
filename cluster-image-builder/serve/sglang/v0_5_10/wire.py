"""SGLang adapter for the shared Serve response boundary.

SGLang's serving handlers expect an HTTP request object and classify their own
failures: ``handle_request`` converts HTTPException, ValueError and any other
exception into an ORJSONResponse with a status and an error body. The wrapper
therefore passes the result through and does not re-derive statuses or bodies.
It supplies the request shim and turns a cancelled Ray call into the disconnect
signals SGLang acts on.
"""

import asyncio
from typing import Coroutine, Dict, Set

from starlette.responses import StreamingResponse


class _RawRequest:
    """Minimal stand-in for FastAPI Request used when invoking SGLang's
    OpenAIServingBase from a Ray actor where no live HTTP request exists.

    SGLang polls ``is_disconnected()`` to abort a request that is queued or not
    streaming, so the flag must follow the Ray call that replaces the client.
    """

    headers: Dict[str, str] = {}

    def __init__(self):
        self.disconnected = False

    async def is_disconnected(self) -> bool:
        """Report whether the caller is gone."""
        return self.disconnected


# The event loop keeps only weak references to tasks.
_detached_tasks: Set[asyncio.Task] = set()


def _detach(coro: Coroutine) -> asyncio.Task:
    """Run a coroutine that must outlive the cancelled request."""
    task = asyncio.create_task(coro)
    _detached_tasks.add(task)
    task.add_done_callback(_detached_tasks.discard)
    return task


def abort_stream(response: StreamingResponse) -> None:
    """Abort the engine request behind a stream that nobody reads to the end.

    SGLang attaches the abort to ``response.background``, which Starlette runs
    after a disconnect. No Starlette response is served here, so run it directly.
    """
    if response.background is not None:
        _detach(response.background())


async def _abort_late_stream(task: asyncio.Task) -> None:
    """Abort a stream that started after its caller was already gone."""
    result = await task
    if isinstance(result, StreamingResponse):
        abort_stream(result)


async def _handle_request(get_handler, request_type, payload):
    """Invoke SGLang's serving handler with the request model.

    ``handle_request`` is the engine's public entry point: it owns validation
    and native error classification, so delegating to it keeps statuses and
    bodies native instead of re-deriving them here.
    """
    raw_request = _RawRequest()
    task = _detach(get_handler().handle_request(request_type(**payload), raw_request))
    try:
        # Cancelling the handler would also stop the code that aborts the engine
        # request. Let it run on, notice the disconnect and abort.
        return await asyncio.shield(task)
    except asyncio.CancelledError:
        raw_request.disconnected = True
        _detach(_abort_late_stream(task))
        raise
