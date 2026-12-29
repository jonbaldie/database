# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.2.25] - 2026-12-29

### Fixed

- Cross-namespace `CREATE TABLE` and `ALTER TABLE ... ADD FOREIGN KEY` statements now require `SCHEMA_MANAGEMENT` on each referenced namespace before catalog lookup. Same-namespace foreign keys remain unchanged.

## [0.2.24] - 2026-12-25

### Changed

- Built with Go 1.26.12 to pass the vulnerability check.
- Cached folded character comparison keys across `LIKE` pattern rows so the matcher builds each value rune key at most once per evaluation and each pattern rune key once per literal row.

### Fixed

- Checked the catalog revision under lock before committing row batches. Conflicted batches no longer write rows that reappear after a restart.
- Published the replacement checkpoint and rotated the WAL before updating `tables.meta` on `DROP TABLE`. A crash during a drop no longer breaks startup.
- Framed WAL records in one write. On startup, recovery truncates `wal.log` to the last committed boundary when the final record is incomplete or has an invalid checksum with no valid record after it. Mid-log corruption still fails startup, and validation commands stay read-only.
- Verified global checkpoint SHA-256 digests before decoding rows, bounded checkpoint row and column allocations by remaining bytes, and capped total backup extraction at 16 GiB.
- Rejected control characters, `/`, `\`, `,`, and `;` in SQL identifiers. Kept quoted database names with dots intact during lookup, encoded `tables.meta` as versioned JSON (`#tables-meta/v2`), and hashed legacy per-table checkpoint filenames inside `rows/` while keeping the global checkpoint at `rows/checkpoint.dat`.
- Throttled repeated failed logins per account with an escalating delay from 100 ms up to 30 s. A successful login resets the count. The server also resets the count after more than five minutes without a failed login.
- Rejected archive entries that resolve to `..` or outside the extraction directory during `restore`, `backup inspect`, and `upgrade`.
- Set fixed read-header (5 s), read (10 s), write (30 s), and idle (60 s) timeouts on the diagnostics HTTP server.
- Shipped a `1777` `/tmp` directory in the scratch OCI image so backup, restore, upgrade, and sort-spill operations run in containers without `TMPDIR`.
- Enforced a 10 s pre-authentication handshake deadline that extends for login-throttle waits. Capped pre-authentication packets at 128 KiB, and read packet frames incrementally instead of pre-allocating the declared frame length.
- Enforced configured statement and aggregate execution memory limits across joins, set operations, `DISTINCT`, `GROUP BY`, window functions, CTEs, cached `IN` subqueries, derived tables, and spill buffers. Detached trimmed and binary substrings from larger source buffers.

### Upgrade note

- Older releases cannot read the `#tables-meta/v2` format written by this release in `rows/tables.meta`. Data directories updated by this release will not start on older releases. To return to an older release, restore a backup made before upgrading. This discards changes made after that backup.

## [0.2.23] - 2026-12-09

### Fixed

- Accepted valid multi-frame packets longer than 16 MiB.
- Rejected the reserved namespace names `mysql`, `performance_schema`, and `sys` on `CREATE DATABASE`.
- Left the session database unset when the handshake names an unknown database. The connection is no longer refused.
- Passed the query operator recorder through execution. `EXPLAIN ANALYZE` and live explanations now report the point lookup that ran.
- Removed namespace grants with the identifier rule. `DROP DATABASE` now clears grants even when the case differs.
- Kept point lookups out of limited selects. `LIMIT` and `OFFSET` now apply.
- Encoded unsigned `LONG` results in the binary protocol, including streamed result validation.
- Required the observation right for `EXPLAIN FOR CONNECTION` reads.
- Reported the `DECIMAL` scale in column metadata.
- Routed every unknown-column error through one constructor. Errors now carry the correct clause text and error numbers. Unknown window errors use 3579.
- Reported duplicate columns with error 1110 instead of the unknown-column error.
- Reported ambiguous `WHERE` and `ON` columns with error 1052 and the correct clause text.
- Grouped and joined mixed `INT` and `DECIMAL` values by equality across `GROUP BY`, `DISTINCT`, hash joins, ordering, and set operations.
- Rendered `TIMESTAMP` values in the session time zone through aggregates, subqueries, and composed results, with one conversion in each direction.
- Used one length-prefixed row key for composite primary keys in catalog and storage.
- Refused stale batched catalog publishes that would overwrite newer committed state.

