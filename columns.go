package rainstorm

import (
	"container/heap"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"unsafe"
)

// Columns are records turned on their side: for each field, the values of all records
// beside each other, each as a small number. To count, filter, join or find the first
// ones reads only the fields that it needs, and compares numbers.
//
// A row is the place of a record in the list that the Columns were made from. Columns
// do not change, and many can read them at the same time. Those of a field are made
// when it is asked for first.
type Columns struct {
	n     int
	value func(row int, field string) any
	id    func(row int) string
	keys  *Keys
	refs  []string // the fields whose values are IDs

	mu     sync.Mutex
	fields map[string]*column
	places []int32 // see placesOfIDs
}

// column has for each row the number of its value. Number 0 is no value.
type column struct {
	codes []uint32
	dict  *dictionary
}

// Keys are the IDs that fields of Columns hold. Columns that join each other are made
// with the same Keys. An ID stays in them also after nothing has it any more.
type Keys struct{ dict *dictionary }

// NewKeys makes Keys without IDs.
func NewKeys() *Keys { return &Keys{newDictionary()} }

// dictionary gives each value a number. Values only get added.
type dictionary struct {
	mu     sync.RWMutex
	codes  map[any]uint32
	values []any
	bytes  int // of the texts
}

func newDictionary() *dictionary {
	return &dictionary{codes: map[any]uint32{}, values: []any{nil}}
}

// add gives the number of a value. Who calls it holds the lock.
func (d *dictionary) add(v any) uint32 {
	if v == nil {
		return 0
	}
	code, next := uint32(0), uint32(len(d.values))
	switch text, isText := v.(string); {
	case !isText && !plain(v):
		// It equals nothing, also not itself, so it has a number of its own.
	default:
		if code = d.codes[v]; code > 0 {
			return code
		}
		d.codes[v] = next
		d.bytes += len(text)
	}
	d.values = append(d.values, v)
	return next
}

func plain(v any) bool {
	switch v.(type) {
	case string, bool, int, int64:
		return true
	}
	return reflect.ValueOf(v).Comparable() && v == v // NaN is not equal to itself
}

// all gives the values by their number. Nobody may change them.
func (d *dictionary) all() []any {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.values
}

func (d *dictionary) code(v any) uint32 {
	if v == nil || !plain(v) {
		return 0
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.codes[v]
}

// ColumnKeeper makes the Columns of a list of records again and again, and works out
// only what is about records that changed.
type ColumnKeeper[R comparable] struct {
	keys  *Keys
	refs  []string
	id    func(R) string
	value func(r R, field string) any

	mu   sync.Mutex
	rows []R
	last *Columns
}

// KeepColumns makes a ColumnKeeper. R is what stands for a record in memory: two that are
// equal hold the same values. The address that Kept gives is good for that.
//
// id gives the ID of a record. value gives a field of it: a text, a number, a boolean, or
// nil for no value. refs are the fields whose values are IDs of records, for Join. Nobody
// may change a record that was given to a ColumnKeeper.
func KeepColumns[R comparable](keys *Keys, id func(R) string, value func(r R, field string) any, refs ...string) *ColumnKeeper[R] {
	return &ColumnKeeper[R]{keys: keys, refs: slices.Clone(refs), id: id, value: value}
}

// Of gives the Columns of a list, which is in the order of the IDs, each there once.
// Nobody may change the list afterwards. It may also be an older one: the Columns are
// always those of the list that is given.
func (k *ColumnKeeper[R]) Of(rows []R) *Columns {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := &Columns{
		n: len(rows), keys: k.keys, refs: k.refs, fields: map[string]*column{},
		id:    func(row int) string { return k.id(rows[row]) },
		value: func(row int, field string) any { return k.value(rows[row], field) },
	}
	was, before := k.last, k.rows
	k.last, k.rows = out, rows
	if was == nil {
		return out
	}

	// same says where records are in both lists, and news are the other rows.
	type span struct{ from, to, n int }
	var same []span
	var news []int
	i, j := 0, 0
	for j < len(rows) {
		if i < len(before) && before[i] == rows[j] {
			s := span{i, j, 0}
			for i < len(before) && j < len(rows) && before[i] == rows[j] {
				i, j, s.n = i+1, j+1, s.n+1
			}
			same = append(same, s)
			continue
		}
		order := -1
		if i < len(before) {
			order = strings.Compare(k.id(rows[j]), k.id(before[i]))
		}
		if order >= 0 {
			i++ // the record of before is gone, or changed
		}
		if order <= 0 {
			news = append(news, j)
			j++
		}
	}
	was.mu.Lock()
	fields, places := maps.Clone(was.fields), was.places
	was.mu.Unlock()
	if len(news) == 0 && len(rows) == len(before) {
		out.fields, out.places = fields, places
		return out
	}
	for field, old := range fields {
		values := len(old.dict.all())
		if old.dict != k.keys.dict && values > 2*len(rows)+1024 {
			continue // most of its values are gone, so it begins again when asked for
		}
		col := &column{make([]uint32, len(rows)), old.dict}
		for _, s := range same {
			copy(col.codes[s.to:s.to+s.n], old.codes[s.from:])
		}
		col.dict.mu.Lock()
		for _, row := range news {
			col.codes[row] = col.dict.add(k.value(rows[row], field))
		}
		col.dict.mu.Unlock()
		out.fields[field] = col
	}
	if len(rows) == len(before) && !slices.ContainsFunc(news, func(row int) bool { return k.id(rows[row]) != k.id(before[row]) }) {
		out.places = places // the same IDs in the same rows
	}
	return out
}

// Len is the number of rows.
func (c *Columns) Len() int { return c.n }

// Size is about how many bytes the Columns take in memory now, without the Keys. It grows
// when another field is asked for.
func (c *Columns) Size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	size := 4 * len(c.places)
	for _, col := range c.fields {
		size += 4 * len(col.codes)
		if col.dict != c.keys.dict {
			size += col.dict.size()
		}
	}
	return size
}

