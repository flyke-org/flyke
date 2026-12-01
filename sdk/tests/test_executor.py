"""``python -m flyke exec``: the executor the Go worker agent drives over pipes."""

import base64
import json
import os
import subprocess
import sys

import pytest

WORKFLOW = """
import asyncio

from flyke import secrets, task, workflow


@workflow
class Exec:
    name: str = "world"

    @task()
    async def greet(self, greeting: str) -> str:
        print(f"{greeting} {self.name}")
        self.log.info("read", key=secrets["pw"])
        return f"{greeting} {self.name}"

    @task()
    async def hang(self) -> None:
        await asyncio.sleep(60)

    async def run(self) -> str:
        return await self.greet("hello")
"""


def payload(v):
    return {"encoding": "json/plain", "data": base64.b64encode(json.dumps(v).encode()).decode()}


class Proc:
    def __init__(self, root):
        r, w = os.pipe()
        self.p = subprocess.Popen(
            [sys.executable, "-m", "flyke", "exec", "--fd", str(w)],
            stdin=subprocess.PIPE,
            pass_fds=(w,),
        )
        os.close(w)
        self.out = os.fdopen(r, "rb")
        self.root = root

    def send(self, **msg):
        self.p.stdin.write(json.dumps(msg).encode() + b"\n")
        self.p.stdin.flush()

    def recv(self):
        line = self.out.readline()
        assert line, "executor exited"
        return json.loads(line)

    def run(self, lease, **assignment):
        base = {"leaseId": lease, "runId": "r1", "source": {"entrypoint": "wf.py:Exec"}}
        self.send(
            op="run", id=lease, root=self.root, worker="w1", assignment={**base, **assignment}
        )

    def close(self):
        self.p.stdin.close()
        assert self.p.wait(timeout=10) == 0


@pytest.fixture
def proc(tmp_path):
    (tmp_path / "wf.py").write_text(WORKFLOW)
    p = Proc(str(tmp_path))
    hello = p.recv()
    assert hello["op"] == "hello" and hello["runtime"].startswith("python/")
    yield p
    p.close()


def test_task_logs_secrets_and_result(proc):
    proc.run("l1", inputs=payload({"name": "go"}), task={"name": "greet", "args": payload(["hi"])})
    seen = []
    while True:
        m = proc.recv()
        if m["op"] == "secret":
            assert m["id"] == "l1" and m["key"] == "pw"
            proc.send(op="secret", req=m["req"], found=True, value="s3cret", sensitive=True)
        elif m["op"] == "log":
            seen.append((m["stream"], m["message"], m["fields"]))
        else:
            break
    assert m == {"op": "done", "id": "l1", "result": '"hi go"'}
    assert ("stdout", "hi go", "") in seen
    assert ("log", "read", '{"key": "s3cret"}') in seen  # the agent redacts, not the executor


def test_missing_secret_fails_the_task(proc):
    proc.run("l2", task={"name": "greet", "args": payload(["hi"])})
    while (m := proc.recv())["op"] != "done":
        if m["op"] == "secret":
            proc.send(op="secret", req=m["req"])  # not found
    assert m["failure"]["type"].endswith("SecretNotFound")


def test_step_returns_commands(proc):
    proc.run("s1", inputs=payload({}), step={"history": []})
    m = proc.recv()
    assert m["op"] == "done" and m["id"] == "s1"
    [cmd] = m["commands"]
    assert cmd["ref"] == 1 and cmd["scheduleTask"]["name"] == "greet"


def test_cancel_and_import_errors(proc):
    proc.run("c1", task={"name": "hang"})
    proc.send(op="cancel", id="c1")
    assert proc.recv() == {"op": "done", "id": "c1", "cancelled": True}
    proc.run("bad", source={"entrypoint": "missing.py:Nope"}, task={"name": "x"})
    m = proc.recv()
    assert m["id"] == "bad" and m["failure"]["type"] == "builtins.FileNotFoundError"
