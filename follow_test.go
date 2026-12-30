package rainstorm

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/AndersonBargas/rainstorm/v6/q"
	bolt "go.etcd.io/bbolt"
)

type followedRecord struct {
	ID    string `rainstorm:"id"`
	Group string `rainstorm:"index"`
}

func openFollowed(t *testing.T, options ...OpenOption) *DB {
	t.Helper()
	db, err := Open(context.Background(), filepath.Join(t.TempDir(), "follow.db"), options...)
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

func changesSince(t *testing.T, n Node, data any, since uint64) string {
	t.Helper()
	c, err := n.Changes(context.Background(), data, since)
	must(t, err)
	if !c.Complete {
		return "unknown"
	}
	return fmt.Sprintf("%s", c.Keys)
}

// Each way to write adds exactly one for each key, and tells which.
func TestEveryWriteIsFollowed(t *testing.T) {
	ctx, db := context.Background(), openFollowed(t)
	record := &followedRecord{}
	at := revisionOf(t, db, record)
	if at != 0 {
		t.Fatalf("a bucket that does not exist has revision %d", at)
	}
	for _, step := range []struct {
		name string
		do   func() error
		keys string
	}{
		{"save", func() error { return db.Save(ctx, &followedRecord{ID: "a", Group: "x"}) }, "[a]"},
		{"save again", func() error { return db.Save(ctx, &followedRecord{ID: "a", Group: "x"}) }, "[a]"},
		{"update", func() error { return db.Update(ctx, &followedRecord{ID: "a", Group: "y"}) }, "[a]"},
		{"update a field", func() error { return db.UpdateField(ctx, &followedRecord{ID: "a"}, "Group", "z") }, "[a]"},
		{"delete", func() error { return db.DeleteStruct(ctx, &followedRecord{ID: "a"}) }, "[a]"},
		{"three in one transaction", func() error {
			return db.WriteTransaction(ctx, func(n Node) error {
				return errors.Join(n.Save(ctx, &followedRecord{ID: "c", Group: "g"}), n.Save(ctx, &followedRecord{ID: "b", Group: "g"}),
					n.Save(ctx, &followedRecord{ID: "c", Group: "h"}))
			})
		}, "[b c]"},
		{"delete by query", func() error { return db.Select(q.Eq("Group", "g")).Delete(ctx, &followedRecord{}) }, "[b]"},
		{"reindex", func() error { return db.ReIndex(ctx, &followedRecord{}) }, "[c]"},
		{"set a key", func() error { return db.Set(ctx, "followedRecord", "k", 1) }, "[k]"},
		{"delete a key", func() error { return db.Delete(ctx, "followedRecord", "k") }, "[k]"},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := changesSince(t, db, record, at); got != step.keys {
			t.Errorf("%s: changes %s, want %s", step.name, got, step.keys)
		}
		now := revisionOf(t, db, record)
		if now <= at {
			t.Errorf("%s: revision went from %d to %d", step.name, at, now)
		}
		at = now
	}
	// What changes nothing is not a change.
	must(t, db.Delete(ctx, "followedRecord", "never there"))
	if err := db.DeleteStruct(ctx, &followedRecord{ID: "never there"}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if now := revisionOf(t, db, record); now != at {
		t.Errorf("revision went from %d to %d without a change", at, now)
	}
}

func TestDroppedBucketsDoNotStartAgain(t *testing.T) {
	ctx, db := context.Background(), openFollowed(t)
	inner := db.From("outer", "inner")
	for range 5 {
		must(t, inner.Save(ctx, &followedRecord{ID: "a"}))
		must(t, db.Save(ctx, &followedRecord{ID: "a"}))
	}
	told, err := inner.Subscribe(&followedRecord{})
	must(t, err)
	at, alone := revisionOf(t, inner, &followedRecord{}), revisionOf(t, db, &followedRecord{})
	must(t, db.Drop(ctx, "outer"))
	must(t, db.Drop(ctx, &followedRecord{}))
	select {
	case <-told.C:
	default:
		t.Error("nobody told that the bucket is gone")
	}
	for _, c := range []struct {
		n     Node
		since uint64
	}{{inner, at}, {db, alone}} {
		if got := changesSince(t, c.n, &followedRecord{}, c.since); got != "unknown" {
			t.Errorf("after a drop: %s", got)
		}
		dropped := revisionOf(t, c.n, &followedRecord{})
		must(t, c.n.Save(ctx, &followedRecord{ID: "b"}))
		if now := revisionOf(t, c.n, &followedRecord{}); dropped <= c.since || now != dropped+1 {
			t.Errorf("revision %d, dropped %d, then %d", c.since, dropped, now)
		}
		if got := changesSince(t, c.n, &followedRecord{}, dropped); got != "[b]" {
			t.Errorf("after the drop: %s", got)
		}
	}
}

func TestRevisionsAreStoredAndChangesAreNot(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "again.db")
	db, err := Open(ctx, path)
	must(t, err)
	must(t, db.Save(ctx, &followedRecord{ID: "a"}))
	must(t, db.Save(ctx, &followedRecord{ID: "b"}))
	must(t, db.Close())
	db, err = Open(ctx, path)
	must(t, err)
	defer db.Close()
	if now := revisionOf(t, db, &followedRecord{}); now != 2 {
		t.Fatalf("revision %d, want 2", now)
	}
	if got := changesSince(t, db, &followedRecord{}, 2); got != "[]" {
		t.Errorf("nothing changed: %s", got)
	}
	if got := changesSince(t, db, &followedRecord{}, 1); got != "unknown" {
		t.Errorf("before it was opened: %s", got)
	}
}

func TestKeepChanges(t *testing.T) {
	ctx, db := context.Background(), openFollowed(t, KeepChanges(10))
	for i := range 40 {
		must(t, db.Save(ctx, &followedRecord{ID: fmt.Sprintf("%02d", i)}))
		if n := len(db.changes.places["followedRecord"].keys); n > 10 {
			t.Fatalf("%d changes are kept", n)
		}
	}
	if got := changesSince(t, db, &followedRecord{}, 38); got != "[38 39]" {
		t.Errorf("changes: %s", got)
	}
	if got := changesSince(t, db, &followedRecord{}, 5); got != "unknown" {
		t.Errorf("too far behind: %s", got)
	}
	if _, err := Open(ctx, filepath.Join(t.TempDir(), "none.db"), KeepChanges(0)); err == nil {
		t.Error("KeepChanges(0) was accepted")
	}
}

func TestSubscribersAreToldAfterTheCommit(t *testing.T) {
	ctx, db := context.Background(), openFollowed(t)
	s, err := db.Subscribe(&followedRecord{})
	must(t, err)
	told := func() bool {
		select {
		case <-s.C:
			return true
		default:
			return false
		}
	}
	undo := errors.New("undo")
	if err := db.WriteTransaction(ctx, func(n Node) error {
		must(t, n.Save(ctx, &followedRecord{ID: "a"}))
		if told() {
			t.Error("told before the commit")
		}
		return undo
	}); !errors.Is(err, undo) {
		t.Fatal(err)
	}
	if told() {
		t.Error("told of a change that was undone")
	}
	must(t, db.Save(ctx, &followedRecord{ID: "b"}))
	must(t, db.Save(ctx, &followedRecord{ID: "c"})) // nobody looked yet, and it does not wait
	if !told() || told() {
		t.Error("two commits should tell once who did not look")
	}
	must(t, db.From("other").Save(ctx, &followedRecord{ID: "b"}))
	if told() {
		t.Error("told of another bucket")
	}
	// Also a transaction that somebody else commits.
	tx, err := db.NativeDB().Begin(true)
	must(t, err)
	n, err := db.Attach(tx)
	must(t, err)
	must(t, n.Save(ctx, &followedRecord{ID: "d"}))
	must(t, tx.Commit())
	if !told() {
		t.Error("not told of an attached transaction")
	}
	s.Close()
	must(t, db.Save(ctx, &followedRecord{ID: "e"}))
	if told() {
		t.Error("told after Close")
	}
}

// Copies that only ever apply Changes are always equal to the bucket, while others
// write, undo and drop.
func TestFollowersStayUpToDate(t *testing.T) {
	ctx, db := context.Background(), openFollowed(t, KeepChanges(30))
	read := func(n Node, id string, into map[string]string) error {
		var r followedRecord
		err := n.One(ctx, "ID", id, &r)
		if errors.Is(err, ErrNotFound) {
			delete(into, id)
			return nil
		}
		into[id] = r.Group
		return err
	}
	done := make(chan struct{})
	var wait sync.WaitGroup
	for range 3 {
		s, err := db.Subscribe(&followedRecord{})
		must(t, err)
		wait.Go(func() {
			have, at, whole := map[string]string{}, uint64(0), 0
			look := func() error {
				return db.ReadTransaction(ctx, func(n Node) error {
					changes, err := n.Changes(ctx, &followedRecord{}, at)
					if err != nil {
						return err
					}
					var all []followedRecord
					if err := n.All(ctx, &all); err != nil && !errors.Is(err, ErrNotFound) {
						return err
					}
					want := map[string]string{}
					for _, r := range all {
						want[r.ID] = r.Group
					}
					if changes.Complete {
						for _, key := range changes.Keys {
							if err := read(n, string(key), have); err != nil {
								return err
							}
						}
					} else {
						whole++
						have = map[string]string{}
						for id, group := range want {
							have[id] = group
						}
					}
					at = changes.Revision
					if !reflect.DeepEqual(have, want) {
						return fmt.Errorf("at %d: have %v, want %v", at, have, want)
					}
					return nil
				})
			}
			for {
				select {
				case <-s.C:
					if err := look(); err != nil {
						t.Error(err)
						return
					}
				case <-done:
					if err := look(); err != nil {
						t.Error(err)
					}
					return
				}
			}
		})
	}
	undo := errors.New("undo")
	for i := range 400 {
		err := db.WriteTransaction(ctx, func(n Node) error {
			for range 1 + rand.IntN(6) {
				r := &followedRecord{ID: fmt.Sprint(rand.IntN(25)), Group: fmt.Sprint(rand.IntN(9))}
				if err := n.Save(ctx, r); err != nil {
					return err
				}
				if rand.IntN(3) == 0 {
					if err := n.DeleteStruct(ctx, r); err != nil {
						return err
					}
				}
			}
			if i%90 == 89 {
				if err := n.Drop(ctx, &followedRecord{}); err != nil {
					return err
				}
			}
			if rand.IntN(4) == 0 {
				return undo
			}
			return nil
		})
		if err != nil && !errors.Is(err, undo) {
			t.Error(err)
			break
		}
	}
	close(done)
	wait.Wait()
}

func TestCompactToKeepsRevisions(t *testing.T) {
	ctx, db := context.Background(), openFollowed(t)
	for i := range 7 {
		must(t, db.Save(ctx, &followedRecord{ID: fmt.Sprint(i % 2)}))
	}
	path := filepath.Join(t.TempDir(), "compact.db")
	must(t, db.CompactTo(ctx, path))
	copied, err := Open(ctx, path)
	must(t, err)
	defer copied.Close()
	if now := revisionOf(t, copied, &followedRecord{}); now != 7 {
		t.Errorf("revision %d, want 7", now)
	}
}

func BenchmarkSaveFollowed(b *testing.B) {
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
				if err := n.Save(ctx, &followedRecord{ID: fmt.Sprint(i % 10_000), Group: "g"}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}
