package rainstorm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/AndersonBargas/rainstorm/v6/codec/aes"
	"github.com/AndersonBargas/rainstorm/v6/codec/json"
	"github.com/AndersonBargas/rainstorm/v6/q"
	bolt "go.etcd.io/bbolt"
)

type sealedRecord struct {
	ID    int    `rainstorm:"id"`
	Group string `rainstorm:"index"`
	Name  string `rainstorm:"unique"`
	Level int    `rainstorm:"index"`
}

func openSealed(t testing.TB, path string, options ...OpenOption) *DB {
	t.Helper()
	key := sha256.Sum256([]byte("a key"))
	c, err := aes.NewAES(json.Codec, key[:])
	if err != nil {
		t.Fatal(err)
	}
	db, err := Open(context.Background(), path, append([]OpenOption{Codec(c), BoltOptions(0o600, &bolt.Options{NoSync: true})}, options...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// searches asks the same of a node in many ways.
func searches(ctx context.Context, n Node, r *rand.Rand) string {
	var out strings.Builder
	say := func(what string, list []sealedRecord, err error) {
		if errors.Is(err, ErrNotFound) {
			err, list = nil, nil // a list index says it, and a missing bucket too
		}
		fmt.Fprintf(&out, "%s: %v %v\n", what, list, err)
	}
	group, name, level := fmt.Sprint("g", r.IntN(6)), fmt.Sprint("n", r.IntN(60)), r.IntN(9)
	options := []FindOption{Skip(r.IntN(3)), Limit(r.IntN(12) - 1)}
	if r.IntN(2) == 0 {
		options = append(options, Reverse())
	}
	var list []sealedRecord
	err := n.Find(ctx, "Group", group, &list, options...)
	say("find "+group, list, err)
	list = nil
	err = n.Find(ctx, "Level", level, &list, options...)
	say(fmt.Sprint("find ", level), list, err)
	list = nil
	err = n.Range(ctx, "Group", group, "g4", &list, options...)
	say("range "+group, list, err)
	list = nil
	err = n.Range(ctx, "Name", "n2", name, &list, options...)
	say("range to "+name, list, err)
	list = nil
	err = n.Prefix(ctx, "Name", name[:2], &list, options...)
	say("prefix "+name[:2], list, err)
	list = nil
	err = n.AllByIndex(ctx, "Level", &list, options...)
	say("by level", list, err)
	list = nil
	err = n.AllByIndex(ctx, "Name", &list)
	say("by name", list, err)
	var one sealedRecord
	err = n.One(ctx, "Name", name, &one)
	say("one "+name, []sealedRecord{one}, err)
	return out.String()
}

// Everything that a sealed index answers is what a readable one does: in the
// transaction that writes, in old ones, and after an undone one, a drop and a reindex.
func TestSealedIndexesAnswerAsReadableOnes(t *testing.T) {
	defer func(n int) { changesKept = n }(changesKept)
	for _, kept := range []int{4, 60, 4096} {
		changesKept = kept
		ctx, dir := context.Background(), t.TempDir()
		plain, private := openSealed(t, filepath.Join(dir, "plain.db")), openSealed(t, filepath.Join(dir, "private.db"), EncryptIndexes())
		r := rand.New(rand.NewPCG(uint64(kept), 2))
		same := func(when string, a, b Node) {
			t.Helper()
			seed := r.Uint64()
			want := searches(ctx, a, rand.New(rand.NewPCG(seed, 0)))
			if got := searches(ctx, b, rand.New(rand.NewPCG(seed, 0))); got != want {
				t.Fatalf("%s:\n%s\nwant:\n%s", when, got, want)
			}
		}
		type old struct{ a, b *bolt.Tx }
		var olds []old
		attached := func(db *DB, tx *bolt.Tx) Node {
			n, err := db.Attach(tx)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		begin := func(db *DB, write bool) *bolt.Tx {
			tx, err := db.NativeDB().Begin(write)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback() }) // before the database is closed
			return tx
		}
		for _, db := range []*DB{plain, private} { // a file that grows waits for the old readers
			if err := db.NativeDB().Update(func(tx *bolt.Tx) error {
				b, err := tx.CreateBucket([]byte("room"))
				if err != nil {
					return err
				}
				return b.Put([]byte("k"), make([]byte, 24<<20))
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.NativeDB().Update(func(tx *bolt.Tx) error { return tx.DeleteBucket([]byte("room")) }); err != nil {
				t.Fatal(err)
			}
		}
		private.encryptIndexes = false // the first records are from before the option
		for i := range 500 {
			if i == 40 {
				private.encryptIndexes = true
				same("before the first write", plain, private)
			}
			if r.IntN(15) == 0 {
				private.sealed, private.unsealed = newSealedColumns(), unsealedValues{} // as when it is opened again
			}
			txa, txb := begin(plain, true), begin(private, true)
			a, b := attached(plain, txa), attached(private, txb)
			for range r.IntN(12) {
				rec := sealedRecord{ID: 1 + r.IntN(50), Group: fmt.Sprint("g", r.IntN(6)), Name: fmt.Sprint("n", r.IntN(60)), Level: r.IntN(9)}
				var do func(Node) error
				switch what := r.IntN(20); {
				case what < 12:
					do = func(n Node) error { rec := rec; return n.Save(ctx, &rec) }
				case what < 15:
					do = func(n Node) error { return n.DeleteStruct(ctx, &sealedRecord{ID: rec.ID}) }
				case what < 17:
					do = func(n Node) error { return n.UpdateField(ctx, &sealedRecord{ID: rec.ID}, "Group", "") }
				case what < 18:
					do = func(n Node) error { return n.Select(q.Eq("Level", rec.Level)).Delete(ctx, &sealedRecord{}) }
				case what < 19 && r.IntN(4) == 0:
					do = func(n Node) error { return n.ReIndex(ctx, &sealedRecord{}) }
				case r.IntN(8) == 0:
					do = func(n Node) error { return n.Drop(ctx, &sealedRecord{}) }
				default:
					same("while writing", a, b)
					continue
				}
				ea, eb := do(a), do(b)
				if fmt.Sprint(ea) != fmt.Sprint(eb) {
					t.Fatalf("step %d: %v, want %v", i, eb, ea)
				}
				if ea != nil { // half of it may be done
					goto undo
				}
			}
			if r.IntN(4) > 0 {
				if err := errors.Join(txa.Commit(), txb.Commit()); err != nil {
					t.Fatal(err)
				}
				goto look
			}
		undo:
			_, _ = txa.Rollback(), txb.Rollback()
		look:
			if r.IntN(3) == 0 {
				same("after", plain, private)
			}
			if r.IntN(5) == 0 {
				olds = append(olds, old{begin(plain, false), begin(private, false)})
			}
			for _, o := range olds {
				if r.IntN(6) == 0 {
					same("in an old transaction", attached(plain, o.a), attached(private, o.b))
				}
			}
			if len(olds) > 5 {
				_, _ = olds[0].a.Rollback(), olds[0].b.Rollback()
				olds = olds[1:]
			}
		}
		for _, o := range olds {
			_, _ = o.a.Rollback(), o.b.Rollback()
		}
		// And after it is opened again.
		if err := private.Close(); err != nil {
			t.Fatal(err)
		}
		same("opened again", plain, openSealed(t, filepath.Join(dir, "private.db"), EncryptIndexes()))
	}
}

// Each transaction finds by index what it reads by scanning, while others write.
func TestSealedIndexesWhileOthersWrite(t *testing.T) {
	ctx := context.Background()
	db := openSealed(t, filepath.Join(t.TempDir(), "s.db"), EncryptIndexes())
	done := make(chan struct{})
	var wait sync.WaitGroup
	for range 4 {
		wait.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				if err := db.ReadTransaction(ctx, func(n Node) error {
					group := fmt.Sprint("g", rand.IntN(4))
					var found, all []sealedRecord
					if err := n.Find(ctx, "Group", group, &found); err != nil && !errors.Is(err, ErrNotFound) {
						return err
					}
					if err := n.All(ctx, &all); err != nil {
						return err
					}
					all = slices.DeleteFunc(all, func(r sealedRecord) bool { return r.Group != group })
					if fmt.Sprint(found) != fmt.Sprint(all) {
						return fmt.Errorf("found %v, want %v", found, all)
					}
					return nil
				}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	undo := errors.New("undo")
	for range 400 {
		err := db.WriteTransaction(ctx, func(n Node) error {
			for range 1 + rand.IntN(5) {
				id := 1 + rand.IntN(30)
				if err := n.Save(ctx, &sealedRecord{ID: id, Name: fmt.Sprint(id), Group: fmt.Sprint("g", rand.IntN(4))}); err != nil {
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

func TestSealedIndexesTellNothing(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "s.db")
	db := openSealed(t, path, EncryptIndexes())
	for i := range 20 {
		if err := db.Save(ctx, &sealedRecord{ID: i + 1, Group: "the same secret", Name: fmt.Sprint("secret ", i), Level: 7}); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	if err := db.NativeDB().View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("sealedRecord")).Bucket([]byte(sealedPrefix + "Group")).ForEach(func(_, v []byte) error {
			if v != nil && seen[string(v)] {
				t.Error("two entries of one value look the same")
			}
			seen[string(v)] = true
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("secret")) {
		t.Error("the file tells an indexed value")
	}

	// An entry that was moved to another record is noticed.
	db = openSealed(t, path, EncryptIndexes())
	if err := db.NativeDB().Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("sealedRecord")).Bucket([]byte(sealedPrefix + "Name"))
		one, _ := numbertob(int64(1))
		two, _ := numbertob(int64(2))
		return b.Put(one, bytes.Clone(b.Get(two)))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.One(ctx, "Name", "secret 1", &sealedRecord{}); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a moved entry: %v", err)
	}
}

// Rainstorm does not call Remove, which is part of index.Index.
func TestSealedIndexRemovesAValue(t *testing.T) {
	ctx, db := context.Background(), openSealed(t, filepath.Join(t.TempDir(), "s.db"), EncryptIndexes())
	for i := range 6 {
		if err := db.Save(ctx, &sealedRecord{ID: i + 1, Name: fmt.Sprint(i), Group: fmt.Sprint("g", i%2)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.WriteTransaction(ctx, func(n Node) error {
		in := n.(*node)
		ref := reflect.ValueOf(&sealedRecord{})
		cfg, err := extract(&ref)
		if err != nil {
			return err
		}
		idx, err := in.index(ctx, in.getBucket(in.tx, cfg.Name), cfg.Name, cfg, "Group")
		if err != nil {
			return err
		}
		return idx.Remove(ctx, []byte("g1"))
	}); err != nil {
		t.Fatal(err)
	}
	var left []sealedRecord
	if err := db.AllByIndex(ctx, "Group", &left); err != nil || len(left) != 3 {
		t.Errorf("left %v, %v", left, err)
	}
}

func TestTurningEncryptIndexesOnAndOff(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "s.db")
	open := func(options ...OpenOption) *DB { return openSealed(t, path, options...) }
	rec := &sealedRecord{ID: 1, Group: "g", Name: "n"}
	db := open()
	if err := db.Save(ctx, rec); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	db = open(EncryptIndexes())
	var found []sealedRecord
	look := func(when string, names string) {
		t.Helper()
		found = nil
		if err := db.Find(ctx, "Group", "g", &found, Reverse()); err != nil {
			t.Fatal(when, err)
		}
		got := ""
		for _, r := range found {
			got += r.Name
		}
		if got != names {
			t.Errorf("%s: found %q, want %q", when, got, names)
		}
		if err := db.One(ctx, "Name", "n", &sealedRecord{}); err != nil {
			t.Error(when, err)
		}
	}
	look("before the first write", "n")
	if err := db.WriteTransaction(ctx, func(n Node) error {
		if err := n.Save(ctx, &sealedRecord{ID: 3, Group: "g", Name: "undone"}); err != nil {
			t.Error(err)
		}
		return context.Canceled
	}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for range 2 {
		look("after an undone write", "n")
	}
	if err := db.Save(ctx, &sealedRecord{ID: 2, Group: "g", Name: "n"}); !errors.Is(err, ErrAlreadyExists) {
		t.Errorf("a value that the old records have: %v", err)
	}
	if err := db.Save(ctx, &sealedRecord{ID: 2, Group: "g", Name: "m"}); err != nil {
		t.Fatal(err)
	}
	look("after it", "mn")
	if err := db.NativeDB().View(func(tx *bolt.Tx) error {
		if tx.Bucket([]byte("sealedRecord")).Bucket([]byte(indexPrefix+"Group")) != nil {
			t.Error("the readable index is still there")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	db = open(EncryptIndexes())
	look("opened again", "mn")
	_ = db.Close()

	db = open()
	if err := db.ReIndex(ctx, &sealedRecord{}); err != nil {
		t.Fatal(err)
	}
	look("turned off", "mn")

	if _, err := Open(ctx, filepath.Join(t.TempDir(), "json.db"), EncryptIndexes()); !errors.Is(err, ErrSealerNeeded) {
		t.Errorf("with a codec that does not encrypt: %v", err)
	}
}

func benchmarkIndexes(b *testing.B, run func(b *testing.B, db *DB)) {
	for name, options := range map[string][]OpenOption{"readable": nil, "encrypted": {EncryptIndexes()}} {
		b.Run(name, func(b *testing.B) {
			db := openSealed(b, filepath.Join(b.TempDir(), "b.db"), options...)
			fill(b, db)
			run(b, db)
		})
	}
}

const benchmarkRecords = 10_000

func fill(b *testing.B, db *DB) {
	b.Helper()
	if err := db.WriteTransaction(context.Background(), func(n Node) error {
		for i := range benchmarkRecords {
			if err := n.Save(context.Background(), benchmarkRecord(i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
}

func benchmarkRecord(i int) *sealedRecord {
	return &sealedRecord{ID: i + 1, Group: fmt.Sprint("g", i%500), Name: fmt.Sprint("n", i), Level: 1 + i%9}
}

func BenchmarkIndexSave(b *testing.B) {
	benchmarkIndexes(b, func(b *testing.B, db *DB) {
		i := 0
		for b.Loop() {
			i++
			rec := benchmarkRecord(rand.IntN(benchmarkRecords))
			rec.Name, rec.Group, rec.Level = fmt.Sprint("new", i), fmt.Sprint("g", i%500), 1+i%7
			if err := db.Save(context.Background(), rec); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// A type that nobody writes to since the option was turned on.
func BenchmarkIndexFindUnsealed(b *testing.B) {
	path := filepath.Join(b.TempDir(), "b.db")
	db := openSealed(b, path)
	fill(b, db)
	if err := db.Close(); err != nil {
		b.Fatal(err)
	}
	db = openSealed(b, path, EncryptIndexes())
	for b.Loop() {
		if err := db.One(context.Background(), "Name", "n77", &sealedRecord{}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIndexFind(b *testing.B) {
	benchmarkIndexes(b, func(b *testing.B, db *DB) {
		for b.Loop() {
			var found []sealedRecord
			if err := db.Find(context.Background(), "Group", "g77", &found); err != nil || len(found) != 20 {
				b.Fatal(len(found), err)
			}
		}
	})
}

// The first search after the file is opened reads the column.
func BenchmarkIndexFirstFind(b *testing.B) {
	path := filepath.Join(b.TempDir(), "b.db")
	db := openSealed(b, path, EncryptIndexes())
	fill(b, db)
	for b.Loop() {
		db.sealed = newSealedColumns()
		if err := db.One(context.Background(), "Name", "n77", &sealedRecord{}); err != nil {
			b.Fatal(err)
		}
	}
}