### Fixed

- Reported the first newly generated `AUTO_INCREMENT` value as the OK-packet last insert ID for `INSERT`, `INSERT ... SELECT`, and `REPLACE` statements, through text and prepared execution. Statements that generate no value report zero. An explicit zero is stored and reported as zero.

## [0.2.22] - 2026-11-08

### Fixed

- Preserved committed rows when a process stops during a WAL transaction, including table replacements.

### Upgrade note

- Older releases cannot read WAL transaction markers written by this release. Backups made after upgrading can contain these markers and may not work with older releases. To return to an older release, restore a backup made before upgrading. This discards changes made after that backup.

## [0.2.21] - 2026-11-05

### Changed

- Updated `golang.org/x/text` to v0.41.0 to address GO-2026-6629.

### Fixed

- Applied transaction checks and commit rules when session variables are set to `DEFAULT`.
- Preserved open transactions when `autocommit` is set to `ON` while it is already on.

## [0.2.20] - 2026-10-31

### Added

- Allowed port 0 for listeners and reported the bound MySQL address in the ready event.
- Added the bound MySQL address to successful serve result details.

### Changed

- Built with Go 1.26.10 to fix a standard library vulnerability.
- Skipped unused scan byte accounting when query execution does not collect metrics.

### Fixed

- Closed result resources when row delivery cannot start, including after a metadata error.
- Removed the index coverage opportunity from covering index scan explanations.
- Classified startup errors as corruption only when the catalog reports corruption.

## [0.2.19] - 2026-10-11

### Changed

- Built with Go 1.26.9 to fix standard library vulnerabilities.
- Streamed result rows during `EXPLAIN ANALYZE` like ordinary `SELECT` queries to stay within session memory limits.

### Fixed

- Used the linked build version for `SELECT VERSION()`, `@@version`, and `EXPLAIN FORMAT=JSON` reports instead of a development default.
- Wrote the `serve` ready lifecycle record, with the `UNSAFE_NON_TLS_LISTENER` warning, to standard error at ready time in operator result mode, instead of reporting the warning only after shutdown.
- Returned MySQL 8.4 error 1146 (`ER_NO_SUCH_TABLE`, SQLSTATE `42S02`) for `CREATE INDEX`, `ALTER TABLE`, `DROP INDEX`, and `RENAME TABLE` on missing tables.
- Preserved declared column types on `information_schema` views so numeric columns sort and compare as integers.
- Exposed contracted metadata columns for `information_schema.TABLES` and `information_schema.COLUMNS`.
- Permitted `ALTER TABLE ... ALTER INDEX` to change visibility of unique constraint keys, and persisted index visibility changes across restarts.
- Prevented races between statement execution registration and live query explanation reporting.
- Kept `database serve` progress reporting within its closed vocabulary and included instance identity, ready and stopping timestamps, and shutdown reason in success details.
- Returned specific MySQL 8.4 error numbers (1091, 1176, 1070, 3822, 1826, 6125, 1824, 3734, 3820) for schema-change and constraint definition failures.
- Merged `LEAST` and `GREATEST` result types so return values match planned column metadata.

## [0.2.18] - 2026-10-07

### Changed

- Sped up predicate evaluation on stored numeric row values.

### Fixed

- Returned MySQL error 1153 (`ER_NET_PACKET_TOO_LARGE`, SQLSTATE `08S01`) for an inbound command larger than `max_allowed_packet` before closing the session, instead of resetting the connection.

## [0.2.17] - 2026-10-04

### Added

- Added the MySQL 8.4 columns to the constraint and `STATISTICS` views in `information_schema`.

### Changed

- Routed `--format` and `--result` operator output through one result builder, so JSON results from `init`, `config`, and `serve` are complete `database.operator.result/v1` objects.

### Fixed