// Size is about how many bytes the Keys take in memory.
func (k *Keys) Size() int { return k.dict.size() }

func (d *dictionary) size() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	// A value, its number, and the room that a map leaves.
	return d.bytes + len(d.values)*int(3*unsafe.Sizeof(any(nil))+8)
}

func (c *Columns) column(field string) *column {
	c.mu.Lock()
	defer c.mu.Unlock()
	if col := c.fields[field]; col != nil {
		return col
	}
	dict := c.keys.dict
	if !slices.Contains(c.refs, field) {
		dict = newDictionary()
	}
	col := &column{make([]uint32, c.n), dict}
	dict.mu.Lock()
	defer dict.mu.Unlock()
	for row := range col.codes {
		col.codes[row] = dict.add(c.value(row, field))
	}
	c.fields[field] = col
	return col
}

// placesOfIDs tells in which row the record of each key is, or -1. A key beyond the end
// is in none.
func (c *Columns) placesOfIDs() []int32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.places != nil {
		return c.places
	}
	codes, most := make([]uint32, c.n), uint32(0)
	c.keys.dict.mu.Lock()
	for row := range codes {
		codes[row] = c.keys.dict.add(c.id(row))
		most = max(most, codes[row])
	}
	c.keys.dict.mu.Unlock()
	c.places = make([]int32, most+1)
	for i := range c.places {
		c.places[i] = -1
	}
	for row, code := range codes {
		c.places[code] = int32(row)
	}
	return c.places
}

// Rows says of each row whether it is chosen. nil stands for all rows.
type Rows []bool

// And gives the rows that are in both.
func (r Rows) And(other Rows) Rows {
	if r == nil {
		return other
	}
	if other == nil {
		return r
	}
	out := make(Rows, len(r))
	for i := range r {
		out[i] = r[i] && other[i]
	}
	return out
}

// Or gives the rows that are in one of them.
func (r Rows) Or(other Rows) Rows {
	if r == nil || other == nil {
		return nil
	}
	out := make(Rows, len(r))
	for i := range r {
		out[i] = r[i] || other[i]
	}
	return out
}

// Where chooses the rows whose value of a field is good. It asks once for each value that
// the rows have, and with nil for those that have none.
func (c *Columns) Where(field string, good func(value any) bool) Rows {
	col := c.column(field)
	values := col.dict.all()
	known := make([]int8, len(values)) // 1 is good, -1 is not
	out := make(Rows, c.n)
	for row, code := range col.codes {
		if known[code] == 0 {
			known[code] = -1
			if good(values[code]) {
				known[code] = 1
			}
		}
		out[row] = known[code] > 0
	}
	return out
}

// Places tells for each row in which row of other Columns its record is, or -1.
type Places []int32

// Join finds for each row the record of other Columns whose ID the field has. The field
// is one of the refs, and both were made with the same Keys; otherwise it panics.
func (c *Columns) Join(field string, to *Columns) Places {
	if c.keys != to.keys || !slices.Contains(c.refs, field) {
		panic("rainstorm: Join by " + field + " needs it in the refs, and the same Keys")
	}
	codes, places := c.column(field).codes, to.placesOfIDs()
	out := make(Places, len(codes))
	for row, code := range codes {
		out[row] = -1
		if code > 0 && int(code) < len(places) {
			out[row] = places[code]
		}
	}
	return out
}

