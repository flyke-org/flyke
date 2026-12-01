# Dev image for the worker. The source is bind-mounted over /src at runtime;
# watchfiles rebuilds the flyke binary (the worker agent) and restarts it when
# the SDK or the Go code changes. The SDK is installed in editable mode.
FROM python:3.12-slim
COPY --from=golang:1.26 /usr/local/go /usr/local/go
ENV GOPATH=/go PATH=/usr/local/go/bin:$PATH PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1 CGO_ENABLED=0
COPY sdk /src/sdk
RUN pip install --no-cache-dir -e /src/sdk watchfiles
WORKDIR /src