- Enforced `--idle-session-timeout-ms` and `--idle-in-transaction-timeout-ms`, and reported their values in the matching session variables.
- Reported a missing or uninitialized data directory for `database serve` as a precondition failure with the same exit code in each output mode.
- Printed a `database.operator.result/v1` failure result for an invalid `database init` with `--result=json`, and a human result without it.
- Reported `"state": "stopped"` and the `preflight`, `initializing`, and `validating` phases for `database init`.
- Emitted the `preflight` and `validating` phases for `database data validate` instead of `reading`.
- Rejected `SET time_zone='-14:00'` with MySQL error 1298.
- Returned SQLSTATE `42000` with error 1461 when the prepared statement limit is reached.
- Rejected a column-level `CHECK` that references another column with MySQL error 3813.
- Rejected foreign keys with incompatible child and parent column types with MySQL error 3780.
- Let `DROP INDEX` remove a `UNIQUE` key defined in `CREATE TABLE`.
- Listed `PRIMARY` first, then unique keys, then other keys in `SHOW INDEX` and `information_schema.STATISTICS`.
- Reported the `Null` column of `SHOW INDEX` correctly and filtered `SHOW INDEX ... WHERE` on displayed values.
- Merged `IF` result argument types so all rows share one type.
- Kept temporal kind and collation across subquery boundaries in comparisons.
- Keyed row locks and point lookups by the canonical table identity instead of the statement spelling.

## [0.2.16] - 2026-09-30

### Fixed

- Registered `SIGINT` and `SIGTERM` handlers before reporting the server ready, so an immediate stop still completes a clean shutdown.
- Normalized access failures from online backup and shutdown operations to a single `connection failed` diagnostic.
- Replaced physical file names, paths, and hashes in data inspection and validation results with logical component names, and added `checked_at` to validation results.

## [0.2.15] - 2026-09-27

### Changed

- Improved MySQL packet framing and streaming for text and binary result rows.

### Fixed

- Classified unreadable or corrupt backups as `invalid_artifact` during JSON restore and reported the target state.

## [0.2.14] - 2026-09-23

### Added

- Supported catalog `SHOW` statements with `FROM`, `IN`, `FULL`, and `WHERE` clauses.
- Supported `SHOW CHARACTER SET` and `SHOW COLLATION`.
- Supported `FOR GROUP BY` clauses in index hints.

### Fixed

- Enforced the `CREATE USER` credential policy at instance initialization (`database init`).
- Rejected passwords outside 12 through 1,024 bytes and invalid account names before modifying the data directory.
- Rejected non-ASCII characters after the first character in account names for `CREATE USER`.
- Resolved namespace visibility consistently across authentication, `USE`, schema metadata, grants, and DDL statements.
- Returned MySQL error 1044 or 1049 for hidden and missing namespaces.
- Read point lookups from the active transaction snapshot rather than only durable store indexes.
- Preserved visibility of staged updates and deletes for primary key queries.
- Resolved `SHOW INDEX FROM <table> FROM <db>` and `SHOW COLUMNS FROM <table> FROM <db>` against the specified database.
- Validated existing rows when `CREATE UNIQUE INDEX` or `ALTER TABLE ... ADD UNIQUE INDEX` creates a unique index.
- Merged argument types for `IFNULL` and `COALESCE` expressions so column metadata matches subsequent row values.
- Computed outer expression metadata for composed aggregate projections.
- Skipped quoted string literals when parsing aggregate and window function calls in SQL clauses.
- Matched substrings by active collation in `REPLACE` for non-binary string arguments.
- Formatted ordering directions as lowercase `asc` or `desc` in `EXPLAIN` output.

### Removed

- Removed the unused `internal/engine` package so all SQL execution uses the unified MySQL wire engine.


## [0.2.13] - 2026-09-18

### Fixed

- Returned MySQL error 1064 instead of ending the server process for a
  statement that stops immediately after its target keyword, such as
  `SELECT FROM`, or that carries a trailing dotted part, such as
  ``SELECT 1 FROM `t` .``. The identifier reader indexed the first byte of an
  empty value, so any authenticated account could stop every session.
- Enforced statement deadlines cooperatively during scalar `LIKE` evaluation
  so long inputs and wildcards cannot block the server or ignore cancellation.

## [0.2.12] - 2026-09-13

### Added

- Supported `AUTO_INCREMENT` on one indexed integer column per table. An
  omitted value, `NULL`, or `DEFAULT` takes the next value, starting at `1`. An
  explicit positive value at or above the next value advances the sequence.
  Deletes do not reuse values, and `TRUNCATE TABLE` resets the sequence.
