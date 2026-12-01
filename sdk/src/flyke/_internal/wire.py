"""Conversion between the flyke.worker.v1 protojson shapes and runtime values.

Used by the executor (``python -m flyke exec``) that the Go worker agent
drives: the agent passes assignments through as protojson and gets commands
and failures back in the same shape, so it never decodes user payloads.
"""

from __future__ import annotations

import base64
import json
from datetime import UTC, datetime
from typing import Any

from .codec import dumps
from .replay import Command, Failure, HistoryEvent

ENCODING = "json/plain"


def encode_payload(value: bytes) -> dict[str, str]:
    return {"encoding": ENCODING, "data": base64.b64encode(value).decode()}


def decode_payload(p: dict[str, Any] | None) -> Any:
    if not p or not p.get("data"):
        return None
    enc = p.get("encoding") or ENCODING
    if enc != ENCODING:
        raise ValueError(f"unsupported payload encoding {enc!r}")
    return json.loads(base64.b64decode(p["data"]))


def parse_time(s: str | None) -> datetime:
    if not s:
        return datetime.fromtimestamp(0, UTC)
    return datetime.fromisoformat(s.replace("Z", "+00:00"))


def failure_to_wire(f: Failure) -> dict[str, Any]:
    return {
        "type": f.type,
        "mro": f.mro,
        "message": f.message,
        "stack": f.stack,
        "nonRetryable": f.non_retryable,
    }


def failure_from_wire(d: dict[str, Any] | None) -> Failure | None:
    if not d:
        return None
    return Failure(
        type=d.get("type", ""),
        message=d.get("message", ""),
        mro=list(d.get("mro", [])),
        stack=d.get("stack", ""),
        non_retryable=bool(d.get("nonRetryable", False)),
    )


def _event_type(enum_name: str) -> str:
    # EVENT_TYPE_TASK_COMPLETED -> TaskCompleted
    parts = enum_name.removeprefix("EVENT_TYPE_").split("_")
    return "".join(p.capitalize() for p in parts)


def history_from_wire(events: list[dict[str, Any]]) -> list[HistoryEvent]:
    return [
        HistoryEvent(
            id=int(e.get("id", 0)),
            type=_event_type(e.get("type", "")),
            time=parse_time(e.get("time")),
            ref=int(e.get("ref", 0)),
            name=e.get("name", ""),
            payload=decode_payload(e.get("payload")),
            failure=failure_from_wire(e.get("failure")),
        )
        for e in events
    ]


def command_to_wire(c: Command) -> dict[str, Any]:
    out: dict[str, Any] = {"ref": c.ref}
    if c.kind == "ScheduleTask":
        out["scheduleTask"] = {
            "name": c.name,
            "args": encode_payload(dumps(c.payload)),
            "idempotencyKey": c.idempotency_key,
        }
    elif c.kind == "StartTimer":
        out["startTimer"] = {"durationMs": c.duration_ms}
    elif c.kind == "WaitEvent":
        out["waitEvent"] = {
            "name": c.name,
            "where": encode_payload(dumps(c.where or {})),
            "timeoutMs": c.duration_ms,
        }
    elif c.kind == "EmitEvent":
        out["emitEvent"] = {"name": c.name, "payload": encode_payload(dumps(c.payload or {}))}
    elif c.kind == "CompleteRun":
        out["completeRun"] = {"result": encode_payload(dumps(c.payload))}
    elif c.kind == "FailRun":
        assert c.failure is not None
        out["failRun"] = {"failure": failure_to_wire(c.failure)}
    else:
        raise ValueError(f"unknown command kind {c.kind}")
    return out
