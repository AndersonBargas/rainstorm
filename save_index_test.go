package rainstorm

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/AndersonBargas/rainstorm/v6/codec/aes"
	"github.com/AndersonBargas/rainstorm/v6/codec/json"
	"github.com/AndersonBargas/rainstorm/v6/index"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type listIndexedRecord struct {
	ID    string
	Group string `rainstorm:"index"`
	Note  string
}

// requireListIndexed asserts that a list index holds exactly one entry per
// given record: key "<value>__<id>" mapping to the ID, tracked under the ID.
func requireListIndexed(t *testing.T, db *DB, records ...listIndexedRecord) {
	t.Helper()

	want := make(map[string]string)
	wantIDs := make(map[string]string)
	for _, r := range records {
		want[r.Group+"__"+r.ID] = r.ID
		wantIDs[r.ID] = r.Group + "__" + r.ID
	}

	got := make(map[string]string)
	gotIDs := make(map[string]string)
	err := db.NativeDB().View(func(tx *bolt.Tx) error {
		idx, err := index.NewListIndex(tx.Bucket([]byte("listIndexedRecord")), []byte(indexPrefix+"Group"))
		if err != nil {
			return err
		}
		err = idx.IDs.IndexBucket.ForEach(func(k, v []byte) error {
			gotIDs[string(k)] = string(v)
			return nil
		})
		if err != nil {
			return err
		}
		return idx.IndexBucket.ForEach(func(k, v []byte) error {
			if v != nil { // skip the nested ID bucket
				got[string(k)] = string(v)
			}
			return nil
		})
	})
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, wantIDs, gotIDs)
}

func TestSaveListIndexUnchangedValue(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()

	// Every ID is a suffix, or a prefix, of another one.
	records := []listIndexedRecord{
		{ID: "1", Group: "g"},
		{ID: "11", Group: "g"},
		{ID: "x1", Group: "g"},
		{ID: "x_1", Group: "g"},
	}
	for round := 0; round < 2; round++ {
		for _, r := range records {
			r.Note = fmt.Sprint(round)
			require.NoError(t, db.Save(ctx, &r))
		}
	}
	requireListIndexed(t, db, records...)

	// Moving one record leaves the others alone.
	records[0].Group = "h"
	require.NoError(t, db.Save(ctx, &records[0]))
	requireListIndexed(t, db, records...)

	// Clearing the value removes only that record's entry.
	records[1].Group = ""
	require.NoError(t, db.Save(ctx, &records[1]))
	requireListIndexed(t, db, records[0], records[2], records[3])
}

// The value "a" with the ID "1" must not be taken as already indexed because the
// same ID is indexed under "a__b", whose key also starts with "a__".
func TestSaveListIndexValueSharingSeparatorPrefix(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()

	r := listIndexedRecord{ID: "1", Group: "a__b"}
	require.NoError(t, db.Save(ctx, &r))
	requireListIndexed(t, db, r)

	r.Group = "a"
	require.NoError(t, db.Save(ctx, &r))
	requireListIndexed(t, db, r)

	require.NoError(t, db.UpdateField(ctx, &r, "Group", "a__b"))
	require.NoError(t, db.UpdateField(ctx, &r, "Group", "a"))
	requireListIndexed(t, db, r)

	var found []listIndexedRecord
	require.ErrorIs(t, db.Find(ctx, "Group", "a__b", &found), ErrNotFound)
	require.NoError(t, db.Find(ctx, "Group", "a", &found))
	require.Len(t, found, 1)
}

// Databases written before the fix can hold the stale entry; saving repairs it.
func TestSaveListIndexRepairsStaleEntry(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()

	r := listIndexedRecord{ID: "1", Group: "a"}
	for _, repair := range []func() error{
		func() error { return db.Save(ctx, &r) },
		func() error { return db.ReIndex(ctx, &listIndexedRecord{}) },
	} {
		require.NoError(t, db.Save(ctx, &r))
		err := db.NativeDB().Update(func(tx *bolt.Tx) error {
			idx, err := index.NewListIndex(tx.Bucket([]byte("listIndexedRecord")), []byte(indexPrefix+"Group"))
			if err != nil {
				return err
			}
			return idx.Add(ctx, []byte("a__b"), []byte("1"))
		})
		require.NoError(t, err)

		require.NoError(t, repair())
		requireListIndexed(t, db, r)
	}
}

