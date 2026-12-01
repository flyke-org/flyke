# flyke-worker (Python, legacy)

> [!NOTE]
> The worker agent is now built into the `flyke` binary: `flyke worker join --url … --token …`.
> A host only needs the binary and a Python with the `flyke` SDK; see `docs/worker.md`.
> This package stays available for existing installations. A host registered with it can
> switch to `flyke worker start`: the state directory has the same format.

The Flyke data plane for Python workflows, written in Python. It speaks the
`flyke.worker.v1` protocol (Connect, HTTP/1.1 + JSON) and uses the `flyke` SDK to replay
workflow steps and execute tasks. It never accepts inbound connections.

```bash
pip install flyke-worker
flyke-worker join --url https://flyke.example.com --token flyke_jt_abc.xyz --labels region=eu
```

The credential is saved (mode 0600) in `~/.flyke-worker/credentials.json`
(`--state-dir` / `FLYKE_WORKER_HOME`). `flyke-worker start` restarts with it,
`flyke-worker leave` deregisters. SIGTERM drains: running work finishes, no new
work is accepted.

To run it as a service that starts after a reboot, `flyke-worker systemd-unit` prints a
systemd unit for this installation.

The Docker image built from `workers/python/Dockerfile` (`ghcr.io/flyke-org/worker-python`)
now runs the built-in agent (`flyke worker`), with the same arguments.
