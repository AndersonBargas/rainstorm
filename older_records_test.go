package rainstorm

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/AndersonBargas/rainstorm/v6/codec/aes"
	"github.com/AndersonBargas/rainstorm/v6/codec/json"
)

// A field can get its index when there are records already. They are found all the
// same: before any other write, in the write that makes the index, and after it.
func TestIndexOfOlderRecords(t *testing.T) {
	type before struct {
		ID    int `rainstorm:"id"`
		Color string
		Code  string
	}
	type after struct {
		ID    int    `rainstorm:"id"`
		Color string `rainstorm:"index"`
		Code  string `rainstorm:"unique"`
	}
	codec, err := aes.NewAES(json.Codec, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	for name, options := range map[string][]OpenOption{
		"readable": nil, "encrypted": {Codec(codec), EncryptIndexes()},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db, err := Open(ctx, filepath.Join(t.TempDir(), "older.db"), options...)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			// Both types in one bucket: only the tags are new.
			old, now := db.From("things"), db.From("things")
			oldType, nowType := nameless(reflect.TypeFor[before]()), nameless(reflect.TypeFor[after]())
			save := func(n Node, as reflect.Type, id int, color, code string) error {
				rec := reflect.New(as)
				rec.Elem().Field(0).SetInt(int64(id))
				rec.Elem().Field(1).SetString(color)
				rec.Elem().Field(2).SetString(code)
				return n.Save(ctx, rec.Interface())
			}
			for i := 1; i <= 6; i++ {
				color := []string{"", "red", "blue"}[i%3]
				if err := save(old, oldType, i, color, strconv.Itoa(i)); err != nil {
					t.Fatal(err)
				}
			}
			found := func(n Node, color string, want ...int) {
				t.Helper()
				out := reflect.New(reflect.SliceOf(nowType))
				if err := n.Find(ctx, "Color", color, out.Interface()); err != nil {
					t.Fatal(err)
				}
				var ids []int
				for i := range out.Elem().Len() {
					ids = append(ids, int(out.Elem().Index(i).Field(0).Int()))
				}
				if !reflect.DeepEqual(ids, want) {
					t.Fatalf("%s: %v, want %v", color, ids, want)
				}
			}
			byCode := func(code string, want int) {
				t.Helper()
				out := reflect.New(nowType)
				if err := now.One(ctx, "Code", code, out.Interface()); err != nil {
					t.Fatal(err)
				}
				if got := int(out.Elem().Field(0).Int()); got != want {
					t.Fatalf("code %s is %d, want %d", code, got, want)
				}
			}

			found(now, "red", 1, 4)
			byCode("5", 5)
			all := reflect.New(reflect.SliceOf(nowType)) // without the ones that have no color
			if err := now.AllByIndex(ctx, "Color", all.Interface()); err != nil || all.Elem().Len() != 4 {
				t.Fatalf("by index: %d, %v", all.Elem().Len(), err)
			}
			undo := errors.New("undo")
			if err := db.WriteTransaction(ctx, func(tx Node) error {
				found(tx.From("things"), "red", 1, 4) // it may write, so it makes the index
				return undo
			}); !errors.Is(err, undo) {
				t.Fatal(err)
			}
			if err := save(now, nowType, 7, "red", "7"); err != nil {
				t.Fatal(err)
			}
			found(now, "red", 1, 4, 7)
			if err := save(now, nowType, 8, "red", "2"); !errors.Is(err, ErrAlreadyExists) {
				t.Fatalf("the unique code of an older record: %v", err)
			}
			if err := save(now, nowType, 1, "blue", "1"); err != nil {
				t.Fatal(err)
			}
			found(now, "red", 4, 7)
			found(now, "blue", 1, 2, 5)
			byCode("5", 5)
			if err := now.ReIndex(ctx, reflect.New(nowType).Interface()); err != nil {
				t.Fatal(err)
			}
			found(now, "blue", 1, 2, 5)
			byCode("7", 7)
			if err := save(now, nowType, 9, "green", "3"); !errors.Is(err, ErrAlreadyExists) {
				t.Fatalf("after ReIndex: %v", err)
			}
		})
	}
}

// nameless is the same struct without a name, so that the records of two of them are
// in the same bucket.
func nameless(t reflect.Type) reflect.Type {
	var fields []reflect.StructField
	for i := range t.NumField() {
		fields = append(fields, t.Field(i))
	}
	return reflect.StructOf(fields)
}
