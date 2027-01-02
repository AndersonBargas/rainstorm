package rainstorm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndersonBargas/rainstorm/v6/codec/aes"
	"github.com/AndersonBargas/rainstorm/v6/codec/json"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type sale struct {
	ID    string
	Shop  string `rainstorm:"index,with=Name,with=Day+Price"`
	Name  string `rainstorm:"with=ID"`
	Day   time.Time
	Price int
}

// saleBefore writes to the same bucket, by a type that knows no ordered index.
type saleBefore struct {
	ID, Shop, Name string
	Day            time.Time
	Price          int
}

func (saleBefore) RainstormBucketName() string { return "sale" }

type saleWithoutDay struct{ ID, Shop, Name string }

func (saleWithoutDay) RainstormBucketName() string { return "sale" }

func byNameAndID(a, b sale) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) }

func orderedModes(t *testing.T, test func(t *testing.T, db *DB)) {
	for _, mode := range []string{"readable", "encrypted"} {
		t.Run(mode, func(t *testing.T) {
			var opts []OpenOption
			if mode == "encrypted" {
				c, err := aes.NewAES(json.Codec, []byte("0123456789abcdef0123456789abcdef"))
				require.NoError(t, err)
				opts = append(opts, Codec(c), EncryptIndexes())
			}
			db, err := Open(t.Context(), filepath.Join(t.TempDir(), "t.db"), opts...)
			require.NoError(t, err)
			defer db.Close()
			test(t, db)
		})
	}
}

func idsOf(list []sale) []string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = s.ID
	}
	return out
}

// checkSales compares every way to ask with sorting the records.
func checkSales(t *testing.T, n Node, have map[string]sale) {
	t.Helper()
	ctx := t.Context()
	all := make([]sale, 0, len(have))
	for _, s := range have {
		all = append(all, s)
	}
	slices.SortFunc(all, byNameAndID)
	got, err := n.IDs(ctx, &sale{}, "Name+ID", nil)
	require.NoError(t, err)
	require.Equal(t, idsOf(all), got)
	if len(all) == 0 {
		return
	}
	var page []sale
	require.NoError(t, n.AllByIndex(ctx, "Name+ID", &page, Skip(len(all)/2), Limit(3)))
	require.Equal(t, idsOf(all[len(all)/2:min(len(all), len(all)/2+3)]), idsOf(page))
	got, err = n.IDs(ctx, &sale{}, "Name+ID", nil, Reverse(), Limit(4))
	require.NoError(t, err)
	back := slices.Clone(all)
	slices.Reverse(back)
	require.Equal(t, idsOf(back[:min(4, len(back))]), got)

	shop := all[len(all)/3].Shop
	in := slices.DeleteFunc(slices.Clone(all), func(s sale) bool { return s.Shop != shop })
	var found []sale
	require.NoError(t, n.Find(ctx, "Shop+Name", Values{shop}, &found))
	require.Equal(t, idsOf(in), idsOf(found))
	var one sale
	require.NoError(t, n.One(ctx, "Shop+Name", Values{shop, in[0].Name}, &one))
	require.Equal(t, in[0].ID, one.ID)

	slices.SortFunc(in, func(a, b sale) int {
		return cmp.Or(a.Day.Compare(b.Day), cmp.Compare(a.Price, b.Price), cmp.Compare(a.ID, b.ID))
	})
	require.NoError(t, n.Range(ctx, "Shop+Day+Price", Values{shop, in[len(in)/2].Day}, Values{shop}, &found))
	require.Equal(t, in[len(in)-1].ID, found[len(found)-1].ID)
	from, to := in[len(in)/4].Day, in[len(in)*3/4].Day
	in = slices.DeleteFunc(in, func(s sale) bool { return s.Day.Before(from) || s.Day.After(to) })
	require.NoError(t, n.Range(ctx, "Shop+Day+Price", Values{shop, from}, Values{shop, to}, &found))
	require.Equal(t, idsOf(in), idsOf(found))
}

