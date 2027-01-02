# Changelog

## [6.7.0] — Unreleased

### Added

- **`KeepReady`**: does a piece of work, such as to ask for `Kept`, when the database was opened and
  after each commit that changed what it read. So nobody waits because they are the first to ask. It
  runs in the background, and who writes does not wait for it.
- **`KeptMemory`**: how much memory the records of `Kept` take, and the limit.

## [6.6.0] — Unreleased

### Added

- **`KeepColumns`**: the fields of records in memory as columns, to count, filter, join and find the
  first ones over all of them. They follow the records of `Kept` and work out only what changed. With
  80,000 records, an answer right after a change takes about 1 to 2 ms. Nothing is stored in the file.

## [6.5.0] — Unreleased

### Added

- **Ordered indexes**, of several fields: `with=Name+ID` in the tag of a field. They give a list in
  its order, a page at a time, and the records with some values in the order of others. With 80,000
  records, 100 of them in order take about 0.5 ms, and sorting them all about 500 ms.
  `Find`, `One`, `Range` and `AllByIndex` use them by name, such as `Group+Name`, with
  `rainstorm.Values`.
- **`Node.IDs`**: the IDs of records by an index, in its order, without reading the records. A type of
  your own that implements `Node` or `Finder` needs the new method.

## [6.4.0] — Unreleased

### Added

- **`Node.Kept`**: all records of a bucket, kept in memory in a form of your own. After a write it
  reads only the records that changed. With 80,000 records, one change costs under 1 ms, and
  reading them all about 250 ms. Each transaction gets exactly what it sees, also an older one and one
  that wrote. A type of your own that implements `Node` needs the new method.
- **`KeepMemory`**: the limit of the memory that `Kept` takes. The default is 256 MiB. Nothing is
  kept until `Kept` is used.

## [6.3.2] — Unreleased

### Fixed

- **Indexed numbers with decimals, booleans, and other values that the codec encodes, in a
  database with the AES codec.** They were encrypted before they were indexed, and the same
  value gives other bytes each time. `Find` and `One` never found them, and a
  `unique` field accepted the same value twice. Strings, `[]byte`, and integers were always
  right. IDs and keys of the key/value store of these types had the same problem.
  - With `EncryptIndexes`, an index from before is made again by the next write of its type,
    and until then a search reads the records.
  - With AES and without `EncryptIndexes`, run `ReIndex` once for each type with such a field.
    Its values are then readable in the file, as those of strings are.
  - If two records already have the same value in a `unique` field, writes of the type fail with
    `ErrAlreadyExists` and nothing is changed. Use `index` in the place of `unique` in the tag,
    give one of them another value, and put `unique` back.

- **Types with different tags that write to the same bucket**, such as two versions of a
  program. A write did not touch the indexes that its own type does not declare. `Find` then
  missed records, and gave others whose value had changed. The same happened to a field that
  lost its `index` and got it back. Now every save, update and delete keeps all indexes of the
  bucket right.
  - A type without `unique` may repeat a value. The type that has it can still save its other
    records, and gets `ErrAlreadyExists` only for a value that another record has.
  - A field can change between `index` and `unique` without a `ReIndex`.
  - An index that an earlier version left behind is not noticed: run `ReIndex` once for a type
    whose tags changed, or that programs with other tags wrote to.
- **`UpdateField`** indexed the other fields as they were in the structure that it was given, and
  not as they are in the record.
- **A field of an `inline` structure that gets its index when there are records already.** Writes of
  the type failed with `field not found`.

### Added

- **`codec.KeyMarshaler`**, which the AES codec implements: how a codec encodes keys and indexed
  values when its `Marshal` does not always give the same bytes. An encrypting codec of your own
  needs it for the same types of field.

## [6.3.1] — Unreleased

### Fixed

- **A field that gets `index` or `unique` when there are records already.** `Find` and the
  other searches by that field missed every record saved before, until each was saved again
  or `ReIndex` ran. Now the next write of the type makes the index of all of them, and until
  then each search reads the records. `EncryptIndexes` did this already. If two of the
  records have the same value in a field that became `unique`, writes of the type fail with
  `ErrAlreadyExists`. An index that an earlier version left incomplete is not noticed: run
  `ReIndex` once for a type whose tags changed.

## [6.3.0] — Unreleased

### Added

- **`Revision`**, on every `Node`: each saved or deleted key adds exactly 1 to the
  revision of its bucket, in the same transaction. What was made from a bucket is still
  right when the revision is the same. The revision is the bbolt sequence of the bucket,
  which Rainstorm did not use before. A type of your own that implements `Node` needs the
  new method.
