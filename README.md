# migcheck

A Postgres migration that is instant on your laptop can lock a large production
table for minutes. migcheck runs the migration on a throwaway Postgres in Docker
and estimates whether it would block reads or writes for too long, before you
merge it.

<!-- demo GIF: docs/demo.gif -->

## A report

This changes the type of the primary key of `orders`, a table with an assumed 50
million rows in production:

```
./migcheck run testdata/corpus/alter_type.sql --schema testdata/shop/schema.sql --rows orders=50000000
```

```
BLOCKS  alter_type.sql

  ALTER TABLE orders ALTER COLUMN id TYPE bigint
  Lock:      ACCESS EXCLUSIVE on orders (blocks reads and writes)
  Lock:      SHARE on orders (blocks writes)
  Rewrite:   yes
  Measured:  423ms at 250k rows, 2.1s at 1M rows (grows with table size)
  Estimate:  ~111s at 50M rows

  Delayed:   404 of 621 queries at 1M rows

  Estimates come from synthetic data on this machine, not production.
```

"Measured" is what happened here, at two sizes. "Estimate" is extrapolated from
them. "Delayed" counts the queries that took more than 100 ms, among those sent
from half a second before the migration to half a second after it. It comes from
the run with the median count of the three at the larger size.

**Read the estimate as an order of magnitude.** The command above was run six
times in one day on the same laptop, and estimated from 111s to 4m12s. The
verdict was BLOCKS every time. See [how accurate it is](#how-accurate-is-it).

## Run it locally

You need Go 1.26 or newer and a running Docker.

```bash
git clone https://github.com/LucaFlorinMihai/migcheck
cd migcheck
go build ./cmd/migcheck
```

The commands below work in bash and in PowerShell, unless two are given.

Dump the schema as it is before the migration, then check the migration:

```
pg_dump --schema-only --no-owner --no-privileges -f schema.sql mydb
./migcheck run migration.sql --schema schema.sql --rows orders=50000000
```

Replace `mydb` with your database name or connection URL. migcheck never
connects to it; it only reads the files. Use the `pg_dump` of the Postgres
version that you pass to `--pg`. The first run also downloads the `postgres`
image.

**A check takes minutes.** On one laptop, a single `ADD COLUMN` took 2m08s with the
example schema, and a migration of a schema with four large tables took 5m16s.
migcheck has no time limit of its own.

| Option | Meaning | Default |
|---|---|---|
| `--schema file` | The schema before the migration | required |
| `--rows table=N` | Rows of a table in production; repeatable; `schema.table=N` outside `public` | 10000000 per table |
| `--seed file` | SQL that fills the tables; `:rows` is the size of the sample, see below | data generated from the schema |
| `--tx single\|none` | Run the file in one transaction, or statement by statement | `single` |
| `--max-block d` | How long reads or writes may be blocked, such as `500ms` or `2s` | `1s` |
| `--pg version` | Postgres version, 14 or newer; tested with 17 | `17` |
| `--format f` | `text`, `markdown` or `json` | `text` |

| Exit code | Meaning |
|---|---|
| 0 | OK: under the limit |
| 1 | BLOCKS: over the limit, or FAILS: the migration fails |
| 2 | Could not measure. There is no report, only an error on stderr |

**A backfill or a new constraint can give code 2**, which also fails a CI job.
Without `--seed`, that happens when:

- an `UPDATE`, `DELETE` or `MERGE` changes less than 10% of the generated rows of
  a table with over 1M rows in production (10M is assumed without `--rows`), and
  the verdict would be OK;
- the generated data rejects the migration, for example a new `UNIQUE` or
  `CHECK` constraint.

[Limits](#limits) lists other causes.

Pass `--seed` with SQL that fills the tables with data like yours. `:rows` is not
the production count but the size of the sample: first 250000, then 1000000, or
less if all the tables are smaller in production. For a migration of the
`customers` table of the example schema, this is enough:

```sql
INSERT INTO customers (id, email) SELECT g, 'customer' || g FROM generate_series(1, :rows) g;
```

With a seed the matched rows are not checked: one where a statement matches few
rows gives a low estimate, with no warning.

`--tx single` puts the whole file in one transaction, as many migration tools do.
`BEGIN` and `COMMIT` written in the file are kept in either mode. Statements such
as `CREATE INDEX CONCURRENTLY` cannot run in a transaction, so they need
`--tx none`:

```
./migcheck run testdata/corpus/create_index_concurrently.sql --schema testdata/shop/schema.sql --tx none
```

Files with a down section (goose, dbmate, sql-migrate) are refused: pass a file
with only the up statements.

migcheck removes its container when it finishes, also after Ctrl+C. If it was
killed, remove what is left. This removes every migcheck container, including one
of a run that is still going:

```bash
docker ps -aq --filter label=migcheck=1 | xargs -r docker rm -f -v
```

```powershell
docker ps -aq --filter label=migcheck=1 | ForEach-Object { docker rm -f -v $_ }
```

## Use it in CI

The GitHub Action checks the migrations that a pull request adds, writes the
report to the job summary and keeps it in one comment on the pull request.

```yaml
name: migcheck

on:
  pull_request:

permissions:
  contents: read
  pull-requests: write

jobs:
  migrations:
    runs-on: ubuntu-latest
    timeout-minutes: 60
    steps:
      - uses: actions/checkout@v7
        with:
          fetch-depth: 0
      - uses: LucaFlorinMihai/migcheck@main
        with:
          migrations: db/migrations/*.sql
          schema: db/schema.sql
          rows: |
            orders=50000000
```

See it on a [demo pull request](https://github.com/LucaFlorinMihai/migcheck-demo/pull/1): one migration is fine, the other would
block the table.

| Input | Meaning |
|---|---|
| `migrations` | Required. Glob of the migration files |
| `schema` | Required. Path of the schema file, read from the base commit |
| `rows` | One `table=N` per line |
| `seed` | Path of a seed file, read from the checkout |
| `tx`, `max-block`, `pg` | As the options above, with the same defaults |
| `token` | Token for the comment; defaults to `github.token` |

- **Never run it on `pull_request_target`.** That would run SQL from a pull
  request in a job with a write token. The Action refuses that event.
- The schema comes from the base commit, so it must be merged before the pull
  request that uses it, and kept up to date.
- Only files that the pull request **adds** are checked, not edited ones. Each is
  checked on top of the ones before it.
- `migrations` is a git glob from the root of the repository, without `{a,b}`.
  With up/down pairs, match only the up files: `migrations/*.up.sql`. A pattern
  that matches no file at all fails the job.
- Repositories whose migration files have a down section (goose, dbmate,
  sql-migrate) cannot be checked: every such file gives code 2.
- The job fails if a migration is BLOCKS or FAILS, or could not be measured.
- Every migration is a check of its own, which takes minutes. Set
  `timeout-minutes` for all of them, because migcheck has no time limit.
- A pull request from a fork gets the report in the job summary only.
- The runner needs Docker (use a Linux runner). The Action installs the Go
  version it needs with `actions/setup-go`, which stays on the `PATH` for later
  steps of the job.

## How it works

1. Starts Postgres in a throwaway container, reachable only from `127.0.0.1`,
   and loads the schema.
2. Runs the migration once on empty tables, to find the tables it uses.
3. Fills those tables, and the ones they refer to (or runs your `--seed`), at two
   sizes: normally 250k and 1M rows, less for tables that are smaller in
   production.
4. Runs the migration three times at each size, each time on a fresh copy, while
   200 queries per second read and update single rows by primary key. The queries
   are sent on a fixed schedule, so those that queue behind a lock are counted.
5. Records the locks on tables, views and materialized views (from `pg_locks`),
   the row locks taken by updates and deletes, and table rewrites. A lock taken in
   a transaction lasts until commit. The time of the `COMMIT` counts towards the
   last statement, so a quick one at the end can look slow.
6. Fits `duration = a + b × rows` and extrapolates to your row counts. If the
   fastest runs at the two sizes differ by 10 ms or less, the duration is treated
   as constant.

The verdict is BLOCKS if a lock on a table or view that blocks reads or writes, or
a row lock that blocks writes, is estimated to last longer than `--max-block`.

## How accurate is it?

Not very: in two runs of the [accuracy test](internal/check/accuracy_test.go),
the estimates were between 0.35 and 1.21 times the measured duration. Each
estimate is for 10 million rows, made from the usual runs at 250k and 1M, and is
compared with the median of three runs with 10 million rows loaded.

First run:

| Migration | Estimate | Measured | Estimate / measured |
|---|---|---|---|
| alter_type | 23.218s | 1m6.272s | 0.35 |
| set_not_null | 587ms | 679ms | 0.87 |
| create_index | 7.545s | 8.173s | 0.92 |

Second run, two hours later:

| Migration | Estimate | Measured | Estimate / measured |
|---|---|---|---|
| alter_type | 41.87s | 1m8.656s | 0.61 |
| set_not_null | 951ms | 1.171s | 0.81 |
| create_index | 9.89s | 8.197s | 1.21 |

- In the second run `set_not_null` was reported OK under the 1s limit, with the
  "not certain" warning, and then took 1.17s. That was the wrong verdict.
- The second time, the runs at 250k and 1M rows were slower, and so was
  `set_not_null` at 10 million. The cause was not found.

Both on a Windows laptop with Docker Desktop (12 logical CPUs, 8 GB of memory).
Estimate and measurement come from the same machine, so this says nothing about
the difference between your machine and your production server.

## Limits

**The estimate**

- It depends on this machine and on the width of the rows. Generated text can be
  wider than yours, or narrower.
- The test data probably fits in memory. Your production data may not, which
  makes the estimate optimistic.
- The model is linear. Work whose cost per row rises with the table, as a sort
  can, can be underestimated. The table rewrite measured above was.
- Long transactions in production, which can keep a migration waiting for its
  lock while other queries queue behind it, are not simulated.
- There are three runs at each size. A difference of up to 10 ms between the
  fastest ones counts as noise.
- An OK carries the warning "this OK is not certain" when the worst case passes
  the limit. That is the larger of two values: the fastest run at the larger size,
  scaled in proportion to the rows, and the estimate with a margin. The margin is
  1.5 times for a duration that grows, and 3 times if the statement rewrites a
  table. It is there because the measurements above took up to 1.23 times (a
  scan) and 2.9 times (the rewrite) as long as estimated.
- The warning also appears for harmless migrations on very large tables (for
  `ADD COLUMN`, somewhere above 100 million rows) and with many statements in one
  transaction.
- The worst case is not a bound. The margins come from three migrations on one
  laptop, and production does not have the conditions of the measurement. The
  false OK above (`set_not_null`) was recorded before the margin existed: its worst
  case was 1.02s, and it took 1.17s. The cause was not established.

**What is not seen**

- Statements that Postgres refuses inside a transaction are watched from another
  connection every 10 ms, so a very short lock can be missed.
- **Locks on sequences, and on an index without its table, are not tracked.**
  After `ALTER SEQUENCE` in a transaction, `nextval` waits until commit, and so do
  the inserts that call it. After `ALTER INDEX ... SET TABLESPACE`, reads of the
  table wait. If a long statement follows in the same transaction, the verdict can
  still be OK.
- `REINDEX TABLE` is shown as "blocks writes". It also locks the indexes, so reads
  of the table wait too.
- Inside a function or a `DO` block, a `REINDEX` of a materialized view, or a
  `CLUSTER` of one without rows, is not noticed, and the verdict can be OK.
- Views, and tables without a primary key, get no queries.

**Data generation**

- It stops and asks for `--seed` when it cannot make valid rows: a `CHECK` that
  the generated values break, custom and other unsupported types, partitioned
  tables, cycles of foreign keys, foreign keys that share a column and need
  different values, or foreign keys on generated columns.
- Generated rows have no NULLs, so `SET NOT NULL` passes here even if production
  has some.
- Changes made inside called functions, by `ON CONFLICT DO UPDATE`, or by `DO`
  blocks that build SQL from pieces are not checked against the generated data:
  if they match few of the made-up rows, the estimate can be too low.

**Verdicts that can surprise**

- `REINDEX SCHEMA`, `REINDEX DATABASE` and a `CLUSTER` without a table need
  `--tx none`. Every table of the schema file has to be filled for them.
- A `DO` block or procedure with its own `COMMIT` gives code 2, because it cannot
  be measured. In a transaction it FAILS, because Postgres refuses it there: in a
  `BEGIN ... COMMIT` of the file, or with `--tx single` if the file has none.
  Check the statement inside it on its own.
- A migration gives code 2 when it needs something that a schema dump does not
  carry:
  - a role: add `CREATE ROLE name;` to the end of the schema file, with `SUPERUSER`
    if the migration uses `SET ROLE`;
  - an extension that the `postgres` image does not have;
  - the rows of a materialized view that it reads, or refreshes with
    `CONCURRENTLY`: add `REFRESH MATERIALIZED VIEW public.name;` to the end of the
    schema file. That does not help in the case of the next point;
  - the name of your database, as in `GRANT ... ON DATABASE`, `ALTER DATABASE` or
    `REINDEX DATABASE name`.
- **Materialized views have no size here, not even with `--seed`.** A migration
  that would be OK gives code 2 if it reads, indexes or rebuilds one while it holds
  a lock that blocks. Examples are the refresh of a view that reads another
  materialized one, a `CLUSTER` or `REINDEX` of one, and a `DROP VIEW` or
  `ALTER TABLE` followed in the same transaction by a query of one, or by an
  `ANALYZE` without a table. Give such a query or `ANALYZE` its own transaction.

**GitHub Action**

- It does not comment on GitHub Enterprise Server.

## License

[MIT](LICENSE)
