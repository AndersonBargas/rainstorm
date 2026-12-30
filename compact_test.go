package rainstorm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndersonBargas/rainstorm/v6/codec/aes"
	"github.com/AndersonBargas/rainstorm/v6/codec/json"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type compactRecord struct {
	ID    int    `rainstorm:"id,increment"`
	Group string `rainstorm:"index"`
	Name  string `rainstorm:"unique"`
}

func fillAndDelete(t *testing.T, db *DB) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, db.WriteTransaction(ctx, func(tx Node) error {
		for i := 1; i <= 2000; i++ {
			if err := tx.Save(ctx, &compactRecord{Group: fmt.Sprint("g", i%10), Name: fmt.Sprint("n", i)}); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, db.WriteTransaction(ctx, func(tx Node) error {
		for i := 101; i <= 2000; i++ {
			if err := tx.DeleteStruct(ctx, &compactRecord{ID: i}); err != nil {
				return err
			}
		}
		return nil
	}))
}

func TestCompactTo(t *testing.T) {
	ctx := context.Background()
	codec, err := aes.NewAES(json.Codec, []byte("0123456789abcdef"))
	require.NoError(t, err)

	for _, readOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("readOnly=%t", readOnly), func(t *testing.T) {
			dir := t.TempDir()
			source, target := filepath.Join(dir, "source.db"), filepath.Join(dir, "target.db")
			db, err := Open(ctx, source, Codec(codec))
			require.NoError(t, err)
			fillAndDelete(t, db)
			require.NoError(t, db.NativeDB().Update(func(tx *bolt.Tx) error {
				b, err := tx.CreateBucket([]byte("native"))
				if err != nil {
					return err
				}
				if err := b.SetSequence(42); err != nil {
					return err
				}
				return b.Put([]byte("empty"), nil)
			}))
			if readOnly {
				require.NoError(t, db.Close())
				db, err = Open(ctx, source, Codec(codec), BoltOptions(0600, &bolt.Options{ReadOnly: true}))
				require.NoError(t, err)
			}

			require.NoError(t, db.CompactTo(ctx, target))
			if !readOnly {
				// The write lock was released.
				require.NoError(t, db.Set(ctx, "after", "k", 1))
			}
			require.NoError(t, db.Close())

			before, err := os.Stat(source)
			require.NoError(t, err)
			after, err := os.Stat(target)
			require.NoError(t, err)
			require.Less(t, after.Size(), before.Size()/2)

			compacted, err := Open(ctx, target, Codec(codec))
			require.NoError(t, err)
			defer compacted.Close()
			var all, group []compactRecord
			require.NoError(t, compacted.All(ctx, &all))
			require.Len(t, all, 100)
			require.NoError(t, compacted.Find(ctx, "Group", "g3", &group))
			require.Len(t, group, 10)
			// The increment counter is kept.
			next := compactRecord{Name: "next"}
			require.NoError(t, compacted.Save(ctx, &next))
			require.Equal(t, 2001, next.ID)
			require.NoError(t, compacted.NativeDB().View(func(tx *bolt.Tx) error {
				b := tx.Bucket([]byte("native"))
				require.Equal(t, uint64(42), b.Sequence())
				require.NotNil(t, b.Get([]byte("empty")))
				return nil
			}))
		})
	}
}

func TestCompactToRefusesAnExistingFile(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()

	target := filepath.Join(t.TempDir(), "target.db")
	require.NoError(t, os.WriteFile(target, []byte("keep me"), 0600))
	require.ErrorIs(t, db.CompactTo(ctx, target), os.ErrExist)
	kept, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "keep me", string(kept))

	require.ErrorIs(t, db.CompactTo(ctx, db.NativeDB().Path()), os.ErrExist)
	require.ErrorIs(t, db.CompactTo(ctx, ""), ErrNilParam)
}

func TestCompactToRemovesTheCopyOnFailure(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	fillAndDelete(t, db)

	target := filepath.Join(t.TempDir(), "target.db")
	ctx := &cancelAtCallerContext{callerSuffix: ".sameContent", cancelAt: 50}
	require.ErrorIs(t, db.CompactTo(ctx, target), context.Canceled)
	require.NoFileExists(t, target)

	require.NoError(t, db.CompactTo(context.Background(), target))
}

func TestSameContentFindsDifferences(t *testing.T) {
	build := func(fill func(b *bolt.Bucket) error) *bolt.DB {
		db, err := bolt.Open(filepath.Join(t.TempDir(), "x.db"), 0600, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		require.NoError(t, db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucket([]byte("b"))
			if err != nil {
				return err
			}
			if err := b.Put([]byte("k"), []byte("v")); err != nil {
				return err
			}
			return fill(b)
		}))
		return db
	}
	base := func(b *bolt.Bucket) error { return nil }

	for name, tc := range map[string]struct {
		fill func(b *bolt.Bucket) error
		same bool
	}{
		"same":      {base, true},
		"value":     {func(b *bolt.Bucket) error { return b.Put([]byte("k"), []byte("w")) }, false},
		"extra key": {func(b *bolt.Bucket) error { return b.Put([]byte("z"), nil) }, false},
		"missing":   {func(b *bolt.Bucket) error { return b.Delete([]byte("k")) }, false},
		"sequence":  {func(b *bolt.Bucket) error { return b.SetSequence(1) }, false},
		"bucket":    {func(b *bolt.Bucket) error { _, err := b.CreateBucket([]byte("n")); return err }, false},
	} {
		t.Run(name, func(t *testing.T) {
			a, b := build(base), build(tc.fill)
			require.NoError(t, a.View(func(ta *bolt.Tx) error {
				return b.View(func(tb *bolt.Tx) error {
					err := sameContent(context.Background(), ta, tb)
					require.Equal(t, tc.same, err == nil, "%v", err)
					return nil
				})
			}))
		})
	}
}
