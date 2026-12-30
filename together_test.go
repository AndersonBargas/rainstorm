package rainstorm

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	bolt "go.etcd.io/bbolt"
)

type groupedRecord struct {
	ID   string `rainstorm:"id"`
	Name string `rainstorm:"unique"`
}

func openGrouped(t testing.TB) *DB {
	t.Helper()
	db, err := Open(context.Background(), filepath.Join(t.TempDir(), "together.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// busy keeps the database busy until release, which first waits for n writes to come.
func busy(t *testing.T, db *DB) (release func(n int, first func())) {
	t.Helper()
	tx, err := db.NativeDB().Begin(true)
	if err != nil {
		t.Fatal(err)
	}
	return func(n int, first func()) {
		t.Helper()
		for have := 0; have < n; {
			runtime.Gosched()
			db.together.mu.Lock()
			have = len(db.together.waiting)
			db.together.mu.Unlock()
		}
		first()
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWritesThatComeTogetherShareACommit(t *testing.T) {
	ctx, db := context.Background(), openGrouped(t)
	release := busy(t, db)
	var ids sync.Map
	var wait sync.WaitGroup
	for i := range 20 {
		wait.Go(func() {
			if err := db.NativeWriteTogether(ctx, func(tx *bolt.Tx) error {
				ids.Store(tx.ID(), true)
				n, err := db.Attach(tx)
				if err != nil {
					return err
				}
				return n.Save(ctx, &groupedRecord{ID: fmt.Sprint(i), Name: fmt.Sprint(i)})
			}); err != nil {
				t.Error(err)
			}
			// It is there as soon as WriteTogether returns.
			if err := db.One(ctx, "ID", fmt.Sprint(i), &groupedRecord{}); err != nil {
				t.Errorf("record %d: %v", i, err)
			}
		})
	}
	release(20, func() {})
	wait.Wait()
	commits := 0
	ids.Range(func(any, any) bool { commits++; return true })
	if commits != 1 {
		t.Errorf("20 writes took %d commits", commits)
	}
}

func TestAWriteThatFailsDoesNotAffectTheOthers(t *testing.T) {
	ctx, db := context.Background(), openGrouped(t)
	no := errors.New("no")
	canceled, cancel := context.WithCancel(ctx)
	release := busy(t, db)
	results, panicked := make([]error, 12), make([]any, 12)
	var wait sync.WaitGroup
	for i := range results {
		wait.Go(func() {
			defer func() { panicked[i] = recover() }()
			ctx := ctx
			if i == 4 {
				ctx = canceled
			}
			results[i] = db.WriteTogether(ctx, func(n Node) error {
				name := fmt.Sprint(i)
				if i == 5 || i == 6 {
					name = "the same"
				}
				if err := n.Save(ctx, &groupedRecord{ID: fmt.Sprint(i), Name: name}); err != nil {
					return err
				}
				switch i {
				case 2:
					return no
				case 3:
					panic("at the disco")
				}
				return nil
			})
		})
	}
	release(len(results), cancel)
	wait.Wait()

	taken := 0
	for i, err := range results {
		kept := db.One(ctx, "ID", fmt.Sprint(i), &groupedRecord{}) == nil
		want := err == nil && panicked[i] == nil
		if kept != want {
			t.Errorf("write %d: kept %v, error %v, panic %v", i, kept, err, panicked[i])
		}
		switch i {
		case 2:
			if !errors.Is(err, no) {
				t.Errorf("write 2: %v", err)
			}
		case 3:
			if panicked[i] != "at the disco" {
				t.Errorf("write 3 panicked with %v", panicked[i])
			}
		case 4:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("write 4: %v", err)
			}
		case 5, 6:
			if errors.Is(err, ErrAlreadyExists) {
				taken++
			}
		default:
			if err != nil {
				t.Errorf("write %d: %v", i, err)
			}
		}
	}
	if taken != 1 {
		t.Errorf("%d of two writes of one unique name failed, want 1", taken)
	}
}

func TestWriteTogetherRefuses(t *testing.T) {
	ctx, db := context.Background(), openGrouped(t)
	if err := db.WriteTogether(ctx, nil); !errors.Is(err, ErrNilParam) {
		t.Error(err)
	}
	if err := db.NativeWriteTogether(ctx, nil); !errors.Is(err, ErrNilParam) {
		t.Error(err)
	}
	done, cancel := context.WithCancel(ctx)
	cancel()
	if err := db.WriteTogether(done, func(Node) error { t.Error("called"); return nil }); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.WriteTogether(ctx, func(Node) error { return nil }); err == nil {
		t.Error("wrote to a closed database")
	}
}

func benchmarkWriters(b *testing.B, write func(*DB) func(context.Context, func(Node) error) error) {
	for _, writers := range []int{1, 16} {
		b.Run(fmt.Sprint(writers), func(b *testing.B) {
			ctx, db := context.Background(), openGrouped(b)
			b.SetParallelism(max(1, writers/4))
			var mu sync.Mutex
			i := 0
			one := func() {
				mu.Lock()
				i++
				id := fmt.Sprint(i)
				mu.Unlock()
				if err := write(db)(ctx, func(n Node) error { return n.Save(ctx, &groupedRecord{ID: id, Name: id}) }); err != nil {
					b.Error(err)
				}
			}
			if writers == 1 {
				for b.Loop() {
					one()
				}
				return
			}
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					one()
				}
			})
		})
	}
}

func BenchmarkWriteTogether(b *testing.B) {
	benchmarkWriters(b, func(db *DB) func(context.Context, func(Node) error) error { return db.WriteTogether })
}

func BenchmarkWriteTransactions(b *testing.B) {
	benchmarkWriters(b, func(db *DB) func(context.Context, func(Node) error) error { return db.WriteTransaction })
}
