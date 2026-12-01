# Worker image (ghcr.io/flyke-org/worker-python). Build from the repository root:
#   docker build -f docker/worker-image.Dockerfile -t flyke-worker .
# The worker agent is the static flyke binary (`flyke worker`); Python only runs
# the workflow code, with the flyke SDK.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.work go.work.sum ./
COPY api api
COPY flyke flyke
COPY cli cli
COPY ui/go.mod ui/embed.go ui/
# The worker does not serve the dashboard: a placeholder ui/dist is enough.
RUN mkdir -p ui/dist && touch ui/dist/.keep && cd cli && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/flyke ./cmd/flyke

FROM python:3.12-slim
ENV FLYKE_WORKER_HOME=/var/lib/flyke-worker PYTHONUNBUFFERED=1
COPY --from=build /out/flyke /usr/local/bin/flyke
COPY sdk /src/sdk
RUN pip install --no-cache-dir /src/sdk && useradd -r -m flyke && mkdir -p $FLYKE_WORKER_HOME && chown flyke $FLYKE_WORKER_HOME
USER flyke
VOLUME ["/var/lib/flyke-worker"]
ENTRYPOINT ["flyke", "worker"]
CMD ["start"]
