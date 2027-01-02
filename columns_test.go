package rainstorm

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type worker struct {
	id, name string
	boss     any // the ID of a worker
	level    any // a number
}

func workersOf(keys *Keys) *ColumnKeeper[*worker] {
	return KeepColumns(keys, func(w *worker) string { return w.id }, func(w *worker, field string) any {
		switch field {
		case "name":
			return w.name
		case "boss":
			return w.boss
		}
		return w.level
	}, "boss")
}

func findWorker(rows []*worker, id any) int {
	text, _ := id.(string)
	at, ok := slices.BinarySearchFunc(rows, text, func(w *worker, id string) int { return strings.Compare(w.id, id) })
	if id == nil || !ok {
		return -1
	}
	return at
}

func compareAny(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) }

// columnsAsRows compares every answer with one worked out from the records.
func columnsAsRows(t *testing.T, c *Columns, rows []*worker) {
	t.Helper()
	low := c.Where("level", func(v any) bool { n, ok := v.(float64); return !ok || n < 2 })
	boss := c.Join("boss", c)
	over := boss.Then(boss)
	high := c.Where("level", func(v any) bool { return v == 4.0 })
	counts, chosen := map[any]int{}, []int{}
	for i, w := range rows {
		n, has := w.level.(float64)
		if low[i] != (!has || n < 2) {
			t.Fatalf("row %d: %v is chosen: %v", i, w.level, low[i])
		}
		at, above := findWorker(rows, w.boss), -1
		if at >= 0 {
			above = findWorker(rows, rows[at].boss)
		}
		if int(boss[i]) != at || int(over[i]) != above {
			t.Fatalf("row %d leads to %d and %d, want %d and %d", i, boss[i], over[i], at, above)
		}
		if got, want := boss.In(high)[i], at >= 0 && rows[at].level == 4.0; got != want {
			t.Fatalf("row %d leads to a high level: %v, want %v", i, got, want)
		}
		if low[i] {
			counts[w.level]++
			chosen = append(chosen, i)
		}
	}
	got := map[any]int{}
	byLevel := c.Count("level", low)
	byLevel.All(func(v any, n int) bool { got[v] = n; return true })
	for _, v := range []any{nil, 0.0, 1.0, 2.0, "other"} {
		if byLevel.Of(v) != counts[v] || got[v] != counts[v] {
			t.Fatalf("%v: %d and %d, want %d", v, byLevel.Of(v), got[v], counts[v])
		}
	}
	nameOfBoss := func(row int) any {
		if at := findWorker(rows, rows[row].boss); at >= 0 {
			return rows[at].name
		}
		return nil
	}
	slices.SortStableFunc(chosen, func(a, b int) int {
		return cmp.Or(-compareAny(nameOfBoss(a), nameOfBoss(b)), strings.Compare(rows[a].name, rows[b].name))
	})
	order := []By{{Field: "name", Desc: true, Of: c, Through: boss, Compare: compareAny}, {Field: "name", Compare: compareAny}}
	for _, n := range []int{-1, 0, 1, 7, 1000} {
		want := chosen
		if n >= 0 {
			want = chosen[:min(n, len(chosen))]
		}
		if first := c.First(n, low, order...); !slices.Equal(first, want) {
			t.Fatalf("first %d: %v, want %v", n, first, want)
		}
	}
}

func TestColumnsFollowTheRecords(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	keeper := workersOf(NewKeys())
	made := func(i int) *worker {
		w := &worker{id: fmt.Sprintf("%03d", i), name: fmt.Sprint("n", random.IntN(40))}
		if random.IntN(4) > 0 {
			w.boss = fmt.Sprintf("%03d", random.IntN(200))
		}
		if random.IntN(5) > 0 {
			w.level = float64(random.IntN(5))
		}
		return w
	}
	type moment struct {
		c    *Columns
		rows []*worker
	}
	var moments []moment
	var rows []*worker
	for round := range 300 {
		rows = slices.Clone(rows)
		for range random.IntN(2 + round%40) {
			w := made(random.IntN(200))
			at, ok := slices.BinarySearchFunc(rows, w.id, func(w *worker, id string) int { return strings.Compare(w.id, id) })
			switch {
			case !ok:
				rows = slices.Insert(rows, at, w)
			case random.IntN(3) == 0:
				rows = slices.Delete(rows, at, at+1)
			default:
				rows[at] = w
			}
		}
		given := rows
		if round > 0 && random.IntN(8) == 0 {
			given = moments[random.IntN(round)].rows // who reads in an older transaction
		}
		c := keeper.Of(given)
		columnsAsRows(t, c, given)
		moments = append(moments, moment{c, given})
	}
	var all sync.WaitGroup
	for w := range 4 {
		all.Go(func() {
			for i := w; i < len(moments); i += 4 {
				if moments[i].c.Len() != len(moments[i].rows) {
					t.Error("an older one changed")
					return
				}
				moments[i].c.Count("name", nil).Of("n1")
			}
		})
	}
	all.Wait()
	for i := 0; i < len(moments); i += 7 {
		columnsAsRows(t, moments[i].c, moments[i].rows) // nothing changed the older ones
	}
}

