"""Multipart and Ray streaming transport for the versioned vLLM adapters."""

import asyncio
import io
import logging

from fastapi import HTTPException, UploadFile
from starlette.responses import JSONResponse, PlainTextResponse, StreamingResponse

from serve._utils.serve_response import (
    build_error,
    error_response,
    error_stream,
    json_safe,
    returned_error_status,
    stream_error_response,
)


def _internal_error(status_code=500):
    return build_error("Transcription processing failed", status_code, "InternalServerError")


async def transcription_results(backend, request_type, audio_data, payload):
    # UploadFile and the HTTP Request must stay out of the Ray object store.
    upload = UploadFile(io.BytesIO(audio_data))
    streaming = False
    try:
        request = request_type(file=upload, **payload)
        handler = await backend._ensure_transcription()
        result = await handler.create_transcription(audio_data, request, None)
        if hasattr(result, "__aiter__"):
            async for chunk in result:
                streaming = True
                yield chunk
        else:
            yield result.model_dump()
        return
    except HTTPException as exc:
        if exc.status_code >= 500:
            logging.exception("Transcription failed")
            error = _internal_error(exc.status_code)
        else:
            error = build_error(str(exc.detail), exc.status_code)
    except ValueError as exc:
        error = build_error(str(exc))
    except Exception:
        logging.exception("Transcription failed")
        error = _internal_error()
    finally:
        await upload.close()

    if streaming:
        async for frame in error_stream(error):
            yield frame
    else:
        yield error


async def transcription_response(backend, request, max_audio_filesize_mb):
    try:
        # Bound materialization before copying the audio into the Ray object store.
        limit = int(max_audio_filesize_mb * 1024 * 1024)
        audio_data = await request.file.read(limit + 1)
    finally:
        await request.file.close()
    if len(audio_data) > limit:
        return error_response("Maximum file size exceeded")
    if not audio_data:
        return error_response("Audio file is empty")

    # vLLM allows extra fields, which can contain additional uploaded files.
    payload = request.model_dump(
        include=set(type(request).model_fields) - {"file"},
        by_alias=True, exclude_unset=True,
    )
    result = None
    try:
        result = backend.options(stream=True).create_transcription.remote(audio_data, payload)
        first = await result.__anext__()
    except asyncio.CancelledError:
        if result is not None:
            result.cancel()
        raise
    except Exception:
        if result is not None:
            result.cancel()
        logging.exception("Failed to initialize transcription response")
        return JSONResponse(_internal_error(), status_code=500)

    # This Ray generator carries either one complete result or native SSE frames.
    if isinstance(first, dict):
        status = returned_error_status(first)
        if status == 200 and request.response_format == "text":
            return PlainTextResponse(first["text"])
        return JSONResponse(json_safe(first), status_code=status)

    failure = stream_error_response(first)
    if failure is not None:
        result.cancel()
        return failure

    async def stream():
        try:
            yield first
            async for chunk in result:
                yield chunk
        except Exception:
            logging.exception("Transcription stream failed")
            async for frame in error_stream(_internal_error()):
                yield frame
        finally:
            result.cancel()

    return StreamingResponse(stream(), media_type="text/event-stream")
