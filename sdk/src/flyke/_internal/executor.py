"""``python -m flyke exec``: runs work items on behalf of the Go worker agent.

The worker agent (``flyke worker join``) is part of the ``flyke`` binary. It
speaks the control-plane protocol, and starts this process to run the user's
Python code. They exchange one JSON object per line:

agent → executor (stdin)
    {"op": "run", "id": <lease>, "root": <code dir>, "worker": <name>, "assignment": {protojson}}
    {"op": "cancel", "id": <lease>}
    {"op": "secret", "req": <n>, "found": bool, "value": str, "sensitive": bool, "error": str}

executor → agent (the file descriptor given with ``--fd``)
    {"op": "hello", "runtime": "python/3.12", "version": <sdk version>, "protocol": 1}
    {"op": "log", "id": <lease>, "level", "message", "fields": <json str>, "stream"}
    {"op": "secret", "id": <lease>, "req": <n>, "key": <key>}
    {"op": "done", "id": <lease>, "commands": [...]}   a step's new commands (protojson)
    {"op": "done", "id": <lease>, "result": <json str>} a task's result
    {"op": "done", "id": <lease>, "failure": {...}}     a step or task failure (protojson)
    {"op": "done", "id": <lease>, "cancelled": true}    the agent cancelled the item

This pipe is a private detail of the built-in agent, not a Flyke contract:
the control plane never sees it, and other workers (see docs/protocol.md,
"Writing your own worker") speak flyke.worker.v1 directly and may run code
however they like.

Each item runs in its own thread with its own event loop, so blocking user
code does not hold up other items. The agent does the I/O (bundles, secrets,
log shipping, redaction); this process only runs code. It exits when stdin
closes.
"""

from __future__ import annotations

import asyncio
import concurrent.futures
import io
import itertools
import json
import os
import signal
import sys
import threading
from collections.abc import Callable
from datetime import UTC, datetime
from typing import Any, BinaryIO

from .. import __version__
from .codec import dumps
from .context import RunContext
from .execute import execute_task
from .loader import load
from .manifest import RUNTIME
from .replay import Failure, replay_step
from .wire import command_to_wire, decode_payload, failure_to_wire, history_from_wire, parse_time

PROTOCOL = 1
SECRET_TIMEOUT = 30.0


class _Item:
    def __init__(self, lease: str, assignment: dict[str, Any], root: str, worker: str):
        self.id, self.a, self.root, self.worker = lease, assignment, root, worker
        self.lock = threading.Lock()
        self.cancelled = False
        self.loop: asyncio.AbstractEventLoop | None = None
        self.task: asyncio.Task | None = None

    def cancel(self) -> None:
        with self.lock:
            self.cancelled = True
            if self.loop is not None and self.task is not None and not self.loop.is_closed():
                self.loop.call_soon_threadsafe(self.task.cancel)


