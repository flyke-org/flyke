# Flyke monorepo tasks. Requires Go >= 1.26, uv, and buf (for `make gen`).
GO_MODULES := api flyke cli
UI_DEPS    := ui/node_modules/.package-lock.json
GOBIN      := $(shell go env GOPATH)/bin
# Local PostgreSQL for development and tests (`make postgres`).
PG_IMAGE   := postgres:17-alpine
PG_PORT    ?= 55432
PG_URL     := postgres://flyke:flyke@127.0.0.1:$(PG_PORT)/flyke?sslmode=disable

.PHONY: all build ui ui-dev gen fmt test test-go test-py test-ui test-postgres postgres postgres-stop lint dev demo wheels clean

all: build

## ui: build the React dashboard (embedded into ./bin/flyke by `make build`)
$(UI_DEPS): ui/package.json
	cd ui && npm ci

ui: $(UI_DEPS)
	cd ui && npm run build

## ui-dev: hot-reloading dashboard on :5173, proxying the API to FLYKE_SERVER (default 127.0.0.1:8742)
ui-dev: $(UI_DEPS)
	cd ui && npm run dev

## build: compile the `flyke` CLI (with the dashboard) and the standalone control plane into ./bin
build: ui
	cd cli   && go build -o ../bin/flyke ./cmd/flyke
	cd flyke && go build -o ../bin/flyke-server ./cmd/flyke-server

## wheels: build the Python packages into dist/python; the flyke wheels ship the CLI per platform
wheels: ui
	scripts/build-wheels.sh

## gen: regenerate protocol code from api/proto
gen:
	cd api && PATH="$(GOBIN):$$PATH" buf lint && PATH="$(GOBIN):$$PATH" buf generate

## dev: install the Python SDK and worker (editable) into ./.venv
dev:
	uv sync --python 3.12
	uv run pre-commit install

## fmt: lint and format all Python code with ruff (the same hooks run on every commit)
fmt:
	uv run pre-commit run --all-files

test: test-go test-py test-ui

test-go:
	@for m in $(GO_MODULES); do (cd $$m && go vet ./... && go test -race -count=1 ./...) || exit 1; done

test-py:
	uv run pytest -q

test-ui: $(UI_DEPS)
	cd ui && npm run typecheck

## test-postgres: run the control plane's Go tests on PostgreSQL (starts `make postgres`)
test-postgres: postgres
	cd flyke && FLYKE_TEST_POSTGRES_URL='$(PG_URL)' go test -race -count=1 ./...

## postgres: start a local PostgreSQL in Docker (container and volume flyke-postgres) and print its URL
postgres:
	@docker start flyke-postgres >/dev/null 2>&1 || docker run -d --name flyke-postgres \
		-e POSTGRES_USER=flyke -e POSTGRES_PASSWORD=flyke -e POSTGRES_DB=flyke \
		-p $(PG_PORT):5432 -v flyke-postgres:/var/lib/postgresql/data $(PG_IMAGE) >/dev/null
	@until docker exec flyke-postgres pg_isready -h 127.0.0.1 -U flyke -d flyke >/dev/null 2>&1; do sleep 1; done
	@echo "PostgreSQL is ready. Use it with:"
	@echo "  export FLYKE_DATABASE_URL='$(PG_URL)'"

## postgres-stop: stop the local PostgreSQL (data is kept in the flyke-postgres volume)
postgres-stop:
	docker stop flyke-postgres

lint:
	cd api && PATH="$(GOBIN):$$PATH" buf lint && buf breaking --against '.git#subdir=api' || true

## demo: run the example deploy end to end with a local control plane + worker
demo: build dev
	./bin/flyke run examples/deploy.py:DeployService --service=api -f


clean:
	rm -rf bin flyke-data ui/dist/app
