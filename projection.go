package rainstorm

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/AndersonBargas/rainstorm/v6/codec"
	bolt "go.etcd.io/bbolt"
)

// PROTOTYPE. The names and the signatures here are a proposal, not yet a public API.

// A Projection is data that is worked out from records, like a cell of a spreadsheet
// with a formula. When a record changes, the change bubbles up: only what was made from
// that record is worked out again, and then what was made from that. A bubble stops
// where the result is the same as before.
//
// Nothing is written to the file. A bubble rises when somebody reads, from what the
// transaction of the reader sees, so a projection is never behind, and a save costs the
// same with any number of projections.
type Projection struct {
	from Source
	with []Source
	make func(c *Cell, record any) error

	mu sync.Mutex
	at map[projectionPlace]*projected
}

// Source is what a projection is made from: records, or another projection.
type Source interface {
	// read gives the entries in the order of their IDs. Two reads with the same
	// version have the same entries. An entry that did not change keeps its address.
	read(ctx context.Context, r *projectionRead) (version any, entries func() ([]*KeptRecord, error), err error)
}

// Project declares a projection with one cell for each entry of from. make works the
// cell out, and can look at entries of with. It must depend on nothing else, and may be
// called at any time, any number of times.
func Project(from Source, with []Source, make func(c *Cell, entry any) error) *Projection {
	return &Projection{from: from, with: with, make: make, at: map[projectionPlace]*projected{}}
}

// Total is what the cells added to one group.
type Total struct {
	Count int64
	Sums  []int64
}

// Cell is the work on one entry.
type Cell struct {
	p      *Projection
	tables [][]*KeptRecord
	today  string
	out    *cell
}

// Get gives an entry of one of the sources, or nil. The cell is worked out again when
// that entry changes, appears or goes away.
func (c *Cell) Get(from Source, id string) any {
	n := slices.Index(c.p.with, from)
	if n < 0 {
		panic("rainstorm: the source is not one of the projection")
	}
	d := dependency{n + 1, id}
	if !slices.Contains(c.out.needs, d) {
		c.out.needs = append(c.out.needs, d)
	}
	if e := entryOf(c.tables[n+1], id); e != nil {
		return e.Value
	}
	return nil
}

// Reached reports whether a day, such as 2027-01-31, is today or before. The cell is
// worked out again on the day when the answer changes, without a write.
func (c *Cell) Reached(day string) bool {
	if day <= c.today {
		c.out.since = max(c.out.since, day)
		return true
	}
	if c.out.until == "" || day < c.out.until {
		c.out.until = day
	}
	return false
}

// Row sets the row of the cell. Without it the cell has none.
func (c *Cell) Row(value any) { c.out.row = &KeptRecord{ID: c.out.id, Value: value} }

// Add counts the cell in a group, and adds the amounts to its sums.
func (c *Cell) Add(group string, amounts ...int64) {
	c.out.adds = append(c.out.adds, addition{group, amounts})
}

type cell struct {
	id           string
	row          *KeptRecord
	adds         []addition
	needs        []dependency
	since, until string // the days for which it is right
}

type addition struct {
	group   string
	amounts []int64
}

type dependency struct {
	source int // 0 is from, and the others are with
	id     string
}

type projectionPlace struct {
	db    *DB
	path  string
	codec codec.MarshalUnmarshaler
}

// projectionRead is one reader, in one transaction.
type projectionRead struct {
	node  *node
	today string
}

// projectionAt is a projection as one transaction sees it. It never changes.
type projectionAt struct {
	tx       int
	today    string
	versions []any
	tables   [][]*KeptRecord
	cells    []*cell
	rows     []*KeptRecord
	totals   []*KeptRecord

	// Every cell is right from since until the day before until. Only on another day
	// does somebody have to look for the ones that are not.
	since, until string
}

type projected struct {
	mu   sync.Mutex // who works, and guards users
	last atomic.Pointer[projectionAt]

	// users has the cells that need an entry, for each cell of last. It may have
	// others too: they are worked out for nothing, and come out the same.
	users map[dependency][]string
	extra int // about how many others

	worked atomic.Int64 // cells worked out, for the tests
}