class Executor:
    def __init__(self, out: BinaryIO):
        self._out = out
        self._out_lock = threading.Lock()
        self._items: dict[str, _Item] = {}
        self._secrets: dict[str, list[Any]] = {}
        self._secrets_lock = threading.Lock()
        self._req = itertools.count(1)

    # --------------------------------------------------------------- I/O ----

    def send(self, msg: dict[str, Any]) -> None:
        line = json.dumps(msg, separators=(",", ":"), default=str).encode() + b"\n"
        with self._out_lock:
            self._out.write(line)
            self._out.flush()

    def serve(self, inp: BinaryIO) -> None:
        self.send({"op": "hello", "runtime": RUNTIME, "version": __version__, "protocol": PROTOCOL})
        for raw in inp:
            if not raw.strip():
                continue
            msg = json.loads(raw)
            op = msg.get("op")
            if op == "run":
                item = _Item(
                    msg["id"],
                    msg.get("assignment") or {},
                    msg.get("root", ""),
                    msg.get("worker", ""),
                )
                self._items[item.id] = item
                threading.Thread(
                    target=self._run, args=(item,), name=f"flyke-exec-{item.id}", daemon=True
                ).start()
            elif op == "cancel":
                if (item := self._items.get(msg.get("id", ""))) is not None:
                    item.cancel()
            elif op == "secret":
                with self._secrets_lock:
                    waiter = self._secrets.get(str(msg.get("req")))
                if waiter is not None:
                    waiter[1] = msg
                    waiter[0].set()

    # ---------------------------------------------------------- items ----

    def _sink(self, lease: str) -> Callable[..., None]:
        def sink(level: str, message: str, fields: dict[str, Any], stream: str = "log") -> None:
            try:
                fields_json = json.dumps(fields, default=str) if fields else ""
            except Exception:  # noqa: BLE001
                fields_json = json.dumps({k: repr(v) for k, v in fields.items()})
            self.send(
                {
                    "op": "log",
                    "id": lease,
                    "level": level,
                    "message": str(message),
                    "fields": fields_json,
                    "stream": stream,
                }
            )

        return sink

    def _run(self, item: _Item) -> None:
        try:
            if "step" in item.a:
                msg = self._step(item)
            else:
                msg = self._task(item)
        except BaseException as e:  # noqa: BLE001 - never let one item kill the executor
            msg = {"failure": failure_to_wire(Failure.from_exception(e))}
        finally:
            self._items.pop(item.id, None)
        self.send({"op": "done", "id": item.id, **msg})

    def _context(self, item: _Item, **extra: Any) -> RunContext:
        a = item.a
        return RunContext(
            run_id=a.get("runId", ""),
            workflow=a.get("workflow", ""),
            namespace=a.get("namespace", "default"),
            worker=item.worker,
            **extra,
        )

    def _step(self, item: _Item) -> dict[str, Any]:
        a = item.a
        try:
            defn = load(item.root, (a.get("source") or {}).get("entrypoint", ""))
            inputs = decode_payload(a.get("inputs")) or {}
            history = history_from_wire((a.get("step") or {}).get("history", []))
            result = replay_step(defn, inputs, history, self._context(item), self._sink(item.id))
        except Exception as e:  # noqa: BLE001 - import errors, bundle errors…
            return {"failure": failure_to_wire(Failure.from_exception(e))}
        if result.failure is not None:
            return {"failure": failure_to_wire(result.failure)}
        return {"commands": [command_to_wire(c) for c in result.commands]}

    def _secret_resolver(self, item: _Item) -> Callable[[str], tuple[str, bool] | None]:
        def resolve(key: str) -> tuple[str, bool] | None:
            req = str(next(self._req))
            waiter: list[Any] = [threading.Event(), None]
            with self._secrets_lock:
                self._secrets[req] = waiter
            try:
                self.send({"op": "secret", "id": item.id, "req": req, "key": key})
                if not waiter[0].wait(SECRET_TIMEOUT):
                    raise TimeoutError(f"reading secret {key!r} timed out")
            finally:
                with self._secrets_lock:
                    self._secrets.pop(req, None)
            reply = waiter[1] or {}
            if reply.get("error"):
                raise RuntimeError(f"reading secret {key!r} failed: {reply['error']}")
            if not reply.get("found"):
                return None
            return reply.get("value", ""), bool(reply.get("sensitive", False))

        return resolve

    def _task(self, item: _Item) -> dict[str, Any]:
        a = item.a
        t = a.get("task") or {}
        name = t.get("name", "")
        sink = self._sink(item.id)
        loop = asyncio.new_event_loop()
        try:
            defn = load(item.root, (a.get("source") or {}).get("entrypoint", ""))
            ctx = self._context(
                item,
                task=name,
                attempt=int(t.get("attempt", 1)),
                idempotency_key=t.get("idempotencyKey", ""),
            )
            coro = execute_task(
                defn,
                decode_payload(a.get("inputs")) or {},
                name,
                decode_payload(t.get("args")) or [],
                ctx,
                sink,
                compensation=bool(t.get("compensation", False)),
                compensated_result=decode_payload(t.get("compensatedResult")),
                secrets=self._secret_resolver(item),
            )
            timeout = None
            if a.get("deadline"):
                timeout = max(0.0, (parse_time(a["deadline"]) - datetime.now(UTC)).total_seconds())
            with item.lock:
                if item.cancelled:
                    coro.close()
                    raise asyncio.CancelledError()
                item.loop = loop
                item.task = loop.create_task(
                    asyncio.wait_for(coro, timeout) if timeout is not None else coro
                )
            with capture_into(sink):
                result = loop.run_until_complete(item.task)
        except BaseException as e:  # noqa: BLE001 - user code may raise anything
            if item.cancelled:
                return {"cancelled": True}
            if isinstance(e, (asyncio.CancelledError, concurrent.futures.CancelledError)):
                e = TimeoutError(f"task {name} exceeded its timeout")
            return {"failure": failure_to_wire(Failure.from_exception(e))}
        finally:
            with item.lock:
                item.loop = None
            loop.close()
        if item.cancelled:
            return {"cancelled": True}
        try:
            return {"result": dumps(result).decode()}
        except TypeError as e:
            return {"failure": failure_to_wire(Failure.from_exception(e))}