- Supported the column-introspection statements `SHOW [FULL] COLUMNS FROM|IN`,
  `SHOW [FULL] FIELDS FROM|IN`, `DESCRIBE`, and `DESC`, and supported
  `SHOW [SESSION|GLOBAL] STATUS` with `LIKE` filtering. `SHOW FULL COLUMNS`
  reports the session account's namespace grants in the `Privileges` column.

### Fixed

- Accepted double-quoted string literals in projections, predicates, and
  `INSERT ... VALUES` instead of failing with MySQL error 1064.
- Preserved bytewise `LOCATE` matching and byte offsets for binary operands.
- Preserved binary semantics through `REPLACE`, `REVERSE`, `LTRIM`, `RTRIM`,
  `TRIM`, `UPPER`, `LOWER`, and `CHAR_LENGTH`.
- Made `SUBSTRING` byte-exact for binary arguments while keeping character
  semantics for text.
- Returned `NULL` from database functions when no database is selected.
- Advanced the auto-increment counter when `UPDATE` or an
  `ON DUPLICATE KEY UPDATE` conflict sets an explicit positive value, instead
  of allocating a duplicate value on a later `INSERT`.
- Updated every foreign key's referenced table name when a parent table is
  renamed, including self-referencing and cross-namespace references.

## [0.2.11] - 2026-09-10

### Fixed

- Accepted carriage returns at SQL keyword boundaries, including CRLF input.
- Ignored locking marker text inside quoted strings when detecting read-only
  statements.
- Preserved bytewise semantics for `CAST AS BINARY` comparisons, distinct
  values, aggregate keys, and set or subquery comparisons.
- Preserved bytewise `LIKE` matching for binary values instead of folding case.
- Preserved temporal type metadata for current-time projections.
- Preserved binary result semantics through `CONCAT` and `SUBSTRING`.

## [0.2.10] - 2026-09-09

### Added

- Accepted the remaining MySQL cast destinations in `CAST` and `CONVERT`: `BINARY` with its optional length, `DOUBLE`, `REAL`, `FLOAT`, `DATE`, `DATETIME` and `TIME` with their optional fractional-second precision, and `YEAR`. A temporal or approximate-numeric result advertises the target family's wire metadata, a temporal source contributes its date or clock part to a narrower target, and a malformed or out-of-range value still fails with the family's MySQL error identity.

### Fixed

- Dropped a table's durable rows and indexes with `DROP TABLE` instead of keeping them until a later `CREATE TABLE` of the same name adopted them.
- Accepted `LIKE 'pattern' ESCAPE ''` as disabling the escape character instead of failing with error 1064.
- Returned the BIGINT result for `DIV` by a floating-point value when the truncated quotient equals `MaxInt64`, instead of a false overflow error 1690.
- Prevented the overflow guard for `MinInt64 * -1` from trapping on x86_64; the expression now returns `MinInt64` as MySQL does.
- Persisted `ALTER TABLE` changes that modify only a column type or nullability so they survive a graceful restart.
- Reported MySQL error 1452 for foreign key violations on new or changed child rows in self-referencing tables, including orphan `INSERT` values, instead of MySQL error 1451, which stays reserved for deleted or updated parent rows.
- Rejected `DROP DATABASE` with MySQL error 3730 when a table in the database is referenced by a foreign key constraint in another database, instead of dropping it and leaving the child table's constraint pointing at an unknown database.
- Renamed the column references held by `PRIMARY KEY`, `UNIQUE`, and `FOREIGN KEY` constraints when `ALTER TABLE ... RENAME COLUMN` or `CHANGE COLUMN` renames a column, instead of failing with MySQL error 1072 or publishing constraints that name a column that no longer exists.
- Negated unsigned values in the signed `BIGINT` domain: a value at or below `MaxInt64 + 1` negates to a signed result, and only a value above that fails with MySQL error 1690, instead of rejecting every unary minus on an unsigned value.

## [0.2.9] - 2026-09-08

### Fixed