// "a__b" + "c" and "a" + "b__c" build the same key. The entry found there counts
// only when it holds the ID being saved.
func TestSaveListIndexKeyHeldByAnotherID(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()

	first := listIndexedRecord{ID: "c", Group: "a__b"}
	second := listIndexedRecord{ID: "b__c", Group: "a"}
	require.NoError(t, db.Save(ctx, &first))
	require.NoError(t, db.Save(ctx, &second))

	var found []listIndexedRecord
	require.NoError(t, db.Find(ctx, "Group", "a", &found))
	require.Equal(t, []listIndexedRecord{second}, found)
}

func TestSaveListIndexEmptyNonNilValue(t *testing.T) {
	type record struct {
		ID  int
		Key []byte `rainstorm:"index"`
	}
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()

	require.NoError(t, db.Save(ctx, &record{ID: 1}))
	require.ErrorIs(t, db.Save(ctx, &record{ID: 1, Key: []byte{}}), index.ErrNilParam)
}

func TestSaveListIndexNumericValueContainingSeparator(t *testing.T) {
	type record struct {
		ID    int
		Value uint16 `rainstorm:"index"`
	}
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()

	// 0x5f5f is encoded as "__".
	for _, v := range []uint16{0x5f5f, 0x5f5f, 1, 0x5f5f} {
		require.NoError(t, db.Save(ctx, &record{ID: 0x5f5f, Value: v}))

		var got []record
		require.NoError(t, db.Find(ctx, "Value", v, &got))
		require.Equal(t, []record{{ID: 0x5f5f, Value: v}}, got)
	}
}

func TestSaveListIndexEncryptedCodec(t *testing.T) {
	type record struct {
		ID   int
		Name string    `rainstorm:"index"`
		At   time.Time `rainstorm:"index"` // encoded by the codec, with a random nonce
		Slug string    `rainstorm:"unique"`
	}
	enc, err := aes.NewAES(json.Codec, []byte("0123456789abcdef"))
	require.NoError(t, err)
	db, cleanup := createDB(t, Codec(enc))
	defer cleanup()
	ctx := context.Background()

	r := record{ID: 1, Name: "John", At: time.Unix(1, 0).UTC(), Slug: "john"}
	for i := 0; i < 3; i++ {
		require.NoError(t, db.Save(ctx, &r))
	}
	require.ErrorIs(t, db.Save(ctx, &record{ID: 2, Slug: "john"}), ErrAlreadyExists)

	var got record
	require.NoError(t, db.One(ctx, "Name", "John", &got))
	require.Equal(t, r, got)

	// Each save replaces the previous entry, even when the encoded value differs.
	err = db.NativeDB().View(func(tx *bolt.Tx) error {
		for _, field := range []string{"Name", "At"} {
			idx, err := index.NewListIndex(tx.Bucket([]byte("record")), []byte(indexPrefix+field))
			if err != nil {
				return err
			}
			ids, err := idx.AllRecords(ctx, nil)
			if err != nil {
				return err
			}
			require.Len(t, ids, 1, field)
		}
		return nil
	})
	require.NoError(t, err)
}

// Saves a record whose indexed value is shared by a growing number of records.
func BenchmarkSaveSharedIndexedValue(b *testing.B) {
	for _, total := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprint(total), func(b *testing.B) {
			ctx := context.Background()
			db, cleanup := createDB(b)
			defer cleanup()

			// The transaction keeps the cost of syncing to disk out of the result.
			err := db.WriteTransaction(ctx, func(tx Node) error {
				for i := 0; i < total; i++ {
					r := listIndexedRecord{ID: fmt.Sprintf("%08d", i), Group: "g"}
					if err := tx.Save(ctx, &r); err != nil {
						return err
					}
				}
				b.ResetTimer()
				for n := 0; n < b.N; n++ {
					r := listIndexedRecord{ID: fmt.Sprintf("%08d", n%total), Group: "g"}
					if err := tx.Save(ctx, &r); err != nil {
						return err
					}
				}
				b.StopTimer()
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
		})
	}
}
