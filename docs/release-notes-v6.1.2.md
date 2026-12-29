# Rainstorm v6.1.2 Release Notes

> **Release date:** 2026-12-29 · **Tag:** `v6.1.2` · **Module:** `github.com/AndersonBargas/rainstorm/v6`

## 1. Summary

Rainstorm v6.1.2 is a patch release with no public API or on-disk format changes.
Saving a record no longer slows down as more records share its indexed values, and
two defects in `index` fields are fixed.

## 2. Performance

For each `index` field, `Save`, `Update`, `UpdateField`, and `ReIndex` used to read
the IDs of every record with the same value to find out whether the record was already
indexed. They now look up the record's own entry.

`BenchmarkSaveSharedIndexedValue` saves an existing record whose indexed value is
shared by all records, inside one transaction (linux/amd64, Go 1.27.5, median of
three samples):

| Records sharing the value | v6.1.1 | v6.1.2 |
|---------------------------|--------|--------|
| 100 | 6.9 µs | 2.4 µs |
| 1,000 | 39 µs | 2.9 µs |
| 10,000 | 532 µs | 3.2 µs |

A save in its own transaction also pays for the commit, which this release does not
change. Results are environment-specific.

## 3. Fixes

- Changing an indexed value from, for example, `a__b` to `a` left the record indexed
  under `a__b`, so queries on `a__b` still found it. Saving an affected record again,
  or running `ReIndex`, repairs its entry.
- Saving an empty, non-nil `[]byte` in an `index` field panicked. It now returns
  `index.ErrNilParam`, as `unique` fields already do.

## 4. Upgrade

```sh
go get github.com/AndersonBargas/rainstorm/v6@v6.1.2
go mod tidy
```

No migration is required.
