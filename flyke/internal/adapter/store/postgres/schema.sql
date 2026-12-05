-- Flyke control plane schema (PostgreSQL). Times are UTC unix nanoseconds.
--
-- It mirrors ../sqlite/schema.sql column for column, so the repositories in
-- package sqlstore run unchanged on both. JSON documents are TEXT (stored as
-- written, byte for byte) and flags are 0/1 integers, as in SQLite.
--
-- Every statement is idempotent: the schema is applied on each start. A column
-- added later goes here as ALTER TABLE … ADD COLUMN IF NOT EXISTS.

CREATE TABLE IF NOT EXISTS workflows (
    namespace    TEXT NOT NULL,
    name         TEXT NOT NULL,
    version      TEXT NOT NULL,
    manifest     TEXT NOT NULL,
    source       TEXT NOT NULL,
    created_at   BIGINT NOT NULL,
    -- updated_seq orders versions by activation: the highest is current.
    updated_seq  BIGINT NOT NULL,
    activated_at BIGINT,
    PRIMARY KEY (namespace, name, version)
);

CREATE TABLE IF NOT EXISTS runs (
    id              TEXT PRIMARY KEY,
    namespace       TEXT NOT NULL,
    workflow        TEXT NOT NULL,
    version         TEXT NOT NULL,
    inputs          TEXT NOT NULL,
    labels          TEXT NOT NULL,
    phase           TEXT NOT NULL,
    reason          TEXT NOT NULL DEFAULT '',
    message         TEXT NOT NULL DEFAULT '',
    concurrency_key TEXT NOT NULL DEFAULT '',
    idempotency_key TEXT NOT NULL DEFAULT '',
    triggered_by    TEXT NOT NULL DEFAULT '',
    result          TEXT,
    failure         TEXT,
    needs_step      INTEGER NOT NULL DEFAULT 0,
    terminal_cause  TEXT NOT NULL DEFAULT '',
    compensation    TEXT NOT NULL DEFAULT '',
    history_length  INTEGER NOT NULL DEFAULT 0,
    created_at      BIGINT NOT NULL,
    started_at      BIGINT,
    finished_at     BIGINT,
    deadline_at     BIGINT,
    rv              BIGINT NOT NULL DEFAULT 1,
    retry_of        TEXT NOT NULL DEFAULT '',
    retry_plan      TEXT
);
CREATE INDEX IF NOT EXISTS runs_phase ON runs (phase, created_at);
CREATE INDEX IF NOT EXISTS runs_ns ON runs (namespace, created_at);
CREATE INDEX IF NOT EXISTS runs_ckey ON runs (namespace, workflow, concurrency_key);
CREATE INDEX IF NOT EXISTS runs_idem ON runs (namespace, workflow, idempotency_key);
CREATE INDEX IF NOT EXISTS runs_retry_of ON runs (retry_of);
CREATE INDEX IF NOT EXISTS runs_version ON runs (namespace, workflow, version);

CREATE TABLE IF NOT EXISTS history (
    run_id  TEXT NOT NULL,
    id      INTEGER NOT NULL,
    type    TEXT NOT NULL,
    time    BIGINT NOT NULL,
    ref     INTEGER NOT NULL DEFAULT 0,
    name    TEXT NOT NULL DEFAULT '',
    payload TEXT,
    failure TEXT,
    PRIMARY KEY (run_id, id)
);