// Rows gives the rows, in the order of the IDs of the entries that they are made from.
// today is the day of the reader. Nobody may change what it returns.
func (p *Projection) Rows(ctx context.Context, n Node, today string) ([]*KeptRecord, error) {
	return p.list(ctx, n, today, func(s *projectionAt) []*KeptRecord { return s.rows })
}

// Totals gives a Total for each group, in the order of their names.
func (p *Projection) Totals(ctx context.Context, n Node, today string) ([]*KeptRecord, error) {
	return p.list(ctx, n, today, func(s *projectionAt) []*KeptRecord { return s.totals })
}

func (p *Projection) list(ctx context.Context, n Node, today string, of func(*projectionAt) []*KeptRecord) ([]*KeptRecord, error) {
	on, ok := n.(*node)
	if db, isDB := n.(*DB); isDB {
		on, ok = db.Node.(*node)
	}
	if !ok {
		return nil, wrapError("projection", ErrBadType)
	}
	var out []*KeptRecord
	err := on.readTx(ctx, func(tx *bolt.Tx) error {
		s, err := p.see(ctx, &projectionRead{on.withTransaction(tx), today})
		if err == nil {
			out = of(s)
		}
		return err
	})
	return out, wrapError("projection", err)
}

type projectionRows struct{ p *Projection }
type projectionTotals struct{ p *Projection }

// RowsOf makes the rows of a projection a source of another one.
func RowsOf(p *Projection) Source { return projectionRows{p} }

// TotalsOf makes the totals of a projection a source of another one.
func TotalsOf(p *Projection) Source { return projectionTotals{p} }

