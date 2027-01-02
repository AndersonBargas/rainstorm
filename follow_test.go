package rainstorm

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/AndersonBargas/rainstorm/v6/q"
	bolt "go.etcd.io/bbolt"
)

// Versions of a type, in one bucket, that do not agree on what is indexed.
type (
	tagged struct {
		ID    int     `rainstorm:"id"`
		Color string  `rainstorm:"index"`
		Price float64 `rainstorm:"index"`
		Code  string  `rainstorm:"unique"`
	}
	untagged struct {
		ID    int `rainstorm:"id"`
		Color string
		Price float64
		Code  string
	}
	lacking struct {
		ID   int `rainstorm:"id"`
		Code string
	}
	swapped struct {
		ID    int    `rainstorm:"id"`
		Color string `rainstorm:"index"`
		Price float64
		Code  string `rainstorm:"index"`
	}
)

var followed = map[string][]OpenOption{"readable": nil, "encrypted": {EncryptIndexes()}}

// Whatever type writes, a search by index finds what reading every record does.
func TestIndexesFollowEveryType(t *testing.T) {
	ctx := context.Background()
	types := []reflect.Type{
		nameless(reflect.TypeFor[tagged]()), nameless(reflect.TypeFor[untagged]()),
		nameless(reflect.TypeFor[lacking]()), nameless(reflect.TypeFor[swapped]()),
	}
	whole := types[0]
	for name, options := range followed {
		t.Run(name, func(t *testing.T) {
			for seed := range uint64(6) {
				random := rand.New(rand.NewPCG(seed, 1))
				db := openSealed(t, filepath.Join(t.TempDir(), fmt.Sprint(seed, ".db")), options...)
				n := db.From("things")
				for step := range 250 {
					typ := types[random.IntN(len(types))]
					rec := reflect.New(typ)
					id := 1 + random.IntN(12)
					rec.Elem().FieldByName("ID").SetInt(int64(id))
					set := func(field string, value any) {
						if f := rec.Elem().FieldByName(field); f.IsValid() {
							f.Set(reflect.ValueOf(value))
						}
					}
					set("Color", []string{"", "red", "blue"}[random.IntN(3)])
					set("Price", float64(random.IntN(3))/2)
					set("Code", []string{"", "a", "b", "c", "d", "e", "f", "g"}[random.IntN(8)])
					var err error
					var did string
					switch random.IntN(8) {
					case 0:
						did, err = "delete", n.DeleteStruct(ctx, rec.Interface())
					case 1:
						did, err = "delete by query", n.Select(q.Eq("ID", id)).Delete(ctx, rec.Interface())
					case 2:
						did, err = "update", n.Update(ctx, rec.Interface())
					case 3:
						did, err = "update field", n.UpdateField(ctx, rec.Interface(), "Code", "")
					default:
						did, err = "save", n.Save(ctx, rec.Interface())
					}
					if err != nil && !errors.Is(err, ErrNotFound) && (typ != whole || !errors.Is(err, ErrAlreadyExists)) {
						t.Fatalf("seed %d step %d: %s with type %d: %v", seed, step, did, slices.Index(types, typ), err)
					}
					when := fmt.Sprintf("seed %d step %d: %s with type %d (%v)", seed, step, did, slices.Index(types, typ), err)
					sameAsReading(t, when, n, whole)
				}
				_ = db.Close()
			}
		})
	}
}

func sameAsReading(t *testing.T, when string, n Node, typ reflect.Type) {
	t.Helper()
	ctx := context.Background()
	all := reflect.New(reflect.SliceOf(typ))
	if err := n.All(ctx, all.Interface()); err != nil {
		t.Fatal(when, err)
	}
	for field, values := range map[string][]any{"Color": {"red", "blue"}, "Price": {0.5, 1.0}, "Code": {"a", "b", "c", "d", "e", "f", "g"}} {
		for _, value := range values {
			var want, got []int64
			for i := range all.Elem().Len() {
				if r := all.Elem().Index(i); r.FieldByName(field).Interface() == value {
					want = append(want, r.Field(0).Int())
				}
			}
			found := reflect.New(reflect.SliceOf(typ))
			if err := n.Find(ctx, field, value, found.Interface()); err != nil && !errors.Is(err, ErrNotFound) {
				t.Fatal(when, err)
			}
			for i := range found.Elem().Len() {
				got = append(got, found.Elem().Index(i).Field(0).Int())
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: %s %v: found %v, want %v", when, field, value, got, want)
			}
		}
	}
}