- Returned a DECIMAL result for `DIV` when the truncated quotient exceeds the signed 64-bit range, instead of MySQL error 1690.
- Resolved SELECT aliases that appear inside larger `ORDER BY` expressions.
- Treated negative integer literals in `ORDER BY` and `GROUP BY` as constant expressions rather than column ordinals.
- Rounded `DOUBLE` values half away from zero.
- Evaluated indexed column comparisons in cross-join `WHERE` clauses against columns from other tables.
- Allowed non-aggregated columns that are functionally dependent on a grouped primary key or unique NOT NULL key.
- Stripped `--`, `#`, and in-statement `/* */` comments from SQL before dispatch.
- Clamped empty window `ROWS` frames so frame bounds do not move backwards.
- Rejected unsupported `FULL JOIN` and `NATURAL JOIN` instead of parsing them as table aliases.
- Preserved `WHERE` clauses in `EXISTS` subqueries that omit `FROM`.
- Enforced grant authorization for cross-database operations.
- Rejected `TRUNCATE TABLE` on parent tables referenced by foreign keys with MySQL error 1701.

## [0.2.8] - 2026-09-07

### Fixed

- Recognized `UNIQUE` table constraints without whitespace before opening parentheses in `CREATE TABLE` and `ALTER TABLE` statements.
- Returned an empty result set for queries combining `ORDER BY` with `LIMIT 0` while preserving column metadata.

## [0.2.7] - 2026-09-04

### Added

- Added root `Dockerfile` exposing MySQL (3306) and diagnostics (8080) ports for general usage.
- Added `dev.Dockerfile` configured with development toolchain and utilities.

### Fixed

- Forwarded bare `data validate`, `data inspect`, and `upgrade` CLI commands directly to command handlers, reporting `invalid_input` (exit code 2) when required inputs are missing.
- Classified concurrent `database serve` on an already-serving data directory as `precondition` (exit code 3).
- Classified `database restore` targeting a non-empty directory as `precondition` (exit code 3).
- Populated required operator facts in terminal `details` for `backup inspect`, `restore`, and `upgrade` JSON results.
- Inspected active directory lock `.running.lock` during `data inspect` to report state as `serving` when the server is actively running.

## [0.2.6] - 2026-09-04

### Fixed

- Checked `chmod`, `write`, `sync`, and `close` errors during instance upgrade
  file creation to prevent metadata corruption.
- Returned an empty string for `SUBSTRING` when a negative start position
  exceeds the string length.
- Returned the 1-based start index for `LOCATE` when the searched needle is an
  empty string.
- Supported `DIV` integer division on unsigned operands exceeding `MaxInt64`
  and preserved the unsigned integer domain.
- Preserved the unsigned integer domain in `%` and `MOD` operations and
  rejected negative remainder results with error 1690.
- Rejected `DROP TABLE` on parent tables referenced by foreign keys with MySQL
  error 3730.
- Encoded `BIT` column results as packed bytes over the MySQL wire protocol.
- Supported `ORDER BY` and `LIMIT` clauses on `DELETE` statements.
- Accepted `CHECK(expr)` constraints without whitespace preceding the opening
  parenthesis.
- Bound `LIKE` wildcard matching to prevent exponential backtracking.
- Formatted `DOUBLE` numeric values without exponential scientific notation
  when within standard display precision.
- Parsed mixed outer join chains combining `LEFT JOIN` and `RIGHT JOIN`.
- Exposed diagnostics through `SHOW WARNINGS`.
- Evaluated `UPDATE` and `DELETE` `WHERE` clauses using relational expressions.
- Compared `BINARY` and `VARBINARY` column values bytewise.
- Evaluated scalar subqueries within comparison and `WHERE` predicates.
- Supported arithmetic expressions on aggregate function projections.
- Reported MySQL error 1364 when non-nullable columns without default values
  are omitted from `INSERT` statements.
- Supported explicit `DEFAULT` values in `INSERT INTO ... VALUES` expressions.
- Evaluated multi-column `UPDATE` assignment expressions sequentially from left
  to right.
- Preserved `NULL` frame bounds in window function range specifications.
- Supported empty value lists in `INSERT INTO table VALUES ()`.
- Enforced out-of-range bounds on unsigned arithmetic expressions.
- Made `LIKE` pattern comparisons accent-insensitive under `utf8mb4_0900_ai_ci`.

## [0.2.5] - 2026-08-28

