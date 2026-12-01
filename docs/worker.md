# The worker (`flyke worker`)

A worker is the process that runs your code. The control plane decides **what** runs and
**when**; a worker connects to it, asks for work, runs it, and reports what happened. This
page explains how the worker does that and why it is built this way.

The worker agent is built into the `flyke` binary (a static Go binary). It runs your Python
code in a Python executor process (`python -m flyke exec`) that comes with the `flyke`
SDK, so a worker host needs only the binary and a Python environment with `flyke` and the
packages your workflows import. There is no separate worker package to install.

> [!NOTE]
> This is the worker Flyke ships, not the only possible one. A worker is any process that
> speaks the [worker protocol](protocol.md) (`flyke.worker.v1`), and this agent uses nothing
> else. To run another language, or to run tasks on another platform (containers, a batch
> scheduler, serverless), write a worker that implements the protocol: see
> [Writing your own worker](protocol.md#writing-your-own-worker).

- [Running a worker](#running-a-worker)
- [Running as a systemd service](#running-as-a-systemd-service)
- [Inside the worker](#inside-the-worker)
- [What happens to one item of work](#what-happens-to-one-item-of-work)
- [Where the code comes from](#where-the-code-comes-from)
- [Logs, secrets and redaction](#logs-secrets-and-redaction)
- [Cancellation, drain and shutdown](#cancellation-drain-and-shutdown)
- [Why the worker is built this way](#why-the-worker-is-built-this-way)
- [Limits today](#limits-today)

---

## Running a worker

```bash
pip install flyke==0.1.0.dev0      # the SDK; on Linux and macOS the wheel also installs the flyke binary
                                    # (or: install.sh for the binary, plus `pip install flyke` for the SDK)

flyke pools token builders --ttl 1h # on a machine with the CLI: prints a join token
flyke worker join --url https://flyke.example.com --token flyke_jt_… --labels region=eu
```

| Command | What it does |
|---|---|
| `flyke worker join --url … --token …` | registers with a join token, saves the credential, starts |
| `flyke worker start` | starts again with the saved credential (after a reboot, in a systemd unit) |
| `flyke worker leave` | deregisters and deletes the saved credential |
| `flyke worker systemd-unit` | prints a systemd unit that runs `start` at boot ([below](#running-as-a-systemd-service)) |

| Option | Default | Meaning |
|---|---|---|
| `--slots N` | CPU count (`$FLYKE_WORKER_SLOTS`) | how many items run at once |
| `--labels k=v,…` | none | labels the scheduler can match (`@task(pool=…)`, pool selectors) |
| `--name` | hostname + suffix | worker name |
| `--python` | found like `flyke run` does (`$FLYKE_PYTHON`, the active venv, the Python next to the binary, a `.venv` above the current directory, `python3`) | the interpreter that runs your code; it must have the `flyke` package |
| `--ephemeral` | off | don't save the credential; deregister on exit (containers, CI, dev) |
| `--state-dir` | `~/.flyke-worker` (`$FLYKE_WORKER_HOME`) | credential (mode 0600) and bundle cache |
| `--force` | off | register again even if a credential is saved |
| `--no-start` | off | register only |
| `--debug` | off | debug logging |

`--url` and `--token` can also come from `$FLYKE_URL` and `$FLYKE_JOIN_TOKEN`.

With Docker:

```bash
docker build -f docker/worker-image.Dockerfile -t flyke-worker .
docker run -d --restart=always -v flyke-worker:/var/lib/flyke-worker \
  flyke-worker join --url https://flyke.example.com --token flyke_jt_…
```

The image contains the `flyke` binary and Python with the SDK (add your workflows'
dependencies with `FROM` it). It runs `flyke worker` as a non-root user and keeps its state in the `/var/lib/flyke-worker` volume,
so a restarted container reuses its credential.

> [!TIP]
> To run several workers on the same host, give each one its own `--state-dir`. Usually one
> worker with more `--slots` is simpler.

## Running as a systemd service

On a Linux host, run the worker as a systemd service so it starts at boot and restarts if it
crashes. Install the SDK in a virtual environment that the service user can read (not under
`/root` or someone's home):

```bash
sudo python3 -m venv /opt/flyke
sudo /opt/flyke/bin/pip install flyke==0.1.0.dev0   # also installs /opt/flyke/bin/flyke

# a system user whose home is the worker's state directory
sudo useradd --system --create-home --home-dir /var/lib/flyke-worker --shell /usr/sbin/nologin flyke

# register once, as that user (--no-start: the service will run it)
sudo -u flyke /opt/flyke/bin/flyke worker join --state-dir /var/lib/flyke-worker \
  --no-start --url https://flyke.example.com --token flyke_jt_… --labels region=eu

# install and start the unit
/opt/flyke/bin/flyke worker systemd-unit | sudo tee /etc/systemd/system/flyke-worker.service
sudo systemctl daemon-reload
sudo systemctl enable --now flyke-worker
journalctl -u flyke-worker -f
```

`flyke worker systemd-unit` prints a unit that runs `flyke worker start` with the binary it
was run from and the Python it finds at that moment, so `ExecStart` always points at the
right environment:

```ini
[Service]
Type=exec
User=flyke
StateDirectory=flyke-worker
EnvironmentFile=-/etc/flyke-worker.env
ExecStart=/opt/flyke/bin/flyke worker start --state-dir /var/lib/flyke-worker --python /opt/flyke/bin/python
KillMode=mixed
TimeoutStopSec=5min
Restart=on-failure
RestartPreventExitStatus=2 3
```

| Setting | Why |
|---|---|
| `EnvironmentFile=-/etc/flyke-worker.env` | optional `KEY=value` lines: `FLYKE_WORKER_SLOTS=8`, or variables your tasks read |
| `KillMode=mixed`, `TimeoutStopSec=5min` | `systemctl stop` sends SIGTERM to the agent only, which [drains](#cancellation-drain-and-shutdown): running work gets up to 5 minutes to finish |
| `Restart=on-failure` | restarts after a crash; a drained worker (exit 0) stays stopped until the next boot or `systemctl start` |
| `RestartPreventExitStatus=2 3` | no restart loop when the worker is not registered (2) or its credential was revoked with `flyke workers rm` (3); run `join` again |

Options: `--user NAME` (default `flyke`), `--state-dir DIR` (default `/var/lib/flyke-worker`),
`--stop-timeout` (default `5min`) and `--python PATH` (default: the interpreter found now).
Change them if your setup differs, and give `join` the same user and state directory. After
upgrading with `pip install -U`, run `sudo systemctl restart flyke-worker`.

## Inside the worker

```
flyke worker  (Go, cli/internal/worker)
 ├─ client.go     flyke.worker.v1 Connect client, retries for reports
 ├─ agent.go      heartbeat loop - poll loop - one goroutine per assignment - drain - revocation
 ├─ executor.go   the Python executor process: start, restart after a crash, JSON-lines pipe
 ├─ bundles.go    fetch by digest → verify sha256 → safe tar extraction → on-disk cache
 ├─ logs.go       batched PushLogs - redaction of sensitive secrets
 └─ register.go   join: labels, slots, capacity (CPU, memory), saved credential

python -m flyke exec  (Python, sdk/src/flyke/_internal/executor.py)
 └─ loads the workflow, replays steps and runs tasks; stdout/stderr capture; asks the agent for secrets
```

```
┌──────────────────────────── flyke worker (Go) ────────────────────────────┐
│                                                                           │
│   heartbeat loop ── every 5s ──▶ Heartbeat(free slots, active leases)     │
│        ▲                         ◀── cancel_leases, drain                  │
│        │ cancels                                                          │
│   poll loop ── free slots? ──▶ Poll(max_items = free, wait = 20s)         │
│        │                       ◀── assignments                             │
│        ▼                                                                  │
│   one goroutine per assignment: ack, bundle, report the outcome           │
│        │                                                                  │
│   log shipper ── every 200ms ──▶ PushLogs(batches of ≤ 500)               │
└────────┼──────────────────────────────────────────────────────────────────┘
         │ stdin: run / cancel / secret values      fd 3: logs / secret requests / outcomes
         ▼
┌─────────────────────── python -m flyke exec ──────────────────────────────┐
│   ┌─────────────┐  ┌─────────────┐  ┌─────────────┐                        │
│   │ thread      │  │ thread      │  │ thread      │   one thread and one   │
│   │ own event   │  │ own event   │  │ own event   │   event loop per item  │
│   │ loop: task  │  │ loop: step  │  │ loop: task  │                        │
│   └─────────────┘  └─────────────┘  └─────────────┘                        │
└───────────────────────────────────────────────────────────────────────────┘
```

- The **poll loop** only polls when a slot is free, and asks for at most that many items.
  The worker is never given more than it can run.
- The agent passes each assignment to the executor as it came from the control plane
  (protojson), and gets back commands, a result or a failure in the same shape. The Go side
  never decodes your data.
- Each item runs in its own thread of the executor, on **its own event loop**. Blocking code
  in one task (a synchronous HTTP client, `time.sleep`, a CPU-heavy loop) does not stall
  other tasks, and it cannot stall heartbeats or polling at all: those run in the agent.
- If the executor dies (a task calls `os._exit`, a C extension crashes), the items it was
  running fail with a `RuntimeError` that retry policies handle like any other, and the next
  item starts a new executor.
- User code is loaded with `flyke.runtime.load(root, entrypoint)`, cached per file
  modification time, so local edits are picked up without restarting the worker.

## What happens to one item of work

### A workflow step

```
assignment (step, history)
  → resolve the code root (local path, or bundle from cache / FetchBundle)
  → in an executor thread: load the workflow, replay_step(definition, inputs, history)
  → flush logs
  → CompleteStep(lease, commands)   or   FailStep(lease, failure)
```

Replay is done by the SDK (`flyke.runtime.replay_step`): it re-runs `run()` against the
history and returns the new commands (schedule a task, start a timer, wait for an event,
emit an event, complete or fail the run). See [protocol.md](protocol.md#steps-replay-the-workflow-body).
Logs written by `run()` are shipped only the first time a line is reached, not on replay.

### A task

```
assignment (task, args, attempt, idempotency key, deadline)
  → AckTask(lease)        proceed = false?  → skip: the control plane moved on
  → in an executor thread with its own loop:
        execute_task(...), with asyncio.wait_for(deadline)
        stdout/stderr and self.log captured into this attempt's log sink
  → flush logs
  → CompleteTask(lease, result as JSON)   or   FailTask(lease, failure)
```

- The worker **never retries**. It reports the failure (type, type hierarchy, message, stack)
  and the control plane decides.
- A task past its deadline is cancelled and reported as a `TimeoutError`.
- A result that cannot be serialised to JSON is reported as a failure.
- Any unexpected error while handling an item is logged and never kills the agent.

## Where the code comes from

Each assignment says where the workflow's code is:

| Source | When | How the worker gets it |
|---|---|---|
| `local_root` | `flyke run` against a local control plane, as admin | reads the directory in place; edits apply on the next step |
| `bundle_digest` | `flyke deploy`, `flyke run --bundle`, any remote server | `FetchBundle(digest)`, verifies the sha256, extracts into `<state-dir>/bundles/<digest>`, caches it |

Bundles are **content-addressed**: the CLI builds a deterministic tar.gz (sorted files,
zeroed timestamps and owners; `.git`, `.venv`, caches and dot-directories skipped), so the
same code always has the same digest and is downloaded once per worker. Extraction refuses
absolute paths, `..`, links and device files.

> [!NOTE]
> A bundle contains source files only. Third-party packages your workflow imports must be
> installed in the Python environment the worker runs code with (`pip install -r requirements.txt`).

## Logs, secrets and redaction

```
self.log.info("built", tag=…)  ─┐
print(...) / stderr            ─┤  captured per executor thread, sent to the agent,
                                │  tagged with run, work item and attempt
                                ▼
in-memory buffer (≤ 50 000 records) → batches of ≤ 500 every 200ms → PushLogs
                                      flushed before every outcome is reported
                                      kept and retried if the push fails
```

Records carry a per-attempt sequence number, and the control plane deduplicates on
(work id, attempt, seq). A retried push never creates duplicate lines.

When a task reads a secret (`secrets["API_KEY"]`), the executor asks the agent, which calls
`GetSecret` with the task's lease. The control plane returns it only for a task lease held by that worker, and
only from the run's namespace. Values marked **sensitive** are added to that attempt's
redactor in the agent, which masks them in log messages, structured fields, failure messages
and stack traces before anything leaves the worker.

## Cancellation, drain and shutdown

| Trigger | What the worker does |
|---|---|
| a lease appears in a heartbeat's `cancel_leases` (run cancelled, lease reassigned) | tells the executor to cancel that task's asyncio task; a late result is dropped |
| **SIGTERM / SIGINT**, or the drain flag (`flyke workers drain <worker>`) | stops polling (an in-flight long-poll is cancelled), finishes running work, deregisters if ephemeral, exits 0 |
| a **second** SIGTERM / SIGINT | cancels running work and exits; work that does not stop within 5 seconds is killed with the executor |
| any call answers `unauthenticated` (`flyke workers rm`) | cancels everything, exits with code 3 |

To replace a worker host safely: `flyke workers drain <worker>` (or send SIGTERM), wait for
it to exit, then start the new one. Work it had not acknowledged is given to other workers;
work it acknowledged but could not finish is handled by each task's delivery guarantee.

## Why the worker is built this way

**One agent, a small executor per language.** The control plane is Go, and so is the worker
agent: everything that talks to the control plane (registration, heartbeats, polling,
bundles, logs, secrets, drain) is the same for every language and ships in the one static
binary. Only running the code needs the code's language, so that part is a small executor
that comes with the SDK and speaks JSON lines over pipes. A host needs no worker package,
upgrading the agent is replacing one file, and an SDK for another language only has to
provide its own `exec` command.

**Stateless between items.** A step carries the whole history, and a task carries its
arguments. The worker keeps nothing a run needs between items, apart from a cache of
bundles. Any worker can take any item, workers can be added and removed at any time, and a
crashed worker loses nothing that the control plane does not already have.

**The agent and the code in separate processes.** User code is often not well-behaved
async code, and it can crash its process. Heartbeats and polling run in the agent, so a
blocking or crashing task cannot freeze them: a worker that stops heartbeating would lose
its leases and have its work reassigned. Inside the executor, one event loop per item, in
its own thread, keeps one blocking task from holding up the others.

**Facts, not decisions.** The worker reports what happened; retries, backoff, guarantees and
compensations are decided by the control plane and recorded in history. Behaviour is the
same whatever worker runs the code, and a worker crash never loses a decision.

**Outbound only, with revocable credentials.** The worker needs no open port. It joins with a
short-lived join token, gets its own credential, and can be cut off individually with
`flyke workers rm`.

## Limits today

- **No isolation between tasks.** All tasks share one executor process. A task that crashes
  it fails the other items it was running (they are retried by their policies), and the
  worker is not a security boundary between tenants. Per-task process and container
  runtimes are planned.
- **Dependencies are not installed per bundle.** Install them in the worker's environment.
- **Logs are kept in memory** until pushed. A worker restart during a control-plane outage
  loses unpushed lines.
