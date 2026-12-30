package rainstorm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"

	bolt "go.etcd.io/bbolt"
)

// compactTxSize limits the memory used by CompactTo, in bytes per transaction.
const compactTxSize = 1 << 20

// CompactTo writes a compact copy of the database to a new file at path.
//
// A bbolt file never shrinks: deleting records only marks its pages as free for
// later writes. The copy leaves those pages out. Everything in the file is
// copied as it is stored, including buckets that Rainstorm does not manage, so
// the codec does not matter and encrypted records stay encrypted.
//
// CompactTo fails if path exists. Before returning, it compares the copy with
// the source key by key, checks the structure of the copy, and flushes it to
// disk. If any step fails, the copy is removed. The source is never changed.
//
// Reads continue during the copy and writes wait for it. Do not call CompactTo
// inside a write transaction of the same database, because it would wait
// forever. A database opened as read-only is supported.
//
// To replace the source, stop using it before calling CompactTo, and close it
// before renaming the files. Anything written to the source after CompactTo
// returns is not in the copy.
//
// The context is checked before the copy and during the comparison, but not
// during the copy itself.
func (s *DB) CompactTo(ctx context.Context, path string) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("compact", err)
	}
	if s == nil || s.bolt == nil || path == "" {
		return wrapError("compact", ErrNilParam)
	}

	// Holding the only write transaction keeps the source unchanged between the
	// copy and the comparison. Nothing is written through it.
	src, err := s.bolt.Begin(!s.bolt.IsReadOnly())
	if err != nil {
		return wrapError("compact", err)
	}
	defer func() { _ = src.Rollback() }()

	// Create the file here, so that an existing one is never opened.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return wrapError("compact", err)
	}
	if err := file.Close(); err != nil {
		return wrapError("compact", errors.Join(err, os.Remove(path)))
	}

	if err := s.compactInto(ctx, src, path); err != nil {
		return wrapError("compact", errors.Join(err, os.Remove(path)))
	}
	return nil
}

func (s *DB) compactInto(ctx context.Context, src *bolt.Tx, path string) (err error) {
	copied, err := bolt.Open(path, 0600, &bolt.Options{
		PageSize: s.bolt.Info().PageSize,
		// Flushed once, at the end.
		NoSync: true,
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, copied.Close()) }()

	if err := bolt.Compact(copied, s.bolt, compactTxSize); err != nil {
		return err
	}
	if err := copied.Sync(); err != nil {
		return err
	}

	return copied.View(func(tx *bolt.Tx) error {
		if err := sameContent(ctx, src, tx); err != nil {
			return err
		}
		var checkErr error
		for err := range tx.Check() {
			// Read every error: the check runs until its channel is drained.
			checkErr = errors.Join(checkErr, err)
		}
		if checkErr != nil {
			return checkErr
		}
		return checkContext(ctx)
	})
}

// bucketReader is what a transaction and a bucket have in common.
type bucketReader interface {
	Cursor() *bolt.Cursor
	Bucket(name []byte) *bolt.Bucket
}

// sameContent returns an error unless a and b hold the same keys, values, nested
// buckets, and bucket sequences.
func sameContent(ctx context.Context, a, b bucketReader) error {
	ca, cb := a.Cursor(), b.Cursor()
	ka, va := ca.First()
	kb, vb := cb.First()
	for ka != nil || kb != nil {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if !bytes.Equal(ka, kb) || !bytes.Equal(va, vb) || (va == nil) != (vb == nil) {
			return fmt.Errorf("the copy differs from the source at key %q", ka)
		}
		if va == nil {
			ba, bb := a.Bucket(ka), b.Bucket(kb)
			if ba == nil || bb == nil || ba.Sequence() != bb.Sequence() {
				return fmt.Errorf("the copy differs from the source at bucket %q", ka)
			}
			if err := sameContent(ctx, ba, bb); err != nil {
				return err
			}
		}
		ka, va = ca.Next()
		kb, vb = cb.Next()
	}
	return nil
}