### Fixed

- Accepted `FOREIGN KEY ... REFERENCES table(column)` when no space precedes
  the column list.
- Evaluated `NOW()`, `CURDATE()`, `VERSION()`, and `DATABASE()` in ordinary
  expressions, not only as a whole-statement `SELECT`.
- Stripped trailing spaces from `CHAR` values on store so retrieval matches
  MySQL CHAR.
- Padded `BINARY(n)` values with `0x00` to the declared width.
- Ran `information_schema` `SELECT` through the relational engine so `WHERE`,
  `ORDER BY`, `GROUP BY`, `LIMIT`, and aliases work.
- Added contracted `information_schema` views: `STATISTICS`,
  `TABLE_CONSTRAINTS`, `KEY_COLUMN_USAGE`, `REFERENTIAL_CONSTRAINTS`,
  `CHECK_CONSTRAINTS`, `CHARACTER_SETS`, `COLLATIONS`, `ACCOUNTS`,
  `ACCOUNT_GRANTS`, and `PROCESSLIST`.
- Accepted `SHOW GRANTS`, `SHOW GRANTS FOR CURRENT_USER`, and
  `SHOW GRANTS FOR 'name'`.
- Matched `LIKE` with the column collation so `utf8mb4_bin` is case-sensitive.
- Returned MySQL error 1267 for mixed `utf8mb4_0900_ai_ci` and `utf8mb4_bin`
  column comparisons.
- Compared `DATE` and `DATETIME` as temporal values so a date equals the same
  calendar day at midnight.

## [0.2.4] - 2026-08-27

### Changed

- Used hash joins for supported equality predicates. Work now grows with input
  rows and output rows instead of every left and right row pair.
- Used indexed parent keys, direct lock-resource lookups, staged insert key
  maps, and one-pass predicate parsing. These changes remove quadratic scans
  from normal validation, locking, batch insert, and parsing paths.
- Kept ordered indexes between queries and used index bounds. Full scans no
  longer sort all rows for each query, and bounded scans can start and stop at
  the range limits.
- Evaluated supported window functions with linear partition passes after
  sorting.
- Applied durable point updates as deltas instead of full-table copies. Row-only
  writes no longer rebuild unchanged catalog metadata and indexes.
- Streamed backup and restore data with bounded buffers instead of reading
  complete data sets into memory.
- Added atomic checkpoints and safe WAL prefix removal. Startup now replays only
  changes after the latest valid checkpoint.

## [0.2.3] - 2026-08-26

### Fixed

- Rebuilt the primary-key index after same-length rewrites so `REPLACE` then
  point `UPDATE` changes the replaced row.
- Calculated `INSERT` and `UPDATE` assignment expressions instead of storing
  the source text.
- Rejected character-to-numeric predicates without an explicit cast.
- Applied the 64-scalar identifier limit to `SAVEPOINT` and CTE names.
- Accepted extra spaces in supported transaction statements.
- Added `LIKE` for scalar expressions, `WHERE`, `SHOW TABLES LIKE`, and
  `SHOW DATABASES LIKE`.

## [0.2.2] - 2026-08-20

### Fixed

- Preserved control bytes in durable row values during WAL replay by using
  length-prefixed WAL fields.
- Validated transaction changes before WAL publication so rejected duplicate
  writes do not corrupt state after a restart.
- Replayed primary-key updates using the old key and corrected unique-index
  handling for nullable, composite, and no-primary-key tables.

## [0.2.1] - 2026-08-20

### Fixed

- Bounded scalar-expression parser recursion (nested parentheses, `NOT`
  chains, and unary `+`/`-` runs) to stop an unrecoverable stack-overflow
  crash from a single query, reachable within the default `max_allowed_packet`
  size. Excessive nesting now fails with the MySQL
  `ER_STACK_OVERRUN_NEED_MORE` (1436) error identity instead of crashing the
  server.

## [0.2.0] - 2026-08-13

### Added

- MySQL wire tests for text and prepared statements, settings, accounts,
  transactions, locks, cancellation, restart durability, and Query explanation.
- Required vulnerability checks and a required Go Report Card A+ check.

### Changed

- Replaced the first-page project description with a developer trial that uses
  a supported Go client, a prepared query, and Query explanation.
