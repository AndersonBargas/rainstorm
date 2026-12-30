package rainstorm

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/AndersonBargas/rainstorm/v6/q"
	bolt "go.etcd.io/bbolt"
)

type countedRecord struct {
	ID    string `rainstorm:"id"`
	Group string `rainstorm:"index"`
}

func openCounted(t *testing.T) *DB {
	t.Helper()
	db, err := Open(context.Background(), filepath.Join(t.TempDir(), "revision.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func revisionOf(t *testing.T, n Node, data any) uint64 {
	t.Helper()
	r, err := n.Revision(context.Background(), data)
	must(t, err)
	return r
}

// Each way to write adds exactly one for each key.
func TestEveryWriteCounts(t *testing.T) {
	ctx, db := context.Background(), openCounted(t)
	record := &countedRecord{}
	at := revisionOf(t, db, record)
	if at != 0 {
		t.Fatalf("a bucket that does not exist has revision %d", at)
	}
	for _, step := range []struct {
		name string
		do   func() error
		adds uint64
	}{
		{"save", func() error { return db.Save(ctx, &countedRecord{ID: "a", Group: "x"}) }, 1},
		{"save again", func() error { return db.Save(ctx, &countedRecord{ID: "a", Group: "x"}) }, 1},
		{"update", func() error { return db.Update(ctx, &countedRecord{ID: "a", Group: "y"}) }, 1},
		{"update a field", func() error { return db.UpdateField(ctx, &countedRecord{ID: "a"}, "Group", "z") }, 1},
		{"delete", func() error { return db.DeleteStruct(ctx, &countedRecord{ID: "a"}) }, 1},
		{"three in one transaction", func() error {
			return db.WriteTransaction(ctx, func(n Node) error {
				return errors.Join(n.Save(ctx, &countedRecord{ID: "c", Group: "g"}), n.Save(ctx, &countedRecord{ID: "b", Group: "g"}),
					n.Save(ctx, &countedRecord{ID: "c", Group: "h"}))
			})
		}, 3},
		{"delete by query", func() error { return db.Select(q.Eq("Group", "g")).Delete(ctx, &countedRecord{}) }, 1},
		{"reindex", func() error { return db.ReIndex(ctx, &countedRecord{}) }, 1},
		{"set a key", func() error { return db.Set(ctx, "countedRecord", "k", 1) }, 1},
		{"delete a key", func() error { return db.Delete(ctx, "countedRecord", "k") }, 1},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		now := revisionOf(t, db, record)
		if now != at+step.adds {
			t.Errorf("%s: revision went from %d to %d, want %d more", step.name, at, now, step.adds)
		}
		at = now
	}
	// What changes nothing is not a change.
	must(t, db.Delete(ctx, "countedRecord", "never there"))
	if err := db.DeleteStruct(ctx, &countedRecord{ID: "never there"}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if now := revisionOf(t, db, record); now != at {
		t.Errorf("revision went from %d to %d without a change", at, now)
	}
}

func TestDroppedBucketsDoNotStartAgain(t *testing.T) {
	ctx, db := context.Background(), openCounted(t)
	inner := db.From("outer", "inner")
	for range 5 {
		must(t, inner.Save(ctx, &countedRecord{ID: "a"}))
		must(t, db.Save(ctx, &countedRecord{ID: "a"}))
	}
	at, alone := revisionOf(t, inner, &countedRecord{}), revisionOf(t, db, &countedRecord{})
	must(t, db.Drop(ctx, "outer"))
	must(t, db.Drop(ctx, &countedRecord{}))
	for _, c := range []struct {
		n     Node
		since uint64
	}{{inner, at}, {db, alone}} {
		dropped := revisionOf(t, c.n, &countedRecord{})
		must(t, c.n.Save(ctx, &countedRecord{ID: "b"}))
		if now := revisionOf(t, c.n, &countedRecord{}); dropped <= c.since || now != dropped+1 {
			t.Errorf("revision %d, dropped %d, then %d", c.since, dropped, now)
		}
	}
}

func TestRevisionsAreStoredAndUndone(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "again.db")
	db, err := Open(ctx, path)
	must(t, err)
	must(t, db.Save(ctx, &countedRecord{ID: "a"}))
	undo := errors.New("undo")
	if err := db.WriteTransaction(ctx, func(n Node) error {
		must(t, n.Save(ctx, &countedRecord{ID: "b"}))
		if now := revisionOf(t, n, "countedRecord"); now != 2 {
			t.Errorf("revision %d in the transaction, want 2", now)
		}
		return undo
	}); !errors.Is(err, undo) {
		t.Fatal(err)
	}
	must(t, db.Close())
	db, err = Open(ctx, path)
	must(t, err)
	defer db.Close()
	if now := revisionOf(t, db, &countedRecord{}); now != 1 {
		t.Fatalf("revision %d, want 1", now)
	}
	if _, err := db.Revision(ctx, ""); !errors.Is(err, ErrNoName) {
		t.Error(err)
	}
}

func TestCompactToKeepsRevisions(t *testing.T) {
	ctx, db := context.Background(), openCounted(t)
	for i := range 7 {
		must(t, db.Save(ctx, &countedRecord{ID: fmt.Sprint(i % 2)}))
	}
	path := filepath.Join(t.TempDir(), "compact.db")
	must(t, db.CompactTo(ctx, path))
	copied, err := Open(ctx, path)
	must(t, err)
	defer copied.Close()
	if now := revisionOf(t, copied, &countedRecord{}); now != 7 {
		t.Errorf("revision %d, want 7", now)
	}
}

func BenchmarkSaveCounted(b *testing.B) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(b.TempDir(), "b.db"), BoltOptions(0o600, &bolt.Options{NoSync: true}))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	i := 0
	for b.Loop() {
		if err := db.WriteTransaction(ctx, func(n Node) error {
			for range 100 {
				i++
				if err := n.Save(ctx, &countedRecord{ID: fmt.Sprint(i % 10_000), Group: "g"}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}