// Then goes on from the rows that were found to what is found from there.
func (p Places) Then(next Places) Places {
	out := make(Places, len(p))
	for row, at := range p {
		out[row] = -1
		if at >= 0 {
			out[row] = next[at]
		}
	}
	return out
}

// In chooses the rows that lead to a row of those.
func (p Places) In(those Rows) Rows {
	out := make(Rows, len(p))
	for row, at := range p {
		out[row] = at >= 0 && (those == nil || those[at])
	}
	return out
}

// Only takes away what leads to another row than those.
func (p Places) Only(those Rows) Places {
	if those == nil {
		return p
	}
	out := slices.Clone(p)
	for row, at := range p {
		if at >= 0 && !those[at] {
			out[row] = -1
		}
	}
	return out
}

// Counts are how many rows have each value.
type Counts struct {
	dict *dictionary
	n    []int
}

// Count counts the chosen rows by the value of a field.
func (c *Columns) Count(field string, of Rows) Counts {
	col := c.column(field)
	most := uint32(0)
	for _, code := range col.codes {
		most = max(most, code)
	}
	out := Counts{col.dict, make([]int, most+1)}
	for row, code := range col.codes {
		if of == nil || of[row] {
			out.n[code]++
		}
	}
	return out
}

// Of is how many rows have the value; nil is for those that have none.
func (c Counts) Of(value any) int {
	code := c.dict.code(value)
	if value != nil && code == 0 || int(code) >= len(c.n) {
		return 0
	}
	return c.n[code]
}

// All calls fn with each value that some chosen row has, in no order that means
// something, and with nil for the rows that have none.
func (c Counts) All(fn func(value any, n int) bool) {
	values := c.dict.all()
	for code, n := range c.n {
		if n > 0 && !fn(values[code], n) {
			return
		}
	}
}

// By is a field to order by.
type By struct {
	Field string
	Desc  bool

	// Of and Through order by a field of joined records: of Of, in the row that Through
	// has for each row. A row that leads nowhere has no value.
	Of      *Columns
	Through Places

	// Compare tells the order of two values, of which each may be nil.
	Compare func(a, b any) int
}

// First gives the first n of the chosen rows in an order, or all with n below 0. Rows that
// are equal in the order stay in the order of the list.
func (c *Columns) First(n int, of Rows, by ...By) []int {
	type key struct {
		By
		codes  []uint32
		values []any
	}
	keys := make([]key, len(by))
	for i, b := range by {
		from := c
		if b.Of != nil {
			from = b.Of
		}
		col := from.column(b.Field)
		keys[i] = key{b, col.codes, col.dict.all()}
	}
	f := &firstRows{compare: func(a, b int) int {
		for i := range keys {
			k := &keys[i]
			var x, y uint32
			if k.Of == nil {
				x, y = k.codes[a], k.codes[b]
			} else {
				if at := k.Through[a]; at >= 0 {
					x = k.codes[at]
				}
				if at := k.Through[b]; at >= 0 {
					y = k.codes[at]
				}
			}
			if x == y {
				continue
			}
			if order := k.Compare(k.values[x], k.values[y]); order != 0 {
				if k.Desc {
					return -order
				}
				return order
			}
		}
		return a - b
	}}
	for row := range c.n {
		switch {
		case of != nil && !of[row]:
		case n < 0:
			f.rows = append(f.rows, row)
		case len(f.rows) < n:
			heap.Push(f, row)
		case n > 0 && f.compare(row, f.rows[0]) < 0:
			f.rows[0] = row
			heap.Fix(f, 0)
		}
	}
	if len(by) > 0 || n >= 0 {
		slices.SortFunc(f.rows, f.compare)
	}
	return f.rows
}

// firstRows is a heap with the last of the first rows on top.
type firstRows struct {
	rows    []int
	compare func(a, b int) int
}

func (f *firstRows) Len() int           { return len(f.rows) }
func (f *firstRows) Less(i, j int) bool { return f.compare(f.rows[i], f.rows[j]) > 0 }
func (f *firstRows) Swap(i, j int)      { f.rows[i], f.rows[j] = f.rows[j], f.rows[i] }
func (f *firstRows) Push(x any)         { f.rows = append(f.rows, x.(int)) }
func (f *firstRows) Pop() any {
	last := f.rows[len(f.rows)-1]
	f.rows = f.rows[:len(f.rows)-1]
	return last
}