- **`EncryptIndexes`**: indexes for encrypted databases that do not tell the indexed values
  in the file. They are written in the transaction of the record, and searched in memory.
- **`codec.Sealer`**, which the AES codec implements: `Seal` and `Open` for small values,
  bound to a context.
- **`DB.WriteTogether`**: small writes that come at the same time share one commit, and
  one wait for the disk. A write that comes alone does not wait. One that fails does not
  affect the others. `DB.NativeWriteTogether` is the same with the bbolt transaction.

## [6.2.0] — Unreleased

### Added

- **`DB.CompactTo`**: writes a compact copy of the database to a new file, compares it
  with the source key by key, and flushes it to disk. It refuses an existing file and
  removes the copy if any step fails.

### Changed

- **Minimum Go version: 1.24 → 1.26**, required by bbolt v1.5.1.
- **`go.etcd.io/bbolt` v1.4.3 → v1.5.1**. It fixes `Drop` leaving unreachable pages in
  the file when the same transaction had written to the bucket. `CompactTo` recovers
  pages lost this way.

### Performance

- **`ReIndex`** reads each record once. Its time used to grow with the square of the
  number of records.
- **`Prefix`** on an indexed field goes straight to the first match instead of reading
  the index from the start.

### Fixed

- **`Select(...).Delete` skipped records** when the same transaction had already written
  to the bucket. It could leave half of the matching records without an error.
- **`Find` and `One` on an `index` field returned other values** that start with the
  value asked for followed by `__`: looking for `a` also found `a__b`.
- **`Find` and `One` on an `index` field panicked** when asked for an empty value. They
  now return `ErrNotFound`, because empty values are not indexed.
- **`Find` on an `index` field with the value `rainstorm`** always returned `ErrNotFound`.
- **`Range` on an `index` field missed records** when one value is the start of another,
  such as `a` and `a0`, or when an ID contains `__`.
- **`Range` with `Reverse`** returned nothing when the maximum was above every key, missed
  records that share the maximum value, and could include values above it.
- **`Range` and `Prefix` on a string ID** returned `ErrNotFound` when the interval
  included the internal index buckets, such as from `A` to `z`.
- **`Prefix` on a field without an index** treated the prefix as a regular expression.
- **`OrderBy` with several fields** ignored the fields after a `time.Time` when the times
  were equal.
- **`ListIndex.Remove`** also removed values that start with the given value followed by
  `__`, and left the removed IDs behind.
- **`q.Eq` and other comparisons panicked** when a nil slice field was compared with a
  value of another kind.

## [6.1.2] — 2026-12-29

### Performance

- **Saving records that share an indexed value**: `Save`, `Update`, `UpdateField`, and
  `ReIndex` look up the record's own entry in an `index` field instead of reading the IDs
  of every record with the same value. The cost of that check no longer grows with the
  number of records sharing the value.

### Fixed

- **Stale index entry when a value contains `__`**: changing an indexed value from, for
  example, `a__b` to `a` left the record indexed under `a__b`. Saving an affected record
  again, or running `ReIndex`, repairs its entry.
- **Panic on an empty, non-nil `[]byte` in an `index` field**: saving it now returns
  `index.ErrNilParam`, as `unique` fields already do.

## [6.1.1] — 2026-09-06

### Dependencies

- **`github.com/stretchr/testify` 1.11.1 → 1.12.1**: test-only dependency bump
  (Dependabot go-deps group). The nested compatibility fixtures under
  `testdata/compatibility` were kept in sync so the tidy/diff CI gates stay green.

## [6.1.0] — 2026-09-05

### Added

- **Transaction-bound facade (`Attach`)**: `DB.Attach(tx *bolt.Tx) (Tx, error)` binds
  Rainstorm record/index operations to an existing, caller-owned bbolt transaction. The
  returned `Tx` exposes the full `Node` surface — descendants from `From`, `WithCodec`,
  `PrefixScan`, and `RangeScan` remain transaction-bound — and every operation executes
  inside the supplied transaction. Rainstorm never commits, rolls back, closes, or
  replaces the transaction, and it never opens a managed transaction for a bound `Tx`.
  Uncommitted writes are visible to reads through the same `Tx` and invisible to other
  transactions until the caller commits. A bound `Tx` is valid only for the lifetime of
  its transaction.
- **`ErrTxFromDifferentDB`**: New sentinel returned by `Attach` when the transaction
  belongs to a different database.

## [6.0.0] — 2026-07-17

### Added

- **Context-aware persistence APIs**: `Open`, CRUD, finder, query-terminal, scanner, KV, and
  managed-transaction operations accept `context.Context`. `Select`, `From`, `Bucket`,
  `Codec`, `WithCodec`, `Close`, and `NativeDB` remain context-free.