- Routed text, prepared, settings, account, and Query explanation work through
  one normalized statement policy. Removed the old statement execution paths.
- Updated the Go toolchain and dependencies to remove known reachable Go
  standard library vulnerabilities.
- Clarified the Query explanation documentation checks and the classification
  of conformance evidence.

### Notes

- v0.2.0 is experimental. It does not claim production readiness or complete
  MySQL compatibility beyond the documented contracts.
- Data and backup compatibility remain `0.1.x`. The MySQL application
  compatibility profile remains `0.1`. This release does not require a data
  upgrade.

## [0.1.0] - 2026-08-03

### Added

- First public release of the experimental single-node database server in Go.
- MySQL 8.4 classic-protocol application profile with `caching_sha2_password`
  authentication, text and prepared execution, and explicit failure for
  unsupported protocol features.
- Documented MySQL 8.4.11 SQL subset for namespaces, tables, B-tree indexes,
  constraints, CRUD, joins, subqueries, CTEs, set operations, aggregates,
  windows, transactions, catalog metadata, and account administration.
- Versioned query explanation contract (JSON format `1` and stable tabular
  projection), including plan-only, analyzed, and live snapshot modes.
- Operator command family: `init`, `serve`, `shutdown`, `backup`, `restore`,
  `upgrade`, `config validate`, `data validate`, `data inspect`, and `version`.
- Closed server configuration and session settings registries with bounded
  defaults.
- Diagnostics listener for `/live`, `/ready`, and `/metrics`, plus structured
  lifecycle events.
- Native release artifacts for `darwin/arm64`, `linux/amd64`, and `linux/arm64`,
  plus a multi-architecture OCI image index.
- Public conformance, compatibility, distribution, and performance acceptance
  evidence under `docs/`.

### Notes

- v0.1.0 is experimental. It does not claim production readiness or complete
  MySQL compatibility beyond the documented contracts.
- Parent delivery map: https://github.com/jonbaldie/database/issues/1

[0.2.22]: https://github.com/jonbaldie/database/compare/v0.2.21...v0.2.22
[0.2.21]: https://github.com/jonbaldie/database/compare/v0.2.20...v0.2.21
[0.2.20]: https://github.com/jonbaldie/database/compare/v0.2.19...v0.2.20
[0.2.19]: https://github.com/jonbaldie/database/compare/v0.2.18...v0.2.19
[0.2.18]: https://github.com/jonbaldie/database/compare/v0.2.17...v0.2.18
[0.2.17]: https://github.com/jonbaldie/database/compare/v0.2.16...v0.2.17
[0.2.16]: https://github.com/jonbaldie/database/compare/v0.2.15...v0.2.16
[0.2.15]: https://github.com/jonbaldie/database/compare/v0.2.14...v0.2.15
[0.2.14]: https://github.com/jonbaldie/database/compare/v0.2.13...v0.2.14
[0.2.13]: https://github.com/jonbaldie/database/compare/v0.2.12...v0.2.13
[0.2.12]: https://github.com/jonbaldie/database/compare/v0.2.11...v0.2.12
[0.2.11]: https://github.com/jonbaldie/database/compare/v0.2.10...v0.2.11
[0.2.10]: https://github.com/jonbaldie/database/compare/v0.2.9...v0.2.10
[0.2.9]: https://github.com/jonbaldie/database/compare/v0.2.8...v0.2.9
[0.2.8]: https://github.com/jonbaldie/database/compare/v0.2.7...v0.2.8
[0.2.7]: https://github.com/jonbaldie/database/compare/v0.2.6...v0.2.7
[0.2.6]: https://github.com/jonbaldie/database/compare/v0.2.5...v0.2.6
[0.2.5]: https://github.com/jonbaldie/database/compare/v0.2.4...v0.2.5
[0.2.4]: https://github.com/jonbaldie/database/compare/v0.2.3...v0.2.4
[0.2.3]: https://github.com/jonbaldie/database/compare/v0.2.2...v0.2.3
[0.2.2]: https://github.com/jonbaldie/database/compare/v0.2.1...v0.2.2
[0.2.1]: https://github.com/jonbaldie/database/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/jonbaldie/database/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/jonbaldie/database/releases/tag/v0.1.0
