---
name: db-migration
description: Add or change SQLite schema (tables, columns, indexes) in internal/store. Use for any persistent data model change.
---

# Adding a schema migration

1. List `internal/store/migrations/`. Create the next file, `NNNN_short_name.sql`, with a 4-digit, zero-padded number one higher than the last.
2. Migrations are **forward-only and immutable**. Never edit a migration that already exists; write a new one instead.
3. Write SQL that SQLite (modernc.org/sqlite) accepts.
   - Use `STRICT` tables.
   - Primary keys are hex `TEXT`. Timestamps are `INTEGER` unix ms, in UTC.
   - Use `FOREIGN KEY … ON DELETE CASCADE` where ownership is clear.
   - Add indexes for every query path, for example `messages(room_id, created_at)`.
   - SQLite's `ALTER TABLE` is limited. To change a column, use the create-copy-drop-rename pattern inside the migration.
4. The migrator applies each file in a transaction and records it in `schema_migrations`. Don't add `BEGIN`/`COMMIT` in the file.
5. Add or update typed methods in `internal/store`.
   - Use parameterized queries only.
   - Writes go through the single-connection writer DB, and reads through the reader pool.
6. Add store tests against a fresh temp-dir DB. At least one test must run all migrations from zero.
7. Run `go test -race ./internal/store/...`, then `make test`.