CREATE TABLE IF NOT EXISTS tasks (
    id                  TEXT PRIMARY KEY,
    run_id              TEXT NOT NULL,
    namespace           TEXT NOT NULL,
    kind                TEXT NOT NULL,
    ref                 INTEGER NOT NULL,
    name                TEXT NOT NULL,
    compensated_task    TEXT NOT NULL DEFAULT '',
    args                TEXT,
    result              TEXT,
    attempt             INTEGER NOT NULL,
    phase               TEXT NOT NULL,
    worker              TEXT NOT NULL DEFAULT '',
    lease_id            TEXT NOT NULL DEFAULT '',
    lease_expires_at    BIGINT,
    not_before          BIGINT NOT NULL,
    deadline            BIGINT,
    idempotency_key     TEXT NOT NULL DEFAULT '',
    guarantee           TEXT NOT NULL DEFAULT '',
    requests            TEXT NOT NULL DEFAULT '{}',
    pool                TEXT NOT NULL DEFAULT '',
    step_history_length INTEGER NOT NULL DEFAULT 0,
    failure             TEXT,
    created_at          BIGINT NOT NULL,
    started_at          BIGINT,
    finished_at         BIGINT,
    reused_from         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS tasks_pending ON tasks (phase, not_before);
CREATE INDEX IF NOT EXISTS tasks_run ON tasks (run_id);
CREATE INDEX IF NOT EXISTS tasks_lease ON tasks (lease_id);
CREATE INDEX IF NOT EXISTS tasks_worker ON tasks (worker, phase);
CREATE INDEX IF NOT EXISTS tasks_idem ON tasks (namespace, idempotency_key, phase);

-- seq orders waits by creation (SQLite uses its rowid).
CREATE TABLE IF NOT EXISTS waits (
    run_id     TEXT NOT NULL,
    ref        INTEGER NOT NULL,
    namespace  TEXT NOT NULL,
    kind       TEXT NOT NULL,
    name       TEXT NOT NULL DEFAULT '',
    where_json TEXT NOT NULL DEFAULT '{}',
    deadline   BIGINT,
    done       INTEGER NOT NULL DEFAULT 0,
    seq        BIGINT GENERATED ALWAYS AS IDENTITY,
    PRIMARY KEY (run_id, ref)
);
CREATE INDEX IF NOT EXISTS waits_open ON waits (done, namespace, name);
CREATE INDEX IF NOT EXISTS waits_due ON waits (done, deadline);

CREATE TABLE IF NOT EXISTS events (
    id         TEXT PRIMARY KEY,
    namespace  TEXT NOT NULL,
    name       TEXT NOT NULL,
    payload    TEXT NOT NULL,
    source     TEXT NOT NULL,
    created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_name ON events (namespace, name, created_at);

CREATE TABLE IF NOT EXISTS workers (
    name           TEXT PRIMARY KEY,
    namespace      TEXT NOT NULL DEFAULT '',
    pool           TEXT NOT NULL,
    hostname       TEXT NOT NULL,
    labels         TEXT NOT NULL,
    runtimes       TEXT NOT NULL,
    slots          INTEGER NOT NULL,
    free_slots     INTEGER NOT NULL,
    capacity       TEXT NOT NULL,
    agent_version  TEXT NOT NULL DEFAULT '',
    phase          TEXT NOT NULL,
    unschedulable  INTEGER NOT NULL DEFAULT 0,
    draining       INTEGER NOT NULL DEFAULT 0,
    credential_id  TEXT NOT NULL UNIQUE,
    credential_sum TEXT NOT NULL,
    last_heartbeat BIGINT NOT NULL,
    created_at     BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS pools (
    name           TEXT PRIMARY KEY,
    namespace      TEXT NOT NULL DEFAULT '',
    selector       TEXT NOT NULL,
    max_concurrent INTEGER NOT NULL DEFAULT 0,
    profiles       TEXT NOT NULL,
    created_at     BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS join_tokens (
    id             TEXT PRIMARY KEY,
    secret_hash    TEXT NOT NULL,
    pool           TEXT NOT NULL,
    expires_at     BIGINT NOT NULL,
    max_uses       INTEGER NOT NULL,
    uses           INTEGER NOT NULL,
    allowed_labels TEXT,
    created_at     BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS logs (
    id        BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    namespace TEXT NOT NULL,
    run_id    TEXT NOT NULL,
    work_id   TEXT NOT NULL DEFAULT '',
    task      TEXT NOT NULL DEFAULT '',
    ref       INTEGER NOT NULL DEFAULT 0,
    attempt   INTEGER NOT NULL DEFAULT 0,
    worker    TEXT NOT NULL DEFAULT '',
    seq       BIGINT NOT NULL DEFAULT 0,
    time      BIGINT NOT NULL,
    level     TEXT NOT NULL,
    source    TEXT NOT NULL,
    stream    TEXT NOT NULL DEFAULT '',
    message   TEXT NOT NULL,
    fields    TEXT
);
CREATE INDEX IF NOT EXISTS logs_run ON logs (run_id, id);
CREATE UNIQUE INDEX IF NOT EXISTS logs_dedup ON logs (work_id, attempt, seq) WHERE source != 'system';

-- Schedules. next_run_at is NULL while a schedule is paused, so the partial
-- index holds exactly the schedules the controller has to look at.
CREATE TABLE IF NOT EXISTS schedules (
    namespace   TEXT NOT NULL,
    name        TEXT NOT NULL,
    workflow    TEXT NOT NULL,
    cron        TEXT NOT NULL,
    tz          TEXT NOT NULL DEFAULT '',
    inputs      TEXT NOT NULL DEFAULT '{}',
    missed      TEXT NOT NULL DEFAULT 'run_once',
    paused      INTEGER NOT NULL DEFAULT 0,
    declared    INTEGER NOT NULL DEFAULT 0,
    next_run_at BIGINT,
    last_run_at BIGINT,
    last_run_id TEXT NOT NULL DEFAULT '',
    last_error  TEXT NOT NULL DEFAULT '',
    created_at  BIGINT NOT NULL,
    updated_at  BIGINT NOT NULL,
    PRIMARY KEY (namespace, name)
);
CREATE INDEX IF NOT EXISTS schedules_due ON schedules (next_run_at) WHERE next_run_at IS NOT NULL;

-- Secrets. namespace '' holds Shared secrets; value is ciphertext when
-- sensitive = 1.
CREATE TABLE IF NOT EXISTS secrets (
    namespace  TEXT NOT NULL,
    key        TEXT NOT NULL,
    id         TEXT NOT NULL UNIQUE,
    value      TEXT NOT NULL,
    sensitive  INTEGER NOT NULL DEFAULT 0,
    type       TEXT NOT NULL,
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    PRIMARY KEY (namespace, key)
);

-- Multi-tenancy. A namespace is a tenant; pools and workers with namespace ''
-- are shared (admin-managed) and only serve namespaces with shared_workers = 1.
CREATE TABLE IF NOT EXISTS namespaces (
    name           TEXT PRIMARY KEY,
    description    TEXT NOT NULL DEFAULT '',
    shared_workers INTEGER NOT NULL DEFAULT 0,
    created_at     BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS access_tokens (
    id          TEXT PRIMARY KEY,
    secret_hash TEXT NOT NULL,
    namespace   TEXT NOT NULL,
    name        TEXT NOT NULL,
    expires_at  BIGINT,
    created_at  BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS access_tokens_ns ON access_tokens (namespace);

-- Which namespaces may use a bundle (namespace '' = any: uploaded by the admin).
CREATE TABLE IF NOT EXISTS bundle_owners (
    namespace  TEXT NOT NULL,
    digest     TEXT NOT NULL,
    created_at BIGINT NOT NULL,
    PRIMARY KEY (namespace, digest)
);
