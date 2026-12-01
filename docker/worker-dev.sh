#!/bin/sh
# Rebuild and restart the worker whenever the SDK or the Go code changes.
exec watchfiles --sigint-timeout 10 \
  "sh /src/docker/worker-run.sh" \
  /src/sdk/src /src/cli /src/api /src/flyke/server /src/flyke/internal
