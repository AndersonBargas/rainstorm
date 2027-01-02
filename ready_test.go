package rainstorm

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

// things opens a database with some records.
func things(t *testing.T, n int) *DB {
	t.Helper()
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "x.db"))
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	must(t, db.WriteTransaction(ctx, func(tx Node) error {
		for i := range n {
			if err := tx.Save(ctx, &keptThing{fmt.Sprintf("%05d", i), "red"}); err != nil {
				return err
			}
		}
		return tx.Save(ctx, &otherThing{ID: "other"})
	}))
	return db
}

type otherThing struct {
	ID string `rainstorm:"id"`
}

func TestWhatIsKeptReadyIsThereBeforeAnybodyAsks(t *testing.T) {
	ctx, db := context.Background(), things(t, 300)
	var works, read atomic.Int32
	makes := func(_ string, decode func(any) error) (any, error) {
		read.Add(1)
		var r keptThing
		err := decode(&r)
		return r.Color, err
	}
	ready, err := db.KeepReady(func(ctx context.Context, tx Node) error {
		works.Add(1)
		_, err := tx.Kept(ctx, &keptThing{}, "color", makes)
		return err
	})
	must(t, err)
	must(t, ready.Wait(ctx))
	asks := func(when string, n int, color string) {
		t.Helper()
		before := read.Load()
		list, err := db.Kept(ctx, &keptThing{}, "color", makes)
		must(t, err)
		if read.Load() != before || len(list) != n || n > 0 && list[0].Value != color {
			t.Fatalf("%s: %d records, and %d were read for who asked", when, len(list), read.Load()-before)
		}
	}
	asks("at first", 300, "red")
	if used, limit := db.KeptMemory(); used < 300*100 || used > limit {
		t.Fatalf("%d of %d bytes", used, limit)
	}

	write := func(fn func(tx Node) error) {
		t.Helper()
		must(t, db.WriteTransaction(ctx, fn))
		must(t, ready.Wait(ctx))
	}
	write(func(tx Node) error { return tx.Save(ctx, &keptThing{"00000", "blue"}) })
	asks("after a write", 300, "blue")
	must(t, db.NativeDB().Update(func(tx *bolt.Tx) error {
		n, err := db.Attach(tx)
		if err == nil {
			err = n.DeleteStruct(ctx, &keptThing{ID: "00299"})
		}
		return err
	}))
	must(t, ready.Wait(ctx))
	asks("after a write through Attach", 299, "blue")

	// What the work did not read, or was not committed, is no reason.
	before := works.Load()
	write(func(tx Node) error { return tx.Save(ctx, &otherThing{ID: "one more"}) })
	no := errors.New("no")
	if err := db.WriteTransaction(ctx, func(tx Node) error {
		return errors.Join(tx.Save(ctx, &keptThing{"00000", "green"}), no)
	}); !errors.Is(err, no) {
		t.Fatal(err)
	}
	must(t, ready.Wait(ctx))
	if works.Load() != before {
		t.Fatal("it worked for nothing")
	}
	write(func(tx Node) error { return tx.Save(ctx, &keptThing{"00000", "yellow"}) })
	asks("after one that was rolled back", 299, "yellow")
	ready.Again()
	must(t, ready.Wait(ctx))
	if works.Load() != before+2 {
		t.Fatal("it did not work again")
	}
	write(func(tx Node) error { return tx.Drop(ctx, &keptThing{}) })
	asks("after a drop", 0, "")

	ready.Stop()
	if err := ready.Wait(ctx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	before = works.Load()
	must(t, db.Save(ctx, &keptThing{"00000", "green"}))
	ready.Again()
	time.Sleep(5 * time.Millisecond)
	if works.Load() != before {
		t.Fatal("it worked after Stop")
	}
}

// A commit while the work goes on is followed, also of a bucket that it reads only later.
func TestACommitDuringTheWorkIsFollowed(t *testing.T) {
	ctx, db := context.Background(), things(t, 1)
	began, goOn := make(chan bool, 10), make(chan bool)
	var seen atomic.Int32
	ready, err := db.KeepReady(func(ctx context.Context, tx Node) error {
		began <- true
		select {
		case <-goOn:
		case <-ctx.Done():
		}
		list, err := tx.Kept(ctx, &keptThing{}, "color", colors(new(int)))
		seen.Store(int32(len(list)))
		return err
	})
	must(t, err)
	<-began
	must(t, db.Save(ctx, &keptThing{"x", "red"})) // does not wait for it
	done := make(chan error)
	go func() { done <- ready.Wait(ctx) }()
	goOn <- true
	<-began
	select {
	case <-done:
		t.Fatal("it is not ready for the last commit")
	default:
	}
	goOn <- true
	must(t, <-done)
	if seen.Load() != 2 {
		t.Fatalf("it saw %d records", seen.Load())
	}
	ready.Again()
	<-began
	must(t, db.Close()) // ends the work
	if err := ready.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := db.KeepReady(func(context.Context, Node) error { return nil }); !errors.Is(err, berrors.ErrDatabaseNotOpen) {
		t.Fatal(err)
	}
}

func TestAWorkThatFailedIsDoneAgain(t *testing.T) {
	ctx, db := context.Background(), things(t, 1)
	no := errors.New("no")
	fails := atomic.Bool{}
	fails.Store(true)
	ready, err := db.KeepReady(func(ctx context.Context, tx Node) error {
		if fails.Load() {
			return no
		}
		return nil
	})
	must(t, err)
	if err := ready.Wait(ctx); !errors.Is(err, no) {
		t.Fatal(err)
	}
	fails.Store(false)
	must(t, db.Save(ctx, &keptThing{"x", "red"}))
	must(t, ready.Wait(ctx))
	if _, err := db.KeepReady(nil); !errors.Is(err, ErrNilParam) {
		t.Fatal(err)
	}
}

// Many write, read and wait at the same time, and what is ready is what was written.
func TestReadyUnderWrites(t *testing.T) {
	ctx, db := context.Background(), things(t, 200)
	ready, err := db.KeepReady(func(ctx context.Context, tx Node) error {
		_, err := tx.Kept(ctx, &keptThing{}, "color", colors(new(int)))
		return err
	})
	must(t, err)
	var all sync.WaitGroup
	for w := range 4 {
		all.Go(func() {
			random := rand.New(rand.NewPCG(uint64(w), 1))
			for i := range 60 {
				if err := db.WriteTogether(ctx, func(tx Node) error {
					return tx.Save(ctx, &keptThing{fmt.Sprintf("%05d", random.IntN(250)), fmt.Sprint(w, i)})
				}); err != nil {
					t.Error(err)
				}
				if i%9 == 0 {
					if err := ready.Wait(ctx); err != nil {
						t.Error(err)
					}
				}
				if err := db.ReadTransaction(ctx, func(tx Node) error {
					_, err := tx.Kept(ctx, &keptThing{}, "color", colors(new(int)))
					return err
				}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	all.Wait()
	must(t, ready.Wait(ctx))
	if made := keptAsRead(t, "at the end", db); made != 0 {
		t.Fatalf("%d records were not ready", made)
	}
}