- **`ErrNilContext`**: New sentinel returned when a nil context is passed to a context-aware
  operation (distinct from `ErrNilParam`).
- **Managed transactions**: `ReadTransaction` and `WriteTransaction` provide callback-managed
  read and write transactions. Callback receives a transaction-bound `Node`; descendants
  from `tx.From(...)` and `tx.WithCodec(...)` remain transaction-bound.
- **`NativeDB()` method**: Replaces the removed `DB.Bolt` public field. Returns the
  underlying `*bbolt.DB` pointer for advanced interoperability.
- **Owned/borrowed lifecycle distinction**: `Open` without `UseDB` creates and owns the
  native database; `Open` with `UseDB` borrows an existing one. Ownership determines Close
  behavior.
- **Operation wrapping**: Public operations add a `rainstorm <operation>: <cause>` prefix while preserving wrapped causes for `errors.Is` classification.
- **Destination/output safety**: Read operations decode into a temporary buffer before
  publishing to the caller's destination, preventing partial writes on error.
- **v5.3.0 compatibility fixtures**: Checked-in baseline, Gob, MsgPack, Sereal, and
  AES-JSON fixtures with full read/mutate/reopen behavioural tests.
- **v5→v6→v5→v6 roundtrip**: Same-process cross-major module roundtrip test proving
  bidirectional interoperability.
- **v5/v6 benchmarks**: Paired benchmark comparison (five samples, manual medians) with
  v6-only ReadTransaction, WriteTransaction, and CanceledContext benchmarks.
- **CI and quality gates**: GitHub Actions workflow with formatting, tidy, vet, build, Staticcheck 2026.1, test matrix, race detector, compatibility verification, benchmark-module compile checks, and coverage threshold (≥80.0%).
- **Dependency automation**: Dependabot configured for Go modules and GitHub Actions with
  codec/storage dependencies intentionally frozen for v6.

### Changed

- **Module path** to `github.com/AndersonBargas/rainstorm/v6`.
- **Go minimum version** raised to 1.24.
- **All context-aware operation signatures** require `context.Context` as first parameter:
  `Open`, `Save`, `Update`, `UpdateField`, `DeleteStruct`, `Drop`, `Init`, `ReIndex`,
  `One`, `Find`, `AllByIndex`, `All`, `Range`, `Prefix`, `Count`, `Find`, `First`,
  `Delete`, `Count`, `Raw`, `RawEach`, `Each`, `PrefixScan`, `RangeScan`, `Get`, `Set`,
  `Delete`, `GetBytes`, `SetBytes`, `KeyExists`, `ReadTransaction`, `WriteTransaction`.
- **Error classification**: All operations use `errors.Is`-compatible wrapping. Callers
  must use `errors.Is` for sentinel matching, never `==` or string comparison.
- **Borrowed lifecycle**: `UseDB` no longer closes the borrowed database; `DB.Close()`
  returns nil for borrowed databases.
- **Scanner return signatures**: `PrefixScan` and `RangeScan` return `([]Node, error)`
  accepting context.
- **Codec mismatch classification**: `checkVersion` classifies decode/decryption failures
  during `Open` as `ErrDifferentCodec` preserving the underlying cause via `errors.Join`.
  Metadata marker mismatch at write time returns bare `ErrDifferentCodec`.
- **Callback/cancellation semantics**: `WriteTransaction` callback error takes precedence
  over a cancelled context; cancellation before commit rolls back; no retroactive
  cancellation after successful commit.
- **Package documentation and examples**: All package-level GoDoc and runnable examples
  updated for v6 API.
- **Version constant**: The legacy metadata marker remains `"5.3.0"`. `Open` accepts any non-empty decodable marker; compatibility is established by behavioral fixtures, not by this value.

### Removed

- `Begin` — replaced by `ReadTransaction` / `WriteTransaction`.
- `Commit` — commit is automatic in managed transactions.
- `Rollback` — rollback on error is automatic in `WriteTransaction`.
- Public `Tx` — transaction is managed internally.
- `WithTransaction` — removed with no equivalent for binding Rainstorm to a caller-owned `*bbolt.Tx`; managed transactions create their own transaction.
- `GetBucket` and `CreateBucketIfNotExists` — raw bucket helpers are no longer public; use `NativeDB()` for fully native bbolt work, outside Rainstorm guarantees.
- `Batch` and `WithBatch` — removed. Group writes explicitly in `WriteTransaction`; this changes bbolt Batch coalescing/retry and atomicity semantics.
- `ErrNotInTransaction` — removed; managed transactions avoid this state.
- Exported `DB.Bolt` field — replaced by `NativeDB()` method.

