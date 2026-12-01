#!/bin/sh
# Build the flyke binary from the mounted source, then join as an ephemeral worker.
set -e
# The dashboard is embedded into the binary; the worker does not serve it.
[ -n "$(ls -A /src/ui/dist 2>/dev/null)" ] || { mkdir -p /src/ui/dist && touch /src/ui/dist/.keep; }
cd /src/cli
go build -o /tmp/flyke ./cmd/flyke
exec python /src/docker/worker-join.py
