package rainstorm

import (
	"maps"
	"slices"
	"strings"
	"sync"
)

// PROTOTYPE. Nothing here is part of the public API yet.
//
// Columns are the records of a list, turned on their side: all values of one field
// beside each other, each as a small number. To count, to filter and to join reads only
// the fields that it needs, and compares numbers.
//
// They are worked out from records that stay in memory, such as the ones of Kept, and
// follow them: a record that has the same address did not change.

// Dictionary gives each value a number. Number 0 is no value. Columns that share a
// Dictionary can be compared, which is how records are joined.
type Dictionary struct {
	mu     sync.RWMutex
	codes  map[any]uint32
	values []any
}

// NewDictionary makes an empty one.
func NewDictionary() *Dictionary {
	return &Dictionary{codes: map[any]uint32{}, values: []any{nil}}
}

// Code finds the number of a value. ok is false when no column has it.
func (d *Dictionary) Code(v any) (code uint32, ok bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	code, ok = d.codes[v]
	return code, ok
}

// Values are all values by their number. They only grow, so nobody may change them.
func (d *Dictionary) Values() []any {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.values[:len(d.values):len(d.values)]
}

func (d *Dictionary) add(v any) uint32 {
	if v == nil || v == "" {
		return 0
	}
	if code, ok := d.codes[v]; ok {
		return code
	}
	code := uint32(len(d.values))
	d.codes[v] = code
	d.values = append(d.values, v)
	return code
}

// ColumnRows is a list of records in the order of their IDs.
type ColumnRows[R comparable] struct {
	Rows  []R // a record that did not change is equal
	ID    func(R) string
	Value func(r R, field string) any // a text, a number or a boolean; nil is no value
}

// Columnar keeps the columns of a list that changes.
type Columnar[R comparable] struct {
	mu     sync.Mutex
	shared map[string]*Dictionary
	last   *Columns[R]
}

// NewColumnar makes one. shared names the fields whose Dictionary is given.
func NewColumnar[R comparable](shared map[string]*Dictionary) *Columnar[R] {
	return &Columnar[R]{shared: shared}
}

// Columns are the columns of a list at one moment. They never change, except that a
// column is made when somebody asks for it first.
type Columns[R comparable] struct {
	of   ColumnRows[R]
	from *Columnar[R]

	mu     sync.Mutex
	fields map[string]*Column
	places map[string][]int32
}

// Column is one field of all records.
type Column struct {
	Codes []uint32
	Dict  *Dictionary
}

// Follow gives the columns of a list. Of the columns of the last list, only what is
// about records that changed is worked out again.
func (c *Columnar[R]) Follow(rows ColumnRows[R]) *Columns[R] {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := &Columns[R]{of: rows, from: c, fields: map[string]*Column{}, places: map[string][]int32{}}
	was := c.last
	c.last = out
	if was == nil {
		return out
	}
	// spans are where the same records are in both lists, and news are the others.
	type span struct{ from, to, n int }
	var spans []span
	var news []int
	i := 0
	for j := 0; j < len(rows.Rows); {
		if i < len(was.of.Rows) && was.of.Rows[i] == rows.Rows[j] {
			s := span{i, j, 1}
			for s.from+s.n < len(was.of.Rows) && s.to+s.n < len(rows.Rows) && was.of.Rows[s.from+s.n] == rows.Rows[s.to+s.n] {
				s.n++
			}
			spans, i, j = append(spans, s), i+s.n, j+s.n
			continue
		}
		order := -1
		if i < len(was.of.Rows) {
			order = strings.Compare(rows.ID(rows.Rows[j]), rows.ID(was.of.Rows[i]))
		}
		if order > 0 {
			i++ // it is gone
			continue
		}
		if order == 0 {
			i++
		}
		news = append(news, j)
		j++
	}
	if len(news) > len(rows.Rows)/2 {
		return out
	}
	was.mu.Lock()
	before := maps.Clone(was.fields)
	was.mu.Unlock()
	for field, old := range before {
		// A column of very many values that are gone begins again.
		if c.shared[field] == nil && len(old.Dict.Values()) > 2*len(rows.Rows)+1024 {
			continue
		}
		col := &Column{Codes: make([]uint32, len(rows.Rows)), Dict: old.Dict}
		for _, s := range spans {
			copy(col.Codes[s.to:s.to+s.n], old.Codes[s.from:])
		}
		col.Dict.mu.Lock()
		for _, j := range news {
			col.Codes[j] = col.Dict.add(rows.Value(rows.Rows[j], field))
		}
		col.Dict.mu.Unlock()
		out.fields[field] = col
	}
	return out
}

// Rows are the records, which nobody may change.
func (c *Columns[R]) Rows() []R { return c.of.Rows }

// Column gives a field of all records.
func (c *Columns[R]) Column(field string) *Column {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.column(field)
}

func (c *Columns[R]) column(field string) *Column {
	if col := c.fields[field]; col != nil {
		return col
	}
	dict := c.from.shared[field]
	if dict == nil {
		dict = NewDictionary()
	}
	col := &Column{Codes: make([]uint32, len(c.of.Rows)), Dict: dict}
	dict.mu.Lock()
	for i, r := range c.of.Rows {
		col.Codes[i] = dict.add(c.of.Value(r, field))
	}
	dict.mu.Unlock()
	c.fields[field] = col
	return col
}

// Places tells for each number of a field in which row it is, or -1. Of several rows it
// is the last. A number beyond the end is in none. So a row of another list finds its
// own by the number that it has, if both fields share a Dictionary.
func (c *Columns[R]) Places(field string) []int32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.places[field]; p != nil {
		return p
	}
	col := c.column(field)
	most := uint32(0)
	if len(col.Codes) > 0 {
		most = slices.Max(col.Codes)
	}
	p := make([]int32, most+1)
	for i := range p {
		p[i] = -1
	}
	for i, code := range col.Codes {
		if code > 0 {
			p[code] = int32(i)
		}
	}
	c.places[field] = p
	return p
}