func TestOrderedIndexAgreesWithSorting(t *testing.T) {
	orderedModes(t, func(t *testing.T, db *DB) {
		r := rand.New(rand.NewSource(1))
		words := []string{"", "Ana", "Ana Maria", "Ana\x00", "Ana\x00\x01", "Ana__1", "ana", "É", "\xff\xff", "\x00", "_"}
		have := map[string]sale{}
		for step := range 400 {
			failed := errors.New("no")
			next := map[string]sale{}
			for id, s := range have {
				next[id] = s
			}
			err := db.WriteTransaction(t.Context(), func(tx Node) error {
				for range 1 + r.Intn(3) {
					s := sale{ID: fmt.Sprint("i", r.Intn(60)), Shop: words[r.Intn(4)], Name: words[r.Intn(len(words))],
						Day: time.Unix(int64(r.Intn(8)-4)*86400, int64(r.Intn(2))).UTC(), Price: r.Intn(5) - 2}
					switch at, there := next[s.ID]; {
					case there && r.Intn(4) == 0:
						require.NoError(t, tx.DeleteStruct(t.Context(), &sale{ID: s.ID}))
						delete(next, s.ID)
					case there && r.Intn(4) == 0:
						require.NoError(t, tx.UpdateField(t.Context(), &sale{ID: s.ID}, "Name", s.Name))
						at.Name = s.Name
						next[s.ID] = at
					case r.Intn(4) == 0:
						b := saleBefore(saleBefore{s.ID, s.Shop, s.Name, s.Day, s.Price})
						require.NoError(t, tx.Save(t.Context(), &b))
						next[s.ID] = s
					default:
						require.NoError(t, tx.Save(t.Context(), &s))
						next[s.ID] = s
					}
				}
				if step%10 == 0 {
					checkSales(t, tx, next)
				}
				if r.Intn(5) == 0 {
					return failed
				}
				return nil
			})
			if err == nil {
				have = next
			} else {
				require.ErrorIs(t, err, failed)
			}
			if step%10 == 0 {
				checkSales(t, db, have)
			}
		}
		require.NoError(t, db.ReIndex(t.Context(), &sale{}))
		checkSales(t, db, have)
	})
}

// rawIndexes counts the ordered indexes in the file that are right.
func rawIndexes(t *testing.T, db *DB) (there, right int) {
	require.NoError(t, db.bolt.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte("sale"))
		return eachIndex(bucket, func(name, fieldName string, _ bool) error {
			if isOrdered(fieldName) {
				there++
				o, err := orderedOf(reflect.TypeFor[sale](), fieldName)
				require.NoError(t, err)
				if o.current(bucket, name) {
					right++
				}
			}
			return nil
		})
	}))
	return there, right
}

func TestOrderedIndexNoticesWhatItDidNotFollow(t *testing.T) {
	orderedModes(t, func(t *testing.T, db *DB) {
		have := map[string]sale{}
		for i := range 5 {
			s := saleBefore{ID: fmt.Sprint(i), Name: fmt.Sprint("n", 9-i), Shop: "a"}
			require.NoError(t, db.Save(t.Context(), &s))
			have[s.ID] = sale{ID: s.ID, Name: s.Name, Shop: s.Shop}
		}
		// The records are from before the index: a search reads them.
		checkSales(t, db, have)
		there, _ := rawIndexes(t, db)
		require.Zero(t, there)
		write := func(s sale) {
			require.NoError(t, db.Save(t.Context(), &s))
			have[s.ID] = s
			there, right := rawIndexes(t, db)
			require.Equal(t, []int{3, 3}, []int{there, right})
			checkSales(t, db, have)
		}
		write(sale{ID: "5", Name: "n0", Shop: "a"})

		// An older version writes, removes the record from an index that it does not
		// know, and gives the bucket its next revision.
		require.NoError(t, db.bolt.Update(func(tx *bolt.Tx) error {
			bucket := tx.Bucket([]byte("sale"))
			require.NoError(t, eachIndex(bucket, func(name, fieldName string, sealed bool) error {
				if isOrdered(fieldName) && sealed {
					return bucket.Bucket([]byte(name)).Delete([]byte("2"))
				} else if isOrdered(fieldName) {
					idx, err := getIndex(bucket, tagIdx, fieldName)
					require.NoError(t, err)
					return idx.RemoveID(t.Context(), []byte("2"))
				}
				return nil
			}))
			_, err := bucket.NextSequence()
			return err
		}))
		_, right := rawIndexes(t, db)
		require.Zero(t, right)
		checkSales(t, db, have)
		write(sale{ID: "6", Name: "n5", Shop: "b"})

		// A type that lacks a field cannot keep the index.
		require.NoError(t, db.Save(t.Context(), &saleWithoutDay{ID: "1", Name: "n8", Shop: "b"}))
		have["1"] = sale{ID: "1", Name: "n8", Shop: "b"}
		there, right = rawIndexes(t, db)
		require.Equal(t, []int{2, 2}, []int{there, right})
		checkSales(t, db, have)
		write(sale{ID: "7"})
	})
}

