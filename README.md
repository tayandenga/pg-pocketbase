# pg-pocketbase

PostgreSQL backend for [PocketBase](https://pocketbase.io). Not a fork -- a surgical overlay using Go build tags and PB's `DBConnect` configuration hook.

PocketBase v0.40.6 | PostgreSQL 15+ | Go 1.27+

## Why

PocketBase uses SQLite. That's fine until you need concurrent writes from multiple instances, or your infrastructure already runs PostgreSQL. This project swaps the storage engine without forking the entire PocketBase codebase.

- **Concurrent writes** via PostgreSQL MVCC (not serialized through a single connection)
- **Multi-instance** realtime sync via LISTEN/NOTIFY
- **Job locking** via `pg_try_advisory_lock` (`WithAdvisoryLock`): at most one instance runs a wrapped job at a time
- **Minimal upstream diff** -- build-tag pairs isolate all PG-specific code

## Quick Start

```go
package main

import (
    "log"
    "os"

    "github.com/tayandenga/pg-pocketbase/pgpb"
)

func main() {
    app := pgpb.NewWithPostgres(os.Getenv("POSTGRES_URL"))

    if err := app.Start(); err != nil {
        log.Fatal(err)
    }
}
```

```bash
# Build with PostgreSQL support (excludes SQLite driver)
go build -tags "postgres,no_default_driver" -o myapp .

# Run
POSTGRES_URL="postgres://user:pass@localhost:5432?sslmode=disable" ./myapp serve
```

PocketBase uses `pb_data` (main) and `pb_auxiliary` (logs). With `CREATEDB` the application can create them on first start. On managed PostgreSQL such as Amazon RDS, pre-create both databases with the application role as owner and allow the trusted `pgcrypto` extension. Bootstrap and migrations work with `NOSUPERUSER NOCREATEDB NOCREATEROLE`.

### JSON storage and upgrades

New PostgreSQL columns for JSON, multi-value fields, geo points, collection metadata and log data use `jsonb`. PostgreSQL supplies equality and hashing for `SELECT DISTINCT`. Object key order and whitespace can change, and duplicate keys retain their last value.

Databases from `v0.40.6-pg.5` with the default `pgpb_json_ops` hash class keep their existing `json` columns and dependent views. New fields use `jsonb`. If the class is absent, including after a restore to a managed server, a system migration converts PocketBase JSON columns in each affected database. It strips NUL escapes from old log data. Allow time and disk space for table rewrites under exclusive locks. Before such a restore, check that record data can be cast to `jsonb` and recreate any views depending on converted columns after the migration.

Each JSON conversion waits at most 10 seconds for a lock. A stricter session `lock_timeout` still applies. Retry the migration after the blocking transaction ends if PostgreSQL reports `55P03`.

### Array filters and distance

Use `tags ?= "go"` to match a single element of a multi-select, multi-file, multi-relation or JSONB array projected by a view. Each predicate tests its own set of elements. For example, `tags ?!= "go"` matches `["go","sql"]` because one element differs. Empty arrays and SQL NULL have no elements. The same rule applies to `?~`, `?!~` and ordering comparisons.

`geoDistance(lonA, latA, lonB, latB)` returns kilometres. Arguments can be numbers or fields. Missing coordinates yield NULL. For example, to find nearby records and order them by distance, use `geoDistance(point.lon, point.lat, 21.0, 52.2) < 50` as the filter and `geoDistance(point.lon, point.lat, 21.0, 52.2),id` as the sort.

## Using it from an application

The application requires the overlay like any other module, and builds against the PocketBase release patched by this repository's `scripts/setup.sh` (the same script `make setup` runs here). Go ignores a dependency's `replace` lines, so the application carries the one line this repository's own `go.mod` has:

```
require (
	github.com/pocketbase/pocketbase v0.40.6
	github.com/tayandenga/pg-pocketbase v0.40.6-pg.3
)

replace github.com/pocketbase/pocketbase => ./pocketbase
```

`./pocketbase` is generated and never committed (add it to `.gitignore`). Generate it before the first build, in CI and in the image build, from the overlay version `go.mod` names:

```make
PGPB := github.com/tayandenga/pg-pocketbase
PGPB_VERSION := $(shell awk '$$1=="$(PGPB)" {print $$2}' go.mod)

pocketbase:
	sh "$$(cd / && go mod download -json $(PGPB)@$(PGPB_VERSION) | sed -n 's/.*"Dir": "\(.*\)".*/\1/p')/scripts/setup.sh" pocketbase
```

The script needs `git`, `patch` and `go`. After changing the overlay version, delete `pocketbase/` and run `make pocketbase` again.

- Build with `-tags "postgres,no_default_driver"`, as everywhere in this repository. The `postgres` tag is the one that matters: without it the application gets upstream SQLite PocketBase.
- The overlay's `go` line requires **Go 1.27 or newer**; with an older toolchain `go mod tidy` downloads 1.27 or stops, depending on `GOTOOLCHAIN`.
- A pushed tag is permanent for Go: `proxy.golang.org` and `sum.golang.org` keep the first version they see. A corrected release gets a new `N`; never move a tag.

### Cutting a release

A release is a tag on `main`: `v<PocketBase version>-pg.<N>`, for example `v0.40.6-pg.3`. Pushing it runs the Release workflow, which tests the tree and publishes a GitHub Release with binaries of `examples/basic`.

Releases up to `v0.40.6-pg.2` used the module path `github.com/statewright/pg-pocketbase` and shipped a generated PocketBase tree under `pocketbase/` tags. Both are gone from `v0.40.6-pg.3` on.

## Multi-Instance

For horizontal scaling, enable the realtime bridge:

```go
app := pgpb.NewWithPostgres(os.Getenv("POSTGRES_URL"),
    pgpb.WithBridge(),
)
```

This starts LISTEN/NOTIFY channels that synchronize:
- SSE client subscriptions across instances
- Collection schema cache invalidation (including bulk imports)
- Settings changes

A notification sent while a LISTEN connection is down is lost, so every time
a LISTEN connection comes back the instance reloads its collections and
settings and resynchronizes the remote SSE clients. A connection that stays
silent is pinged, so a dead one is noticed even when nothing is published.

The bridge does not deduplicate cron jobs. See [Cron Jobs](#cron-jobs).

### Isolated application schemas

Use a distinct schema for each application and the same schema for every replica of that application.

```go
app := pgpb.NewWithPostgres(os.Getenv("POSTGRES_URL"),
    pgpb.WithSchema("app_one"),
    pgpb.WithBridge(),
)
```

`WithSchema` overrides `PGPB_SCHEMA`. Supply a single unquoted name of 1–63 UTF-8 bytes without NUL. An explicit empty name fails at bootstrap. Omitting both settings preserves the URL or server search path and the original channel and lock names.

The selected schema is the only application schema on every connection's search path, including the auxiliary database and side pools. Bootstrap creates a missing schema when permitted. On managed installations, pre-create the schema in both databases with the application role as owner. Install `pgcrypto` once per database, typically in `public`, and grant the application role usage on its namespace. The `randomblob` shim calls the extension by its qualified name.

Each schema has separate bridge tables, triggers, notification channels, migration locks and backup locks. Configure the schema explicitly on all replicas for this isolation. Keep storage directories or buckets separate as well. Use database grants to control which schemas each role may access.

### Sharing an auxiliary log table

Applications with separate data databases can share the same auxiliary table by selecting different log tenants.

```go
app := pgpb.NewWithPostgres(os.Getenv("POSTGRES_URL"),
    pgpb.WithDataDBName("data_one"),
    pgpb.WithAuxDBName("pb_auxiliary"),
    pgpb.WithLogTenant("alpha"),
)
```

`WithLogTenant` overrides `PGPB_LOG_TENANT`, including when the option is explicitly empty. A named tenant scopes direct and batched writes, model queries, log statistics, retention and the log API, including bulk deletion. At bootstrap and on each settings reload, cleanup removes expired and below-threshold entries only for that tenant. Existing rows get the empty tenant on upgrade. The migration adds an index on `(tenant, created)`.

**An empty tenant writes the empty string and reads and deletes across all tenants.** This includes automatic retention and `DELETE /api/logs`. Set a distinct non-empty tenant on each writer using a shared table. A tenant is an application filter. Direct SQL still has the privileges of the database role. When combined with `WithSchema`, the tenant selects rows within that schema's own log table.

### Migrations

When the runner owns both transactions, `Up()` and `Down()` take the auxiliary advisory lock first and the data lock second. The data transaction commits first. The auxiliary lock lasts until the auxiliary commit, so the next instance sees both the migration history and the tables it describes. The keys differ so both pools can point at one database.

A run takes the auxiliary lock only when it opens its own data transaction. This includes runs inside a caller's auxiliary transaction. Inside a caller's data transaction, the runner takes only the data lock, which lasts until the caller commits or rolls back. This lets the caller run system and app migrations in sequence without waiting for an instance that needs its data lock.

For concurrent migrations on an empty auxiliary database, use a release with the auxiliary lock on all instances and let the runners open their own transactions. Otherwise a second runner can see `1640988000_aux_init.go` recorded before `_logs` is visible and fail with `23505` when it tries to create the table again.

- An older release that takes only the data lock leaves this gap in **both orders**. Either the old or the new instance can fail if it runs second.
- If the caller wraps a data transaction in an auxiliary transaction, the data lock is released first and there is no auxiliary lock to cover the gap.
- A run inside a caller's data transaction can also enter another runner's gap. It skips the auxiliary lock even if that runner is still committing auxiliary changes.

The locks assume `READ COMMITTED`. With a server default of `REPEATABLE READ`, a waiting instance can retain an earlier snapshot and reapply a migration. The runner sets no timeout of its own. A `lock_timeout` in the connection string bounds each lock wait and can cause the waiting instance to fail with `55P03`. Both behaviours predate the auxiliary lock.

### Cache Invalidation

PostgreSQL triggers on `_collections` and `_params` (the table where PocketBase keeps its settings) fire NOTIFY on any change, providing database-level cache invalidation that catches all write paths -- API requests, migrations, direct SQL. This is a safety net on top of the application-level hook broadcasts.

The triggers are created only when they are missing. If they cannot be created, the start fails instead of running without them.

### Cron Jobs

PocketBase's own cron jobs (log, MFA and OTP cleanup, database maintenance, automatic backups) run on every instance. The cleanups delete expired rows, so running them twice does no harm. Automatic backups take the backup lock below: an instance that finds a backup already running fails its attempt, but an instance that starts after the first backup finished makes a second archive.

For your own jobs, `WithAdvisoryLock(db, jobID, fn)` wraps a function so that at most one instance runs it at a time: the instance that gets `pg_try_advisory_lock` runs it, the others skip that tick. This is mutual exclusion, not exactly-once execution. An instance whose clock is a little behind can start the same tick after the first instance has finished and released the lock. A job that must run exactly once per period needs its own claim table (for example a row keyed by job and period, inserted with `ON CONFLICT DO NOTHING`).

`WithAdvisoryLockContext` gives the job a context that is cancelled when the connection holding the lock dies. The server releases the lock at that moment and another instance may start the job, so a long job should stop when the context is done. Getting a connection and trying the lock gives up after 10 seconds. The lock connection comes from the `*sql.DB` you pass in.

The two runs can overlap. The connection holding the lock is pinged every 5 seconds, and a ping may take up to 5 seconds before it counts as failed, so the job's context is cancelled up to about **10 seconds** after the server released the lock. In that window another instance can already be running the same job. A job with effects that must not happen twice (payments, e-mails, counters) has to be idempotent or claim its work in a table; the advisory lock only keeps the overlap short.

### Backup Coordination

Backup and restore operations are protected by PostgreSQL advisory locks across replicas. Only one replica can run a backup at a time, preventing concurrent backup corruption. If the connection holding the lock dies, the backup's context is cancelled.

For database backups, use the [offline conversion tool](#portable-backups-pgpb-backup).

### Portable Backups (`pgpb-backup`)

Exchange standard PocketBase v0.40.6 ZIP archives with SQLite PocketBase. Stop writers on all replicas first. Export reads a separate read-only, repeatable-read snapshot from each database. Files are copied separately.

Build after `make setup`. Set `PG_URL` or `POSTGRES_URL` in the environment. The examples export a local installation and restore it into two **pre-created, empty** databases owned by the connecting role. The owner needs permission to install the trusted `pgcrypto` extension.

```bash
go build -tags "postgres,no_default_driver" -o pgpb-backup ./cmd/pgpb-backup/
./pgpb-backup export --output backup.zip --storage-dir pb_data/storage --include-logs
./pgpb-backup import --input backup.zip --data-db restored_data --aux-db restored_aux \
  --storage-dir restored/storage --include-logs
```

- Database names default to `pb_data` and `pb_auxiliary`. For separate connections, use `--data-url-env DATA_URL --aux-url-env AUX_URL` with full URLs in those variables. Pass environment variable names only on the command line.
- Export always includes `data.db` and `auxiliary.db`. Without `--include-logs`, either direction creates an empty log table. Omit storage flags for database-only conversion, or use `--s3` instead of `--storage-dir` to copy a dedicated file bucket using the [PB_S3 settings](#s3-auto-configuration). Set the endpoint, region, bucket, access key, secret and optional path style. The tool preserves settings verbatim. Keep the encryption key and review storage settings before starting the restored app.
- With `--include-logs --log-tenant alpha`, export selects only that tenant and import assigns that tenant to every imported log. The archive has the standard SQLite columns and migration history. Without `--log-tenant`, export selects all logs and import assigns the empty tenant. Pass the flag explicitly to the tool, independently of server environment settings.
- A named import requires `auxiliary.db`. A fresh destination receives the tenant column and index. For a populated destination, `--force --include-logs --log-tenant alpha` replaces the application data as usual but deletes only that tenant's logs from a verified, upgraded log table. Other tenants and indexes remain in place. If an imported log ID belongs to another tenant, the import fails and rolls back. **Unscoped `--force` replaces the entire log table**, even without `--include-logs`.
- Import accepts `--max-entries` for the total ZIP entry count, including skipped entries, and `--max-bytes` for cumulative uncompressed bytes written during extraction. Both default to zero (unlimited). Set positive limits for the expected archive size. Library callers can use `LogTenant`, `MaxEntries` and `MaxExpandedBytes` on `pgbackup.Options` or the corresponding `ExportOptions` and `ImportOptions` aliases.
- **Import only trusted archives.** They include credentials and SQL for views and indexes. Import refuses non-empty targets unless `--force` replaces PocketBase tables, views and logs. Files with matching keys are overwritten, other files remain. Each database commits independently and storage changes cannot be rolled back. Use fresh destinations for recovery.
- Collection indexes and view queries must use SQL supported by both engines. Custom tables, triggers and extensions are outside the archive conversion. PostgreSQL JSONB can change key order and number formatting. Import strips NUL characters unsupported by PostgreSQL.

### Apple OAuth Name Handoff

Apple sends the user's name only on the OAuth redirect, which may hit a different replica than the subsequent auth callback. pg-pocketbase stores this temporary state in a PostgreSQL table (`_pgpb_temp_kv`) with a 1-minute TTL, so any replica can read it back.

### File Storage

Each replica has its own local `pb_data/storage/`. Without shared storage, files uploaded to one replica are invisible to others -- leading to broken file URLs and incomplete backups.

Configure S3 storage in PocketBase admin under Settings > S3 (and Backups > S3). [Trove](https://github.com/statewright/trove) is a lightweight, MIT-licensed S3-compatible object store that pairs well with pg-pocketbase -- it uses PostgreSQL for metadata and content-addressed filesystem storage, and can share the same PostgreSQL instance (tables are prefixed `trove_` to avoid conflicts).

```yaml
# docker-compose.yml (alongside pg-pocketbase)
services:
  trove:
    image: ghcr.io/statewright/trove:latest
    environment:
      TROVE_POSTGRES_URL: postgres://user:pass@postgres:5432/trove?sslmode=disable
      TROVE_DATA_DIR: /data
    volumes:
      - trove-data:/data
```

Then configure PocketBase: endpoint `http://trove:9000`, path-style URLs enabled, with the root access/secret keys printed to trove's stderr on first run.

### S3 Auto-Configuration

Instead of configuring S3 through the admin dashboard, set environment variables and pg-pocketbase applies them on startup:

```bash
PB_S3_ENABLED=true
PB_S3_ENDPOINT=http://trove:9000
PB_S3_BUCKET=pb-files
PB_S3_REGION=us-east-1
PB_S3_ACCESS_KEY=your-access-key
PB_S3_SECRET=your-secret-key
PB_S3_FORCE_PATH_STYLE=true
```

Backup storage uses the same pattern with the `PB_BACKUPS_S3_` prefix.

## Admin Auto-Elevation

pg-pocketbase can automatically promote allowed users to PocketBase superusers when they visit the admin dashboard (`/_/`). No shared admin passwords, no manual superuser management.

```bash
PGPB_ADMIN_EMAILS=admin@company.com,ops@company.com
```

When an authenticated user whose email is in the allowlist visits `/_/`:
1. A mapped superuser account is created (or its password rotated)
2. A short-lived auth token is generated (15 minutes, non-refreshable)
3. The user is redirected into the admin dashboard

The feature is completely inert when `PGPB_ADMIN_EMAILS` is unset. Superuser passwords are random and rotate on every elevation -- they never need to be known or stored.

## Configuration

```go
app := pgpb.NewWithPostgres(connString,
    pgpb.WithDataDBName("my_app_data"),     // default: "pb_data"
    pgpb.WithAuxDBName("my_app_logs"),      // default: "pb_auxiliary"
    pgpb.WithBridge(),                       // enable multi-instance sync
    pgpb.WithPoolSizes(pgpb.PoolSizes{       // zero fields keep their default
        DataMaxOpen: 30,
        AuxMaxOpen:  10,
    }),
    pgpb.WithPocketBaseConfig(pocketbase.Config{
        DefaultDataDir: "/path/to/pb_data",
    }),
)
```

### Connection Budget

Every pool size can be set with `WithPoolSizes`. A field left at zero falls back to `DataMaxOpenConns`/`DataMaxIdleConns`/`AuxMaxOpenConns`/`AuxMaxIdleConns` of the `pocketbase.Config`, and then to the default:

| Pool | Field | Default |
|------|-------|---------|
| PocketBase data | `DataMaxOpen` / `DataMaxIdle` | 70 / 15 |
| PocketBase auxiliary (logs) | `AuxMaxOpen` / `AuxMaxIdle` | 20 / 3 |
| Bridge statements (only with `WithBridge`) | `Bridge` | 5 |
| Backup/restore lock | `BackupLock` | 2 |
| Temporary key-value store | `TempKV` | 3 |
| Admin elevation | `AdminElevation` | 3 |

The most connections one instance can open at the same time is:

```
data + aux + backupLock + tempKV + adminElevation + 1 (during start)
  + bridge + 3 LISTEN connections        (only with WithBridge)
```

With the defaults that is 99 without the bridge and 107 with it. `pgpb.MaxConnections(opts...)` returns the number for a given set of options. Pools open connections lazily, so a pool that is never used opens none, but plan for the ceiling: multiply by the number of replicas, add one-off processes (such as `migrate`) and your application's own pools, and keep the sum below the server's `max_connections` minus `superuser_reserved_connections`.

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `POSTGRES_URL` | *(required)* | PostgreSQL connection string |
| `PGPB_SCHEMA` | *(empty)* | Application schema for both databases and internal pools |
| `PGPB_LOG_TENANT` | *(empty)* | Log tenant. Empty reads and deletes across all tenants |
| `PGPB_ADMIN_EMAILS` | *(empty)* | Comma-separated email allowlist for admin elevation |
| `PB_S3_ENABLED` | `false` | Enable S3 file storage |
| `PB_S3_ENDPOINT` | | S3 endpoint URL |
| `PB_S3_BUCKET` | | S3 bucket name |
| `PB_S3_REGION` | | S3 region |
| `PB_S3_ACCESS_KEY` | | S3 access key |
| `PB_S3_SECRET` | | S3 secret key |
| `PB_S3_FORCE_PATH_STYLE` | `false` | Use path-style S3 URLs |
| `PB_BACKUPS_S3_*` | | Same as above, for backup storage |
| `SENTRY_DSN` | | Sentry/GlitchTip error reporting DSN |

## Architecture

```
pg-pocketbase/
  pgpb/                          # companion module (zero upstream patches)
    pgpb.go                      # NewWithPostgres() entry point
    connect.go                   # connection routing, auto-create DB
    bootstrap.go                 # PG function shims (uuid_v7, hex, strftime, etc.)
    schema_ensure.go             # check-then-create schema objects without DDL on start
    bridge.go                    # LISTEN/NOTIFY realtime bridge
    bridged_client.go            # cross-instance SSE client proxy
    cron.go                      # WithAdvisoryLock job locking
    s3config.go                  # S3 auto-configuration from env vars
    admin_elevation.go           # admin dashboard auto-elevation
    backup_lock.go               # cross-replica backup advisory lock
    tempkv.go                    # PG-backed temporary key-value store

  pocketbase/                    # patched upstream (build-tag pairs)
    core/
      db_table_{sqlite,postgres}.go
      base_db_init_{sqlite,postgres}.go
      collection_query_{sqlite,postgres}.go
      collection_record_table_sync_{sqlite,postgres}.go
      ident_quote_{sqlite,postgres}.go
      ...
    tools/
      search/filter_{sqlite,postgres}.go
      search/sort_{sqlite,postgres}.go
      dbutils/json_{sqlite,postgres}.go
    apis/
      oauth2_apple_name_{sqlite,postgres}.go
    migrations/
      1640988000_init_{sqlite,postgres}.go
      1640988001_params_value_text_postgres.go
      1640988000_aux_init_{sqlite,postgres}.go
```

**Build tags:**
- `//go:build postgres` -- PostgreSQL implementations
- `//go:build !postgres` -- SQLite implementations (original upstream)
- `no_default_driver` -- excludes the SQLite driver from the binary

## PostgreSQL Function Shims

These are created in each database before migrations run. Each one is checked first and created or replaced only when it is missing or its definition has changed (a `pgpb:<hash>` comment marks the installed version), so starting against an unchanged database runs no DDL and takes no exclusive lock. Indexes and views that depend on a shim survive restarts. If a definition must be replaced and PostgreSQL refuses (for example a changed return type) while other objects depend on it, the start fails and names those objects.

| Function | Purpose |
|----------|---------|
| `uuid_generate_v7()` | RFC 9562 UUIDv7 generation |
| `hex(bytea)` | SQLite `hex()` equivalent |
| `randomblob(int)` | Maps to `gen_random_bytes` |
| `pgpb_geo_distance(text, text, text, text)` | Distance in kilometres for `geoDistance` filters and sorts |
| `json_valid(text)` | JSON validation |
| `JSON_EXTRACT(jsonb, text)` | SQLite `JSON_EXTRACT()` for log `data.*` filters |
| `json_query_or_null(jsonb, text)` | Safe JSON path extraction |
| `strftime(format, time_value)` | SQLite `strftime()` compatibility |
| `nocase` collation | Case-insensitive text comparison |

If a separate bootstrap role installed the shims, call `pgpb.TransferShimOwnership(ctx, connString, dbName, owner)` as that role before the runtime role upgrades them. Run it for each data and auxiliary database. `dbName` overrides the URL database, and the URL's `search_path` selects the current schema. The bootstrap role must own the shims and be able to `SET ROLE` to the new owner, who needs `CREATE` on the schema. No superuser privileges are required.

The transfer changes existing shim functions and operators in one transaction. It creates nothing, leaves the extension and collation alone, and runs no DDL when ownership already matches or the database is empty.

## Known Limits

Behaviour that differs from SQLite PocketBase:

- **Live UI backups.** Backup and restore through `/_/` remain unsupported on PostgreSQL. The UI archive contains files only. Use [`cmd/pgpb-backup`](#portable-backups-pgpb-backup) for offline import and export of standard PocketBase ZIPs with local or S3 storage.
- **Case-insensitive matching follows the database locale.** `~` and `!~` use `ILIKE`. Under a `C` (or `POSIX`) ctype only ASCII letters are folded, which is also what SQLite's `LIKE` does; under an ICU or UTF-8 locale letters like `Ł`/`ł` match too. The `nocase` collation needs a server built with ICU.
- **Sorting by a field of a multiple relation** (`sort=tags.name`) uses one value per record: the lowest for an ascending sort and the highest for a descending one. SQLite uses the value of the first related id stored in the field, so the order differs when a record's ids are not stored in the order of that value. Rows without a related record come first ascending and last descending, as in SQLite.
- **`@rowid` has no PostgreSQL equivalent.** Sorting by `@rowid` (the dashboard's default `-@rowid`) is mapped to `created, id` when the collection has a `created` column and to `id` otherwise. Insertion order is therefore approximated by the creation time; a user-defined field named `created` is used too.
- **`_params.value` is `TEXT`**, not `JSON`, because with the encryption variable (`app.EncryptionEnv()`) set PocketBase stores the settings encrypted (base64, not JSON). Settings encryption works. Databases created by `v0.40.6-pg.1` or earlier, where the column is `JSON`, are converted in place once, at the first start of this version: a system migration (`1640988001_params_value_text_postgres.go`) under the migrations lock, keeping the stored text as it was. It needs an exclusive lock on `_params` and waits for it at most 10 s; behind a longer transaction the start fails with `55P03` and the next start converts the column.
- **A settings reload replaces `app.Settings()`, it does not change it.** The bridge reloads the settings on every replica after each `_params` change and after each LISTEN resume, from its own goroutines, while requests read `app.Settings()` fields without a lock. On PostgreSQL a reload decodes into a fresh copy and installs it atomically, so readers never see a half-written struct. Consequences: do not keep the pointer `Settings()` returns beyond one use (it goes stale at the next reload), and to change settings use `s, _ := app.Settings().Clone()`, change `s`, `app.Save(s)`. The upstream idiom `s := app.Settings(); s.X = …; app.Save(s)` still works (the saved value becomes live on every instance), but it writes into the struct other goroutines are reading, which is a data race of the caller.
- **Exactly-once cron** needs a claim table; see [Cron Jobs](#cron-jobs).
- **An `OnSettingsReload` hook must not save the settings.** On PostgreSQL settings reloads are serialized per app (the bridge reloads from its own goroutines), and saving the settings reloads them again, so such a hook waits on itself forever. Save the settings outside the hook. The same lock covers reloads through a transaction's app, so do not call `ReloadSettings` on a transaction's app while that transaction holds a lock another reload needs (a DDL or `LOCK TABLE` on `_params`, or written `_logs` rows): the other reload holds the lock and waits for the transaction. PocketBase itself reloads after the commit.
- **PocketBase's own test suites** (`apis`, `core`, `forms`, `mails`) are written for SQLite and do not run with the `postgres` tag. A service built on this overlay needs its own PostgreSQL integration tests for the paths it uses.

## Upstream Sync

This project tracks PocketBase upstream via the `UPSTREAM_VERSION` file.

```bash
make sync-upstream    # shows upstream changes to translation-surface files
make test-all         # runs both SQLite and PostgreSQL test suites
```

When PocketBase releases a new version:
1. Update `pocketbase/` to the new version
2. Check if any build-tag surface files changed upstream
3. Update corresponding `_postgres.go` files if needed
4. Run `make test-all`
5. Update `UPSTREAM_VERSION`

**Rolling deploys and the function shims.** Each instance installs its own version of the [shims](#postgresql-function-shims) when the `pgpb:<hash>` marker in the database differs from its own. During a rolling update the old and the new version therefore replace each other's definitions at every start, until only the new version runs. This is harmless while the definitions stay compatible. When a release changes what a shim returns or means, finish the rollout before relying on the new behaviour (or stop the old instances first).

Most upstream changes won't touch translation-surface files. The build-tag architecture means untouched upstream files compile and work without modification.

## Development

```bash
# Start PostgreSQL
docker compose up -d

# Run PostgreSQL tests. PG_TEST_URL is required and has no default: it must
# point at a disposable server (the tests create and drop their own databases
# on it). With the compose service above:
PG_TEST_URL="postgres://pgpb:pgpb@localhost:5432?sslmode=disable" make test-pg

# Run SQLite tests (verify no regressions)
make test-sqlite

# Run both
make test-all
```

## License

MIT. See [LICENSE](LICENSE).

Portions derived from [PocketBase](https://github.com/pocketbase/pocketbase) by Gani Georgiev (MIT).