func TestColumnsAskOnlyAboutWhatChanged(t *testing.T) {
	asked := 0
	keeper := KeepColumns(NewKeys(), func(w *worker) string { return w.id }, func(w *worker, _ string) any { asked++; return w.name })
	var rows []*worker
	for i := range 1000 {
		rows = append(rows, &worker{id: fmt.Sprintf("%04d", i), name: "a"})
	}
	if n := keeper.Of(rows).Count("name", nil).Of("a"); n != 1000 || asked != 1000 {
		t.Fatalf("counted %d, asked %d", n, asked)
	}
	asked = 0
	rows = slices.Clone(rows)
	rows[10] = &worker{id: "0010", name: "b"}
	rows = append(rows[:500:500], rows[501:]...)
	if c := keeper.Of(rows).Count("name", nil); c.Of("a") != 998 || c.Of("b") != 1 || asked != 1 {
		t.Fatalf("counted %d and %d, asked %d", c.Of("a"), c.Of("b"), asked)
	}
}

func TestValuesThatAreGoneDoNotStay(t *testing.T) {
	keeper := workersOf(NewKeys())
	var c *Columns
	for round := range 100 {
		rows := []*worker{}
		for i := range 400 {
			rows = append(rows, &worker{id: fmt.Sprintf("%03d", i), name: fmt.Sprint(round, " ", i)})
		}
		c = keeper.Of(rows)
		c.Count("name", nil)
	}
	if size := c.Size(); size > 400*400 {
		t.Errorf("%d bytes", size)
	}
}

func TestValuesThatEqualNothing(t *testing.T) {
	values := []any{math.NaN(), []string{"a"}, map[string]any{}, "a", math.NaN()}
	rows := []int{0, 1, 2, 3, 4}
	c := KeepColumns(NewKeys(), func(i int) string { return fmt.Sprint(i) }, func(i int, _ string) any { return values[i] }).Of(rows)
	if got := c.Where("x", func(v any) bool { _, ok := v.([]string); return ok }); !slices.Equal(got, Rows{false, true, false, false, false}) {
		t.Error(got)
	}
	if n := c.Count("x", nil); n.Of("a") != 1 || n.Of(math.NaN()) != 0 || n.Of([]string{"a"}) != 0 {
		t.Error("counted what equals nothing")
	}
}

func TestRowsAndPlaces(t *testing.T) {
	a, b := Rows{true, true, false}, Rows{false, true, false}
	if got := a.And(b); !slices.Equal(got, b) {
		t.Error(got)
	}
	if got := a.Or(b); !slices.Equal(got, a) {
		t.Error(got)
	}
	if !slices.Equal(Rows(nil).And(a), a) || !slices.Equal(a.And(nil), a) || a.Or(nil) != nil {
		t.Error("nil is not all rows")
	}
	if got := (Places{2, 1, -1}).Only(a); !slices.Equal(got, Places{-1, 1, -1}) {
		t.Error(got)
	}
	defer func() {
		if recover() == nil {
			t.Error("joined by a field that is not one of the refs")
		}
	}()
	c := workersOf(NewKeys()).Of(nil)
	c.Join("name", c)
}

func TestColumnsOfKept(t *testing.T) {
	ctx := context.Background()
	db := openSealed(t, filepath.Join(t.TempDir(), "a.db"))
	for i := range 50 {
		must(t, db.Save(ctx, &keptThing{fmt.Sprintf("%03d", i), "red"}))
	}
	things := KeepColumns(NewKeys(), func(k *KeptRecord) string { return k.ID }, func(k *KeptRecord, _ string) any { return k.Value })
	red := func() int {
		made := 0
		kept, err := db.Kept(ctx, &keptThing{}, "color", colors(&made))
		must(t, err)
		return things.Of(kept).Count("color", nil).Of("red")
	}
	if n := red(); n != 50 {
		t.Error(n)
	}
	must(t, db.Save(ctx, &keptThing{"007", "blue"}))
	must(t, db.DeleteStruct(ctx, &keptThing{ID: "010"}))
	if n := red(); n != 48 {
		t.Error(n)
	}
}

func BenchmarkColumns(b *testing.B) {
	rows := make([]*worker, 80000)
	for i := range rows {
		rows[i] = &worker{id: fmt.Sprintf("%05d", i), name: fmt.Sprint("name ", i*7919%80000), boss: fmt.Sprintf("%05d", i/8), level: float64(i % 9)}
	}
	keeper := workersOf(NewKeys())
	ask := map[string]func(c *Columns){
		"count": func(c *Columns) { c.Count("level", nil) },
		"count-with-a-join": func(c *Columns) {
			c.Count("level", c.Join("boss", c).In(c.Where("level", func(v any) bool { return v == 1.0 })))
		},
		"first-100": func(c *Columns) {
			c.First(100, nil, By{Field: "name", Compare: func(a, b any) int { return strings.Compare(a.(string), b.(string)) }})
		},
	}
	for name, fn := range ask {
		b.Run(name+"/after-a-change", func(b *testing.B) {
			fn(keeper.Of(rows))
			for i := 0; b.Loop(); i++ {
				rows = slices.Clone(rows)
				was := *rows[i%80000]
				rows[i%80000] = &was
				fn(keeper.Of(rows))
			}
		})
	}
}
