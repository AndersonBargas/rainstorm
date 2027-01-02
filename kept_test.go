package rainstorm

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"testing"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

type keptThing struct {
	ID    string `rainstorm:"id"`
	Color string `rainstorm:"index"`
}

func (keptThing) RainstormBucketName() string { return "things" }

// colors is a form of the records that counts how many were made.
func colors(made *int) func(string, func(any) error) (any, error) {
	return func(_ string, decode func(any) error) (any, error) {
		*made++
		var r keptThing
		err := decode(&r)
		return r.Color, err
	}
}

// keptAsRead compares what is kept with what reading every record gives, and returns
// how many records were read for it.
func keptAsRead(t *testing.T, when string, n Node) int {
	t.Helper()
	ctx, made := context.Background(), 0
	kept, err := n.Kept(ctx, &keptThing{}, "color", colors(&made))
	if err != nil {
		t.Fatal(when, err)
	}
	var all []keptThing
	if err := n.All(ctx, &all); err != nil {
		t.Fatal(when, err)
	}
	if len(kept) != len(all) {
		t.Fatalf("%s: %d records, want %d", when, len(kept), len(all))
	}
	for i, r := range all {
		if kept[i].ID != r.ID || kept[i].Value != r.Color {
			t.Fatalf("%s: record %d is %v, want %v", when, i, *kept[i], r)
		}
	}
	return made
}

func TestKeptReadsOnlyWhatChanged(t *testing.T) {
	ctx := context.Background()
	for name, options := range followed {
		t.Run(name, func(t *testing.T) {
			db := openSealed(t, filepath.Join(t.TempDir(), "a.db"), options...)
			for i := range 100 {
				must(t, db.Save(ctx, &keptThing{fmt.Sprintf("%03d", i), "red"}))
			}
			undo := errors.New("undo")
			for _, step := range []struct {
				name string
				do   func() error
				read int
			}{
				{"first", func() error { return nil }, 100},
				{"nothing", func() error { return nil }, 0},
				{"save", func() error { return db.Save(ctx, &keptThing{"050", "blue"}) }, 1},
				{"update a field", func() error { return db.UpdateField(ctx, &keptThing{ID: "051"}, "Color", "blue") }, 1},
				{"new ones at both ends", func() error {
					return errors.Join(db.Save(ctx, &keptThing{"", "x"}), db.Save(ctx, &keptThing{"!", "blue"}), db.Save(ctx, &keptThing{"zzz", "blue"}))
				}, 2},
				{"delete", func() error { return db.DeleteStruct(ctx, &keptThing{ID: "000"}) }, 0},
				{"delete by query", func() error { return db.Select().Limit(3).Delete(ctx, &keptThing{}) }, 0},
				{"undone", func() error {
					return db.WriteTransaction(ctx, func(tx Node) error {
						must(t, tx.Save(ctx, &keptThing{"060", "green"}))
						must(t, tx.DeleteStruct(ctx, &keptThing{ID: "061"}))
						if got := keptAsRead(t, "in the transaction", tx); got != 1 {
							t.Errorf("in the transaction: read %d", got)
						}
						return undo
					})
				}, 0},
				{"after the undone", func() error { return db.Save(ctx, &keptThing{"070", "green"}) }, 1},
				{"native transaction with Attach", func() error {
					return db.NativeDB().Update(func(btx *bolt.Tx) error {
						tx, err := db.Attach(btx)
						must(t, err)
						return tx.Save(ctx, &keptThing{"071", "green"})
					})
				}, 1},
				{"together", func() error {
					return db.WriteTogether(ctx, func(n Node) error { return n.Save(ctx, &keptThing{"072", "green"}) })
				}, 1},
				{"drop", func() error { return db.Drop(ctx, &keptThing{}) }, 0},
				{"again", func() error { return db.Save(ctx, &keptThing{"1", "red"}) }, 1},
			} {
				if err := step.do(); err != nil && !errors.Is(err, undo) && !errors.Is(err, ErrZeroID) {
					t.Fatal(step.name, err)
				}
				if got := keptAsRead(t, step.name, db); got != step.read {
					t.Errorf("%s: read %d records, want %d", step.name, got, step.read)
				}
			}
		})
	}
}