func (s projectionRows) read(ctx context.Context, r *projectionRead) (any, func() ([]*KeptRecord, error), error) {
	at, err := s.p.see(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	return versionOf(at.rows), func() ([]*KeptRecord, error) { return at.rows, nil }, nil
}

func (s projectionTotals) read(ctx context.Context, r *projectionRead) (any, func() ([]*KeptRecord, error), error) {
	at, err := s.p.see(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	return versionOf(at.totals), func() ([]*KeptRecord, error) { return at.totals, nil }, nil
}

// versionOf is the address of a list: a list that did not change is the same one.
func versionOf(list []*KeptRecord) any {
	if len(list) == 0 {
		return (**KeptRecord)(nil)
	}
	return &list[0]
}

type recordsSource struct {
	path []string
	data any
	as   string
	make func(id string, decode func(to any) error) (any, error)
}

// RecordsOf makes the records of a bucket a source. The arguments are those of Kept,
// and path leads to the bucket as in From.
func RecordsOf(path []string, data any, as string, make func(id string, decode func(to any) error) (any, error)) Source {
	return &recordsSource{path, data, as, make}
}

func (s *recordsSource) read(ctx context.Context, r *projectionRead) (any, func() ([]*KeptRecord, error), error) {
	n := r.node.From(s.path...)
	revision, err := n.Revision(ctx, s.data)
	return revision, func() ([]*KeptRecord, error) { return n.Kept(ctx, s.data, s.as, s.make) }, err
}

// see gives the projection as the transaction sees it.
func (p *Projection) see(ctx context.Context, r *projectionRead) (*projectionAt, error) {
	place := projectionPlace{r.node.s, r.node.place(""), r.node.codec}
	p.mu.Lock()
	in := p.at[place]
	if in == nil {
		in = &projected{}
		p.at[place] = in
	}
	p.mu.Unlock()

	now := &projectionAt{tx: r.node.tx.ID(), today: r.today}
	shared := !r.node.tx.Writable()
	if last := in.last.Load(); shared && last != nil && last.tx == now.tx && last.today == now.today {
		return last, nil
	}
	var read []func() ([]*KeptRecord, error)
	for _, s := range append([]Source{p.from}, p.with...) {
		version, entries, err := s.read(ctx, r)
		if err != nil {
			return nil, err
		}
		now.versions, read = append(now.versions, version), append(read, entries)
	}
	if last := in.last.Load(); last != nil && last.today == now.today && slices.Equal(last.versions, now.versions) {
		return last, nil
	}

	in.mu.Lock()
	defer in.mu.Unlock()
	last := in.last.Load()
	if last != nil && last.today == now.today && slices.Equal(last.versions, now.versions) {
		return last, nil
	}
	for i := range read {
		if last != nil && last.versions[i] == now.versions[i] {
			now.tables = append(now.tables, last.tables[i])
			continue
		}
		entries, err := read[i]()
		if err != nil {
			return nil, err
		}
		now.tables = append(now.tables, entries)
	}
	publish := shared && (last == nil || last.tx <= now.tx)
	if err := p.bubble(ctx, in, last, now, publish); err != nil {
		return nil, err
	}
	if publish {
		in.last.Store(now)
	}
	return now, nil
}

// bubble works out now from last, and only the cells that something happened to.
func (p *Projection) bubble(ctx context.Context, in *projected, last, now *projectionAt, publish bool) error {
	first := last == nil
	if first {
		last = &projectionAt{tables: make([][]*KeptRecord, len(now.tables))}
	}

	var ids []string
	look := false
	different(last.tables[0], now.tables[0], func(id string) { ids = append(ids, id) })
	if !first {
		own := len(ids)
		for i := 1; i < len(now.tables); i++ {
			different(last.tables[i], now.tables[i], func(id string) { ids = append(ids, in.users[dependency{i, id}]...) })
		}
		if now.today < last.since || last.until != "" && now.today >= last.until {
			look = true
			for _, c := range last.cells {
				if now.today < c.since || c.until != "" && now.today >= c.until {
					ids = append(ids, c.id)
				}
			}
		}
		if len(ids) > own {
			slices.Sort(ids)
			ids = slices.Compact(ids)
		}
	}

	now.cells, now.rows, now.totals = last.cells, last.rows, last.totals
	var cells []*cell
	var rows []string
	newRows := map[string]*KeptRecord{}
	totals := map[string]*Total{}
	changed := make([]string, 0, len(ids))
	users := in.users
	if first {
		users, in.extra = map[dependency][]string{}, 0
	}
	from := now.tables[0]
	old := last.cells
	for i, id := range ids {
		if i%256 == 0 {
			if err := checkContext(ctx); err != nil {
				return err
			}
		}
		at, had := slices.BinarySearchFunc(old, id, func(c *cell, id string) int { return strings.Compare(c.id, id) })
		var before, after *cell
		if old = old[at:]; had {
			before = old[0]
		}
		at, has := slices.BinarySearchFunc(from, id, func(r *KeptRecord, id string) int { return strings.Compare(r.ID, id) })
		if from = from[at:]; has {
			c := Cell{p: p, tables: now.tables, today: now.today, out: &cell{id: id}}
			in.worked.Add(1)
			if err := p.make(&c, from[0].Value); err != nil {
				return err
			}
			after = c.out
		}
		if before == nil && after == nil {
			continue
		}
		changed, cells = append(changed, id), append(cells, after)

		// The same result keeps its address, and the bubble stops here.
		if before != nil && after != nil && before.row != nil && after.row != nil && reflect.DeepEqual(before.row.Value, after.row.Value) {
			after.row = before.row
		}
		var was, is *KeptRecord
		if before != nil {
			was = before.row
		}
		if after != nil {
			is = after.row
		}
		if was != is {
			rows, newRows[id] = append(rows, id), is
		}
		if before == nil || after == nil || !reflect.DeepEqual(before.adds, after.adds) {
			if before != nil {
				addTo(totals, before.adds, -1)
			}
			if after != nil {
				addTo(totals, after.adds, 1)
			}
		}
		if publish {
			var had, has []dependency
			if before != nil {
				had = before.needs
			}
			if after != nil {
				has = after.needs
			}
			for _, d := range has {
				if !slices.Contains(had, d) {
					users[d] = append(users[d], id)
				}
			}
			for _, d := range had {
				if !slices.Contains(has, d) {
					in.extra++
				}
			}
		}
	}
	now.cells = replaced(last.cells, changed, func(c *cell) string { return c.id }, func(i int) *cell { return cells[i] })
	if look {
		for _, c := range now.cells {
			now.narrow(c)
		}
	} else {
		now.narrow(&cell{since: last.since, until: last.until})
		for _, c := range cells {
			if c != nil {
				now.narrow(c)
			}
		}
	}
	if publish {
		if in.extra > 1000+len(now.cells) {
			users, in.extra = map[dependency][]string{}, 0
			for _, c := range now.cells {
				for _, d := range c.needs {
					users[d] = append(users[d], c.id)
				}
			}
		}
		in.users = users
	}
	idOf := func(r *KeptRecord) string { return r.ID }
	if len(rows) > 0 {
		now.rows = replaced(last.rows, rows, idOf, func(i int) *KeptRecord { return newRows[rows[i]] })
	}
	now.totals = totalsAfter(last.totals, totals)
	return nil
}

func (p *projectionAt) narrow(c *cell) {
	p.since = max(p.since, c.since)
	if c.until != "" && (p.until == "" || c.until < p.until) {
		p.until = c.until
	}
}

func addTo(totals map[string]*Total, adds []addition, sign int64) {
	for _, a := range adds {
		t := totals[a.group]
		if t == nil {
			t = &Total{}
			totals[a.group] = t
		}
		t.add(sign, a.amounts, sign)
	}
}

func (t *Total) add(count int64, amounts []int64, sign int64) {
	t.Count += count
	for len(t.Sums) < len(amounts) {
		t.Sums = append(t.Sums, 0)
	}
	for i, n := range amounts {
		t.Sums[i] += sign * n
	}
}

// totalsAfter adds the changes to the totals, and keeps the address of each that comes
// out the same.
func totalsAfter(last []*KeptRecord, changes map[string]*Total) []*KeptRecord {
	var groups []string
	now := map[string]*KeptRecord{}
	for group, change := range changes {
		if change.Count == 0 && !slices.ContainsFunc(change.Sums, func(n int64) bool { return n != 0 }) {
			continue
		}
		sum := Total{}
		if before := entryOf(last, group); before != nil {
			b := before.Value.(Total)
			sum.add(b.Count, b.Sums, 1)
		}
		sum.add(change.Count, change.Sums, 1)
		groups = append(groups, group)
		if sum.Count != 0 {
			now[group] = &KeptRecord{ID: group, Value: sum}
		}
	}
	if len(groups) == 0 {
		return last
	}
	slices.Sort(groups)
	return replaced(last, groups, func(r *KeptRecord) string { return r.ID }, func(i int) *KeptRecord { return now[groups[i]] })
}

// replaced is list with other elements for some IDs, in order. One that is nil goes away.
func replaced[T any](list []*T, ids []string, idOf func(*T) string, with func(i int) *T) []*T {
	out := slices.Grow([]*T(nil), len(list)+len(ids))
	for i, id := range ids {
		at, had := slices.BinarySearchFunc(list, id, func(e *T, id string) int { return strings.Compare(idOf(e), id) })
		out, list = append(out, list[:at]...), list[at:]
		if had {
			list = list[1:]
		}
		if e := with(i); e != nil {
			out = append(out, e)
		}
	}
	return append(out, list...)
}

// different calls found, in order, for the ID of each entry that is not the same in both.
func different(a, b []*KeptRecord, found func(id string)) {
	if versionOf(a) == versionOf(b) && len(a) == len(b) {
		return
	}
	for len(a) > 0 && len(b) > 0 {
		if a[0] == b[0] {
			a, b = a[1:], b[1:]
			continue
		}
		switch c := strings.Compare(a[0].ID, b[0].ID); {
		case c < 0:
			found(a[0].ID)
			a = a[1:]
		case c > 0:
			found(b[0].ID)
			b = b[1:]
		default:
			found(a[0].ID)
			a, b = a[1:], b[1:]
		}
	}
	for _, e := range append(slices.Clip(a), b...) {
		found(e.ID)
	}
}

func entryOf(list []*KeptRecord, id string) *KeptRecord {
	if at, ok := slices.BinarySearchFunc(list, id, func(r *KeptRecord, id string) int { return strings.Compare(r.ID, id) }); ok {
		return list[at]
	}
	return nil
}