func TestOrderedIndexSeesTheNumbersThatARecordGets(t *testing.T) {
	type entry struct {
		ID  int    `rainstorm:"id,increment"`
		N   uint32 `rainstorm:"increment=5"`
		Who string `rainstorm:"with=N+ID"`
	}
	db, err := Open(t.Context(), filepath.Join(t.TempDir(), "t.db"))
	require.NoError(t, err)
	defer db.Close()
	for range 3 {
		require.NoError(t, db.Save(t.Context(), &entry{Who: "x"}))
	}
	var found []entry
	require.NoError(t, db.Find(t.Context(), "Who+N+ID", Values{"x", 6}, &found))
	require.Equal(t, []entry{{2, 6, "x"}}, found)
}

func TestOrderedValuesSortAsTheirFields(t *testing.T) {
	type numbers struct {
		F *float64
		U uint8
		B bool
		I int16
	}
	num := func(f float64) *float64 { return &f }
	in := []numbers{{nil, 0, false, 0}, {nil, 0, false, 1}, {num(math.Inf(-1)), 0, false, 0}, {num(-1.5), 0, false, 0}, {num(-0.5), 0, false, 0},
		{num(0), 0, false, -3}, {num(0), 0, false, 300}, {num(0), 0, true, -9}, {num(0), 1, false, 0}, {num(0), 255, false, 0}, {num(2), 0, false, 0}, {num(math.Inf(1)), 0, false, 0}}
	o, err := orderedOf(reflect.TypeFor[numbers](), "F+U+B+I")
	require.NoError(t, err)
	for i := 1; i < len(in); i++ {
		a, b := o.value(reflect.ValueOf(in[i-1])), o.value(reflect.ValueOf(in[i]))
		require.Negative(t, strings.Compare(string(a), string(b)), "%d", i)
	}
	zero, minus := num(0), num(math.Copysign(0, -1))
	require.Equal(t, o.value(reflect.ValueOf(numbers{F: zero})), o.value(reflect.ValueOf(numbers{F: minus})))
}

func TestOrderedIndexRefuses(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	require.NoError(t, err)
	defer db.Close()
	require.ErrorIs(t, db.Save(ctx, &struct {
		ID   string
		Name string `rainstorm:"with=Nobody"`
	}{ID: "1"}), ErrBadOrder)
	require.ErrorIs(t, db.Save(ctx, &struct {
		ID   string
		Name string `rainstorm:"with=Tags"`
		Tags []string
	}{ID: "1"}), ErrBadOrder)

	require.NoError(t, db.Save(ctx, &sale{ID: "1"}))
	var found []sale
	require.ErrorIs(t, db.Find(ctx, "Shop+Name", Values{1}, &found), ErrIncompatibleValue)
	require.ErrorIs(t, db.Find(ctx, "Shop+Name", Values{"a", "b", "c"}, &found), ErrIncompatibleValue)
	require.ErrorIs(t, db.Find(ctx, "Shop+Name", Values{"a"}, &found), ErrNotFound)
	require.ErrorIs(t, db.Prefix(ctx, "Shop+Name", "a", &found), ErrIncompatibleValue)
	require.Error(t, db.Find(ctx, "Name+Shop", Values{"a"}, &found))
	_, err = db.IDs(ctx, &sale{}, "Price", 1)
	require.Error(t, err)
	ids, err := db.IDs(ctx, &sale{}, "Shop", "")
	require.NoError(t, err)
	require.Empty(t, ids)
}