// Whatever happens, in any order, each transaction gets what it sees.
func TestKeptFollowsEveryHistory(t *testing.T) {
	defer func(n int) { changesKept = n }(changesKept)
	changesKept = 8 // so that the log is too short at times
	ctx := context.Background()
	undo := errors.New("undo")
	for seed := range uint64(30) {
		random := rand.New(rand.NewPCG(seed, 2))
		db := openSealed(t, filepath.Join(t.TempDir(), "a.db"), BoltOptions(0o600, &bolt.Options{InitialMmapSize: 1 << 26})) // the old readers hold no writer
		n := db.From("place")
		var old []*bolt.Tx
		t.Cleanup(func() { // or a failure would wait for them to close the database
			for _, tx := range old {
				_ = tx.Rollback()
			}
		})
		for step := range 150 {
			when := fmt.Sprintf("seed %d step %d", seed, step)
			if random.IntN(6) == 0 {
				tx, err := db.NativeDB().Begin(false)
				must(t, err)
				old = append(old, tx)
			}
			err := db.WriteTransaction(ctx, func(tx Node) error {
				tx = tx.From("place")
				for range random.IntN(6) {
					id := fmt.Sprint(random.IntN(20))
					switch random.IntN(12) {
					case 0, 1, 2:
						if err := tx.DeleteStruct(ctx, &keptThing{ID: id}); err != nil && !errors.Is(err, ErrNotFound) {
							return err
						}
					case 3:
						if random.IntN(3) == 0 {
							if err := tx.Drop(ctx, "things"); err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, berrors.ErrBucketNotFound) {
								return err
							}
						}
					case 4:
						must(t, tx.Init(ctx, &keptThing{}))
					default:
						must(t, tx.Save(ctx, &keptThing{id, fmt.Sprint(random.IntN(1000))}))
					}
					if random.IntN(3) == 0 {
						keptAsRead(t, when+" writing", tx)
					}
				}
				if random.IntN(4) == 0 {
					return undo
				}
				return nil
			})
			if err != nil && !errors.Is(err, undo) {
				t.Fatal(when, err)
			}
			if random.IntN(2) == 0 {
				keptAsRead(t, when, n)
			}
			if len(old) > 0 && random.IntN(2) == 0 {
				i := random.IntN(len(old))
				tx, err := db.Attach(old[i])
				must(t, err)
				keptAsRead(t, when+" old reader", tx.From("place"))
				if random.IntN(2) == 0 {
					must(t, old[i].Rollback())
					old = append(old[:i], old[i+1:]...)
				}
			}
		}
		for _, tx := range old {
			must(t, tx.Rollback())
		}
		old = nil
	}
}