# ------------------------------------------------- stdout/stderr capture ----

_local = threading.local()


class _ThreadRoutedStream(io.TextIOBase):
    """Routes writes from task threads to their log sink, else to the real stream."""

    def __init__(self, real: Any, stream: str):
        self._real, self._stream = real, stream

    def write(self, s: str) -> int:
        sink: Callable[..., None] | None = getattr(_local, "sink", None)
        if sink is None:
            return self._real.write(s)
        buf = getattr(_local, "partial_" + self._stream, "") + s
        *lines, rest = buf.split("\n")
        setattr(_local, "partial_" + self._stream, rest)
        for line in lines:
            if line.strip():
                sink("info" if self._stream == "stdout" else "error", line, {}, self._stream)
        return len(s)

    def flush(self) -> None:
        sink = getattr(_local, "sink", None)
        for stream in ("stdout", "stderr"):
            rest = getattr(_local, "partial_" + stream, "")
            if sink and rest.strip():
                sink("info" if stream == "stdout" else "error", rest, {}, stream)
            setattr(_local, "partial_" + stream, "")
        self._real.flush()

    def isatty(self) -> bool:
        return False

    @property
    def encoding(self) -> str:  # type: ignore[override]
        return getattr(self._real, "encoding", "utf-8")


class capture_into:
    """Context manager: route this thread's stdout/stderr to sink."""

    def __init__(self, sink: Callable[..., None]):
        self.sink = sink

    def __enter__(self) -> None:
        _local.sink = self.sink

    def __exit__(self, *exc: Any) -> None:
        try:
            sys.stdout.flush()
        finally:
            _local.sink = None


def main(fd: int) -> int:
    # Ctrl-C in a terminal reaches the whole process group: the agent decides
    # what to do (drain, then cancel) and tells this process.
    signal.signal(signal.SIGINT, signal.SIG_IGN)
    os.set_inheritable(fd, False)  # not passed on to processes user code starts
    inp = os.fdopen(os.dup(0), "rb")
    out = os.fdopen(fd, "wb", buffering=0)
    # User code must not read (or write) the agent's channel.
    null = os.open(os.devnull, os.O_RDONLY)
    os.dup2(null, 0)
    os.close(null)
    sys.stdin = open(os.devnull)  # noqa: SIM115
    sys.stdout = _ThreadRoutedStream(sys.stdout, "stdout")  # type: ignore[assignment]
    sys.stderr = _ThreadRoutedStream(sys.stderr, "stderr")  # type: ignore[assignment]
    try:
        Executor(out).serve(inp)
    except (BrokenPipeError, KeyboardInterrupt):
        pass
    try:
        sys.stdout.flush()
        sys.stderr.flush()
    finally:
        # Do not wait for user threads: the agent has stopped listening.
        os._exit(0)
