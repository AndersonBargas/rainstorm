package rainstorm

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

type columnRecord struct {
	id     string
	values map[string]any
}

func TestColumnsFollowTheRecords(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	ids := NewDictionary()
	people := NewColumnar[*columnRecord](map[string]*Dictionary{"id": ids, "boss": ids})
	made := func(i int) *columnRecord {
		v := map[string]any{"name": fmt.Sprint("n", random.IntN(50)), "level": float64(random.IntN(5))}
		if random.IntN(4) > 0 {
			v["boss"] = fmt.Sprintf("%04d", random.IntN(400))
		}
		return &columnRecord{fmt.Sprintf("%04d", i), v}
	}
	var rows []*columnRecord
	check := func(c *Columns[*columnRecord], rows []*columnRecord) {
		for _, field := range []string{"name", "level", "boss"} {
			col := c.Column(field)
			require.Len(t, col.Codes, len(rows))
			values := col.Dict.Values()
			for i, r := range rows {
				require.Equal(t, r.values[field], values[col.Codes[i]])
			}
		}
		places, boss := c.Places("id"), c.Column("boss")
		for i, r := range rows {
			at := -1
			if code := boss.Codes[i]; int(code) < len(places) && code > 0 {
				at = int(places[code])
			}
			want, ok := slices.BinarySearchFunc(rows, fmt.Sprint(r.values["boss"]), func(r *columnRecord, id string) int { return strings.Compare(r.id, id) })
			if !ok {
				want = -1
			}
			require.Equal(t, want, at)
		}
	}
	type moment struct {
		c    *Columns[*columnRecord]
		rows []*columnRecord
	}
	var old []moment
	for round := range 300 {
		rows = slices.Clone(rows)
		for range random.IntN(1 + round%40) {
			i := random.IntN(400)
			at, ok := slices.BinarySearchFunc(rows, fmt.Sprintf("%04d", i), func(r *columnRecord, id string) int { return strings.Compare(r.id, id) })
			switch {
			case !ok:
				rows = slices.Insert(rows, at, made(i))
			case random.IntN(3) == 0:
				rows = slices.Delete(rows, at, at+1)
			default:
				rows[at] = made(i)
			}
		}
		given := rows
		if random.IntN(10) == 0 && len(old) > 0 {
			given = old[random.IntN(len(old))].rows // somebody who reads in an older transaction
		}
		c := people.Follow(ColumnRows[*columnRecord]{given, func(r *columnRecord) string { return r.id },
			func(r *columnRecord, f string) any {
				if f == "id" {
					return r.id
				}
				return r.values[f]
			}})
		check(c, given)
		old = append(old, moment{c, given})
	}
	var all sync.WaitGroup
	for w := range 4 {
		all.Go(func() {
			for i := w; i < len(old); i += 4 {
				check(old[i].c, old[i].rows) // nobody changed the older ones
			}
		})
	}
	all.Wait()
}
