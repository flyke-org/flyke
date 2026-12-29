# Database

The control plane keeps all its state (workflows, runs, history, tasks, schedules, workers,
secrets, logs…) in one database. Two are supported: SQLite and PostgreSQL

- [Choosing the database](#choosing-the-database)
- [Running on PostgreSQL in production](#running-on-postgresql-in-production)
- [PostgreSQL in local development](#postgresql-in-local-development)

---

## Choosing the database

One setting picks the database: `--database-url`, or the `FLYKE_DATABASE_URL` environment
variable.

It works the same for every way of starting a control plane:

```bash
flyke server --database-url "postgres://flyke:…@db.internal:5432/flyke?sslmode=require"
flyke server --dev --database-url "$FLYKE_DATABASE_URL"
flyke-server -database-url "$FLYKE_DATABASE_URL"
```

The startup log line says which one is in use: **database=sqlite** or **database=postgres**.

---

## Running on PostgreSQL in production

### 1. Create a database and a user

```sql
CREATE USER flyke WITH PASSWORD '…';
CREATE DATABASE flyke OWNER flyke;
```

Flyke creates its tables itself on first start, and adds new ones on upgrades. To keep Flyke in a
schema of its own in a shared database.

### 2. Start the control plane

```bash
export FLYKE_DATABASE_URL="postgres://flyke:…@db.internal:5432/flyke?sslmode=require"
export FLYKE_SECRET_KEY=$(cat /etc/flyke/secret.key)      # see below
export FLYKE_ADMIN_TOKEN=…
flyke server --data-dir /var/lib/flyke
```

### 3. Keep the data directory, too

PostgreSQL holds the state, but the **data directory** still holds files that are not in
the database:

| In the data directory | What it is | In production |
|---|---|---|
| `bundles/` | the code uploaded by `flyke deploy` and `flyke run --bundle` | put it on a persistent volume |
| `secret.key` | the key that encrypts sensitive secrets, created on first start | set `FLYKE_SECRET_KEY` instead and keep it with your database credentials: the encrypted secrets in the database are useless without it |
| `flyke.db` | SQLite only; not created on PostgreSQL | — |

Back up the bundles and the secret key together with the database.

### 4. One control plane per database

Run **one** control plane against a database. Flyke takes a PostgreSQL lock
for every write, so if two instances meet briefly (during a rolling deploy, say), neither
corrupts the state. But each instance wakes only its own workers, and bundles are stored on
its own disk, so a second instance adds no capacity.

---

## PostgreSQL in local development

SQLite stays the default for development: nothing to install, and `flyke server --dev`
starts clean every time. Switch to PostgreSQL to reproduce a production issue or to work
on the store.

**Without Docker Compose.** `make postgres` starts a PostgreSQL container

**With Docker Compose.** Add the PostgreSQL override file:

```bash
docker compose -f docker-compose.yml -f docker-compose.postgres.yml up --build
```

**Tests.** The control plane's tests run on SQLite. To run them on PostgreSQL as well:

```bash
make test-postgres
```

This starts `make postgres` and runs `go test` in `flyke/` with `FLYKE_TEST_POSTGRES_URL`
set. Each test then gets an empty schema of its own, dropped at the end. You can point
`FLYKE_TEST_POSTGRES_URL` at any database the user may create schemas in.