### Fixed

- `newListSink` custom bucket resolution for named `BucketNamer` types (preserving v5.3.0
  behaviour for list-producing operations).
- `checkVersion` now classifies failure to decode the stored version marker as `ErrDifferentCodec` and preserves the decode/decryption cause. This classification may also cover corruption or decoder failure, not only a true codec-name mismatch.
- `isInteger(nil)` handled defensively in `extract.go`.
- Generated Protobuf `SimpleUser` fixture moved to test-only scope so it is no longer an accidental exported production API; codec wire tests continue using the same generated descriptor.

### Compatibility

- v5.3.0 JSON, Gob, MsgPack, Sereal, and AES-JSON fixtures verified: read, mutate, and
  reopen work without migration.
- IDs, ordinary indexes, unique indexes, nested buckets, KV, `BucketNamer`, and
  `reflect.StructOf` all tested.
- Same-process v5→v6→v5→v6 roundtrip verified.
- Protobuf fixtures excluded — existing generated type cannot carry required indexed
  fixture schema.
- No process-isolated roundtrip claim; both versions share a single dependency graph
  through MVS.

### Performance

- Paired v5.3.0/v6 benchmarks (Apple M4, darwin/arm64, Go 1.26.5, default JSON, `NoSync`,
  five samples, manual medians):
  - Point reads: approximately 2–3% higher ns/op.
  - Bulk reads: approximately 0.4–1.3% higher ns/op.
  - Save: approximately 18% higher ns/op (largest observed difference).
  - KVGet: approximately 12% higher ns/op.
- No paired benchmark crossed the predefined 25% investigation threshold.
- No confidence interval, statistical-significance analysis, or causal attribution.
- Same-process shared-MVS comparison; no process isolation.

### Security/dependency policy

- Codec and storage dependencies intentionally frozen for v6: Sereal, protobuf, MsgPack, and bbolt. Revisit in a future v7.
- `govulncheck` was not available during the dependency audit; no vulnerability-free or security-audited claim is made.
- Dependabot configured for root Go module and GitHub Actions; nested compatibility
  modules excluded.
- CI enforces coverage ≥80.0%, `gofmt`, `go vet`, `go build`, and Staticcheck 2026.1.

### Migration

See [`MIGRATION_V6.md`](MIGRATION_V6.md) for the complete v5.3.0 → v6 migration guide.

## [5.3.0] - 2026-07-04

### Added

- **`BucketNamer` interface**: New public interface `rainstorm.BucketNamer` with method
  `RainstormBucketName() string`. Structs implementing this interface can define a custom
  bucket name, overriding the default type-name-based bucket resolution. This is essential
  for runtime-generated types (`reflect.StructOf`) that have no static type name.
  ([#1](#))

- **Runtime struct support**: Anonymous structs created via `reflect.StructOf` can now be
  stored and queried when used with `db.From("bucketName")`. The innermost root bucket is
  used as the data bucket when the struct type has no name and no `BucketNamer`.

- **Root bucket as data bucket**: `CreateBucketIfNotExists` and `GetBucket` now filter out
  empty bucket name segments, allowing `db.From("my_bucket")` to serve as the data bucket
  directly for anonymous types.

- **Tests for dynamic structs**: Comprehensive test suite in `dynamic_struct_test.go`
  covering save, read, find, multitenancy, combined queries, delete, init, update, and
  drop operations with both runtime-generated structs and `BucketNamer` implementations.

### Changed

- **`extract()` function**: Now resolves the bucket name via `BucketNamer` if the struct
  implements it, falling back to the static type name. No longer returns `ErrNoName`
  for empty names (the caller is responsible for handling this).

- **Sink `bucketName()` methods**: `firstSink`, `deleteSink`, `countSink`, and `eachSink`
  now check `BucketNamer` before falling back to the static type name.

- **`newListSink()`**: No longer rejects anonymous types with `ErrNoName`. Empty bucket
  names are allowed when the caller provides context (e.g., via `db.From()` or
  `Query.Bucket()`).

- **Finder methods** (`One`, `Find`, `Range`, `Prefix`): Use `resolveBucketName()` which
  falls back to the root bucket for anonymous types.

- **`query.query()`**: Added root bucket fallback and `ErrNoName` check for empty bucket
  names when neither the query nor the sink provides a name.

### Fixed

- Fixed a bug where bucket name resolution via `BucketNamer` created double-nested bucket
  paths when using `db.From(name)` with a custom bucket name.
