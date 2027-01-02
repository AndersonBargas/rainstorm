package rainstorm

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/AndersonBargas/rainstorm/v6/codec"
	bolt "go.etcd.io/bbolt"
)

type mood string

type encodedRecord struct {
	ID     string  `rainstorm:"id"`
	Amount float64 `rainstorm:"index"`
	Free   bool    `rainstorm:"index"`
	Mood   mood    `rainstorm:"index"`
	Any    any     `rainstorm:"index"`
	Number float64 `rainstorm:"unique"`
}

// before is the codec as it was: it encrypts indexed values as it does records.
type before struct{ codec.Sealer }

func findsEncoded(t *testing.T, when string, n Node, want int) {
	t.Helper()
	ctx := context.Background()
	for field, value := range map[string]any{"Amount": 1.5, "Free": true, "Mood": mood("good"), "Any": 2.5} {
		var list []encodedRecord
		if err := n.Find(ctx, field, value, &list); err != nil || len(list) != want {
			t.Errorf("%s: find %s: %d records, %v; want %d", when, field, len(list), err, want)
		}
	}
	var one encodedRecord
	if err := n.One(ctx, "Number", 1.0, &one); err != nil || one.ID != "a" {
		t.Errorf("%s: one: %q, %v", when, one.ID, err)
	}
}

func encoded(id string, number float64) *encodedRecord {
	return &encodedRecord{ID: id, Amount: 1.5, Free: true, Mood: "good", Any: 2.5, Number: number}
}

// Values that the codec encodes are found although it encrypts.
func TestEncodedValuesAreFoundWhenEncrypted(t *testing.T) {
	ctx := context.Background()
	for name, options := range map[string][]OpenOption{"readable": nil, "sealed": {EncryptIndexes()}} {
		t.Run(name, func(t *testing.T) {
			db := openSealed(t, filepath.Join(t.TempDir(), "a.db"), options...)
			for _, r := range []*encodedRecord{encoded("a", 1), encoded("b", 2), encoded("a", 1)} {
				if err := db.Save(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
			findsEncoded(t, "saved", db, 2)
			if err := db.Save(ctx, encoded("c", 1)); !errors.Is(err, ErrAlreadyExists) {
				t.Errorf("a second record with a unique number: %v", err)
			}
			if err := db.DeleteStruct(ctx, encoded("b", 2)); err != nil {
				t.Fatal(err)
			}
			findsEncoded(t, "deleted", db, 1)
			if err := db.ReIndex(ctx, &encodedRecord{}); err != nil {
				t.Fatal(err)
			}
			findsEncoded(t, "reindexed", db, 1)
			if err := db.Set(ctx, "kv", 1.5, "x"); err != nil {
				t.Fatal(err)
			}
			var x string
			if err := db.Get(ctx, "kv", 1.5, &x); err != nil || x != "x" {
				t.Errorf("a key with decimals: %q, %v", x, err)
			}
		})
	}
}

// unfit writes records as the version before did.
func unfit(t *testing.T, path string, records ...*encodedRecord) {
	t.Helper()
	db := openSealed(t, path, EncryptIndexes())
	n := db.Node.(*node)
	n.codec = before{n.codec.(codec.Sealer)}
	for _, r := range records {
		if err := db.Save(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.NativeDB().Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("encodedRecord"))
		return b.ForEachBucket(func(name []byte) error {
			if g := b.Bucket(name).Bucket([]byte(generationBucket)); g != nil {
				return g.Delete([]byte(keysKey))
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	var list []encodedRecord
	if err := db.Find(context.Background(), "Amount", 1.5, &list); !errors.Is(err, ErrNotFound) {
		t.Fatalf("this is not how it was: %d records, %v", len(list), err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// An encrypted index from before answers right at once, and the next write repairs it.
func TestEncodedValuesIndexedBefore(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "a.db")
	unfit(t, path, encoded("a", 1), encoded("b", 2))
	db := openSealed(t, path, EncryptIndexes())
	findsEncoded(t, "before a write", db, 2)
	if err := db.Save(ctx, encoded("c", 3)); err != nil {
		t.Fatal(err)
	}
	findsEncoded(t, "after a write", db, 3)
	if err := db.NativeDB().View(func(tx *bolt.Tx) error {
		for _, field := range []string{"Amount", "Free", "Mood", "Any", "Number"} {
			column := tx.Bucket([]byte("encodedRecord")).Bucket([]byte(sealedPrefix + field))
			if column.Bucket([]byte(generationBucket)).Get([]byte(keysKey)) == nil {
				t.Errorf("%s was not made again", field)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Two records that already share a unique value stop the writes of the type, and
// nothing is lost. With the tag index in the place of unique they can be told apart.
func TestEncodedValuesRepeatedBefore(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "a.db")
	unfit(t, path, encoded("a", 1), encoded("b", 1))
	db := openSealed(t, path, EncryptIndexes())
	if err := db.Save(ctx, encoded("c", 3)); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("save: %v", err)
	}
	var all []encodedRecord
	if err := db.All(ctx, &all); err != nil || len(all) != 2 {
		t.Fatalf("%d records, %v", len(all), err)
	}
	{
		type encodedRecord struct {
			ID     string  `rainstorm:"id"`
			Amount float64 `rainstorm:"index"`
			Free   bool    `rainstorm:"index"`
			Mood   mood    `rainstorm:"index"`
			Any    any     `rainstorm:"index"`
			Number float64 `rainstorm:"index"`
		}
		var same []encodedRecord
		if err := db.Find(ctx, "Number", 1.0, &same); err != nil || len(same) != 2 {
			t.Fatalf("%d records share the number, %v", len(same), err)
		}
		same[1].Number = 2
		if err := db.Save(ctx, &same[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Save(ctx, encoded("c", 2)); !errors.Is(err, ErrAlreadyExists) {
		t.Errorf("a number that is taken: %v", err)
	}
	if err := db.Save(ctx, encoded("c", 3)); err != nil {
		t.Error(err)
	}
	findsEncoded(t, "told apart", db, 3)
}
