# SQL and migration review checklist

Focus on production lock hazards, data corruption, rollout compatibility, and query security:

- **Locking and online DDL**: Flag table-rewriting or heavy-lock migrations on live tables, such as `CREATE INDEX` without `CONCURRENTLY` (PostgreSQL), `ADD CONSTRAINT` without `NOT VALID` followed by `VALIDATE CONSTRAINT`, adding `NOT NULL` columns with volatile defaults, or broad `LOCK TABLE` statements that block production reads/writes.
- **Zero-downtime rollout compatibility**: Check expand-and-contract safety—dropping or renaming columns/tables, tightening `NOT NULL`/`CHECK`/`UNIQUE` constraints, or narrowing column types while currently deployed application instances still read or write the old schema.
- **Data loss and batch safety**: Flag `UPDATE` or `DELETE` without a selective `WHERE` clause, unbounded backfills in a single transaction that cause lock contention or replication lag, destructive `DROP`/`TRUNCATE` without guards, and non-idempotent migrations that fail or corrupt data on retry.
- **Transaction semantics**: Watch for statements that trigger implicit commits (such as MySQL DDL inside a multi-statement transaction) or cannot run inside a transaction block (such as `CREATE INDEX CONCURRENTLY`), breaking migration runner assumptions.
- **Query correctness and security**: Check `NULL` three-valued logic (`= NULL` instead of `IS NULL`, `NOT IN (SELECT nullable_col)` yielding empty results), `LIMIT`/`OFFSET` without a deterministic `ORDER BY`, timezone-naive timestamp handling, and dynamic SQL string concatenation enabling SQL injection.