// A type that does not ask for unique values may repeat one. The type that does asks
// for it again only of what it writes.
func TestUniqueFieldThatAnotherTypeRepeats(t *testing.T) {
	ctx := context.Background()
	for name, options := range followed {
		t.Run(name, func(t *testing.T) {
			n := openSealed(t, filepath.Join(t.TempDir(), "a.db"), options...).From("things")
			save := func(as reflect.Type, id int, code string) error {
				rec := reflect.New(as)
				rec.Elem().FieldByName("ID").SetInt(int64(id))
				rec.Elem().FieldByName("Code").SetString(code)
				return n.Save(ctx, rec.Interface())
			}
			unique, free := nameless(reflect.TypeFor[tagged]()), nameless(reflect.TypeFor[untagged]())
			for _, step := range []struct {
				as   reflect.Type
				id   int
				code string
				want error
			}{
				{unique, 1, "a", nil},
				{unique, 2, "a", ErrAlreadyExists},
				{free, 2, "a", nil},
				{unique, 3, "b", nil}, // others can still be saved
				{unique, 4, "a", ErrAlreadyExists},
				{unique, 2, "c", nil}, // and the repeated one put right
				{unique, 4, "b", ErrAlreadyExists},
				{unique, 1, "a", nil},
			} {
				if err := save(step.as, step.id, step.code); !errors.Is(err, step.want) {
					t.Fatalf("%d %s: %v, want %v", step.id, step.code, err, step.want)
				}
			}
			sameAsReading(t, "after", n, unique)
		})
	}
}

// An index that is not in use is not left to grow old.
func TestIndexesFollowWhenEncryptionChanges(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "a.db")
	with, without := nameless(reflect.TypeFor[tagged]()), nameless(reflect.TypeFor[untagged]())
	for i, options := range [][]OpenOption{nil, {EncryptIndexes()}, nil, {EncryptIndexes()}} {
		db := openSealed(t, path, options...)
		n := db.From("things")
		for id, typ := range []reflect.Type{without, with, without} {
			if i%2 == 1 && typ == with {
				continue // in these, only the other type writes
			}
			rec := reflect.New(typ)
			rec.Elem().Field(0).SetInt(int64(id + 1))
			rec.Elem().Field(1).SetString([]string{"red", "blue"}[(i+id)%2])
			rec.Elem().Field(3).SetString(fmt.Sprint(id))
			if err := n.Save(ctx, rec.Interface()); err != nil {
				t.Fatal(err)
			}
			sameAsReading(t, fmt.Sprint("opening ", i), n, with)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

type (
	inlineColor struct {
		Color string `rainstorm:"index"`
	}
	plainColor struct{ Color string }
	inlined    struct {
		ID   int         `rainstorm:"id"`
		Base inlineColor `rainstorm:"inline"`
	}
	notInlined struct {
		ID   int `rainstorm:"id"`
		Base plainColor
	}
)

func (inlined) RainstormBucketName() string    { return "things" }
func (notInlined) RainstormBucketName() string { return "things" }

// The field of a structure inside the record, which only one of the types indexes.
func TestIndexesFollowInlineFields(t *testing.T) {
	ctx := context.Background()
	for name, options := range followed {
		t.Run(name, func(t *testing.T) {
			db := openSealed(t, filepath.Join(t.TempDir(), "a.db"), options...)
			indexed := func() (out bool) {
				_ = db.bolt.View(func(tx *bolt.Tx) error {
					things := tx.Bucket([]byte("things"))
					out = things.Bucket([]byte(indexPrefix+"Color")) != nil || things.Bucket([]byte(sealedPrefix+"Color")) != nil
					return nil
				})
				return
			}
			if err := db.Save(ctx, &inlined{1, inlineColor{"red"}}); err != nil || !indexed() {
				t.Fatal("not indexed", err)
			}
			if err := db.Save(ctx, &notInlined{1, plainColor{"blue"}}); err != nil || indexed() {
				t.Fatal("still indexed", err)
			}
			if err := db.Save(ctx, &inlined{2, inlineColor{"green"}}); err != nil || !indexed() {
				t.Fatal("not indexed again", err)
			}
		})
	}
}

// UpdateField takes only the named field from what it is given.
func TestUpdateFieldIndexesWhatItSaves(t *testing.T) {
	ctx := context.Background()
	for name, options := range followed {
		t.Run(name, func(t *testing.T) {
			db := openSealed(t, filepath.Join(t.TempDir(), "a.db"), options...)
			if err := db.Save(ctx, &tagged{ID: 1, Color: "red", Price: 1, Code: "a"}); err != nil {
				t.Fatal(err)
			}
			if err := db.UpdateField(ctx, &tagged{ID: 1, Color: "blue", Price: 0.5}, "Code", "b"); err != nil {
				t.Fatal(err)
			}
			sameAsReading(t, "updated", db, reflect.TypeFor[tagged]())
		})
	}
}
