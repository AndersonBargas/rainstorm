package rainstorm

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/AndersonBargas/rainstorm/v6/q"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type lookupRecord struct {
	ID   string `rainstorm:"id"`
	Name string `rainstorm:"index"`
	Code string `rainstorm:"unique"`
	Free string
	At   time.Time
	Tags []string
}

func saveNames(t *testing.T, db *DB, names ...string) {
	t.Helper()
	for i, name := range names {
		require.NoError(t, db.Save(context.Background(), &lookupRecord{
			ID: fmt.Sprintf("i%d", i), Name: name, Code: name, Free: name,
		}))
	}
}

func recordNames(records []lookupRecord) []string {
	names := []string{}
	for _, r := range records {
		names = append(names, r.Name)
	}
	return names
}

func TestIndexedLookupsReturnOnlyTheValueAskedFor(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()
	saveNames(t, db, "a__b", "a", "rainstorm")

	var found []lookupRecord
	require.NoError(t, db.Find(ctx, "Name", "a", &found))
	require.Equal(t, []string{"a"}, recordNames(found))
	require.NoError(t, db.Find(ctx, "Name", "rainstorm", &found))
	require.Equal(t, []string{"rainstorm"}, recordNames(found))

	var one lookupRecord
	require.NoError(t, db.One(ctx, "Name", "a", &one))
	require.Equal(t, "a", one.Name)

	// Empty values are not indexed. Looking for one used to panic.
	require.ErrorIs(t, db.Find(ctx, "Name", "", &found), ErrNotFound)
	require.ErrorIs(t, db.One(ctx, "Name", "", &one), ErrNotFound)
}

func TestReverseRangeReachesTheEndOfTheIndex(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()
	saveNames(t, db, "a", "b", "bb")

	for _, field := range []string{"Name", "Code"} {
		var found []lookupRecord
		require.NoError(t, db.Range(ctx, field, "a", "z", &found, Reverse()))
		require.Equal(t, []string{"bb", "b", "a"}, recordNames(found), field)
		require.NoError(t, db.Range(ctx, field, "a", "b", &found, Reverse()))
		require.Equal(t, []string{"b", "a"}, recordNames(found), field)
	}
}

func TestIDLookupsSkipTheIndexBuckets(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()
	saveNames(t, db, "x", "y")

	var found []lookupRecord
	require.NoError(t, db.Range(ctx, "ID", "A", "z", &found))
	require.Equal(t, []string{"x", "y"}, recordNames(found))
	require.NoError(t, db.Prefix(ctx, "ID", "", &found, Reverse()))
	require.Equal(t, []string{"y", "x"}, recordNames(found))
}

func TestPrefixOfAnUnindexedFieldIsLiteral(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()
	saveNames(t, db, "a.b", "axb", "(c")

	var found []lookupRecord
	require.NoError(t, db.Prefix(ctx, "Free", "a.", &found))
	require.Equal(t, []string{"a.b"}, recordNames(found))
	require.NoError(t, db.Prefix(ctx, "Free", "(", &found))
	require.Equal(t, []string{"(c"}, recordNames(found))
}

func TestQueryDeleteInTheTransactionThatWrote(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()

	require.NoError(t, db.WriteTransaction(ctx, func(tx Node) error {
		for i := range 10 {
			if err := tx.Save(ctx, &lookupRecord{ID: fmt.Sprint(i), Name: "x"}); err != nil {
				return err
			}
		}
		return tx.Select(q.Eq("Name", "x")).Delete(ctx, &lookupRecord{})
	}))
	left, err := db.Count(ctx, &lookupRecord{})
	require.NoError(t, err)
	require.Zero(t, left)
}

func TestDropInTheTransactionThatWroteFreesItsPages(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()

	require.NoError(t, db.WriteTransaction(ctx, func(tx Node) error {
		for i := range 2000 {
			if err := tx.Save(ctx, &lookupRecord{ID: fmt.Sprint(i), Name: "x", Code: fmt.Sprint(i)}); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, db.WriteTransaction(ctx, func(tx Node) error {
		if err := tx.Save(ctx, &lookupRecord{ID: "last", Name: "x", Code: "last"}); err != nil {
			return err
		}
		return tx.Drop(ctx, &lookupRecord{})
	}))
	require.NoError(t, db.NativeDB().View(func(tx *bolt.Tx) error {
		var problems int
		for range tx.Check() {
			problems++
		}
		require.Zero(t, problems)
		return nil
	}))
}

func TestOrderByEqualTimesUsesTheNextField(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()
	at := time.Unix(1, 0)
	for i, name := range []string{"c", "a", "d", "b"} {
		require.NoError(t, db.Save(ctx, &lookupRecord{ID: fmt.Sprint(i), Name: name, Code: name, At: at}))
	}

	var found []lookupRecord
	require.NoError(t, db.Select().OrderBy("At", "Name").Find(ctx, &found))
	require.Equal(t, []string{"a", "b", "c", "d"}, recordNames(found))
}

func TestCompareNilSliceWithAnotherKind(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	saveNames(t, db, "a")

	var found []lookupRecord
	require.ErrorIs(t, db.Select(q.Eq("Tags", "x")).Find(context.Background(), &found), ErrNotFound)
}