// Many read while others write. Each sees one moment, and what one has does not change.
func TestKeptWithManyReaders(t *testing.T) {
	ctx := context.Background()
	db := openSealed(t, filepath.Join(t.TempDir(), "a.db"))
	save := func(round int) {
		must(t, db.WriteTransaction(ctx, func(tx Node) error {
			for i := range 20 {
				if err := tx.Save(ctx, &keptThing{fmt.Sprintf("%02d", i), fmt.Sprint(round)}); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	save(0)
	done := make(chan struct{})
	var wait sync.WaitGroup
	for range 8 {
		wait.Go(func() {
			made := 0
			for {
				select {
				case <-done:
					return
				default:
				}
				kept, err := db.Kept(ctx, &keptThing{}, "color", colors(&made))
				if err != nil || len(kept) != 20 {
					t.Errorf("%d records, %v", len(kept), err)
					return
				}
				for _, r := range kept {
					if r.Value != kept[0].Value {
						t.Errorf("%v with %v", *r, *kept[0])
						return
					}
				}
			}
		})
	}
	for round := range 100 {
		save(round)
	}
	close(done)
	wait.Wait()
	keptAsRead(t, "at the end", db)
}

func TestKeptMemory(t *testing.T) {
	ctx := context.Background()
	record := 0
	open := func(limit int) *DB {
		db := openSealed(t, filepath.Join(t.TempDir(), "a.db"), KeepMemory(limit))
		for i := range 10 {
			must(t, db.Save(ctx, &keptThing{fmt.Sprint(i), "red"}))
		}
		return db
	}
	read := func(db *DB, as string) int {
		made := 0
		_, err := db.Kept(ctx, "things", as, colors(&made))
		must(t, err)
		return made
	}
	db := open(1 << 20)
	read(db, "a")
	record = db.kept.used

	db = open(2 * record) // for two forms of them
	for i, step := range []struct {
		as   string
		want int
	}{{"a", 10}, {"b", 10}, {"a", 0}, {"c", 10}, {"a", 0}, {"b", 10}, {"c", 10}} {
		if got := read(db, step.as); got != step.want {
			t.Errorf("step %d: read %d of %s, want %d", i, got, step.as, step.want)
		}
	}
	if db.kept.used != 2*record || db.kept.order.Len() != 2 {
		t.Errorf("%d bytes in %d forms, want %d in 2", db.kept.used, db.kept.order.Len(), 2*record)
	}
	for i := range 10 {
		must(t, db.DeleteStruct(ctx, &keptThing{ID: fmt.Sprint(i)}))
		read(db, "b")
		read(db, "c")
	}
	if db.kept.used != 0 {
		t.Errorf("%d bytes of nothing", db.kept.used)
	}

	for _, limit := range []int{0, record - 1} {
		db = open(limit)
		for range 2 {
			if got := read(db, "a"); got != 10 {
				t.Errorf("limit %d: read %d, want all 10 each time", limit, got)
			}
		}
		if len(db.kept.places) != 0 {
			t.Errorf("limit %d: %d places", limit, len(db.kept.places))
		}
	}
}

func TestKeptRefuses(t *testing.T) {
	ctx, db := context.Background(), openSealed(t, filepath.Join(t.TempDir(), "a.db"))
	must(t, db.Save(ctx, &keptThing{"1", "red"}))
	made, no := 0, errors.New("no")
	if _, err := db.Kept(ctx, "things", "color", nil); !errors.Is(err, ErrNilParam) {
		t.Error(err)
	}
	if _, err := db.Kept(ctx, "", "color", colors(&made)); !errors.Is(err, ErrNoName) {
		t.Error(err)
	}
	if _, err := db.Kept(ctx, "things", "color", func(string, func(any) error) (any, error) { return nil, no }); !errors.Is(err, no) {
		t.Error(err)
	}
	keptAsRead(t, "after an error", db) // which is not kept
	over, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := db.Kept(over, "things", "color", colors(&made)); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	if got, err := db.Kept(ctx, "nothing", "color", colors(&made)); err != nil || len(got) != 0 {
		t.Error(got, err)
	}
}

func BenchmarkKeptAfterOneChange(b *testing.B) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(b.TempDir(), "a.db"), BoltOptions(0o600, &bolt.Options{NoSync: true}))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.WriteTransaction(ctx, func(tx Node) error {
		for i := range 80000 {
			if err := tx.Save(ctx, &keptThing{fmt.Sprintf("%06d", i), "red"}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	made := 0
	for i := 0; b.Loop(); i++ {
		b.StopTimer()
		if err := db.Save(ctx, &keptThing{fmt.Sprintf("%06d", i%80000), fmt.Sprint(i)}); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if _, err := db.Kept(ctx, "things", "color", colors(&made)); err != nil {
			b.Fatal(err)
		}
	}
}
