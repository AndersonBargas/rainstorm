package rainstorm

import (
	"container/list"
	"context"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/AndersonBargas/rainstorm/v6/codec"
	bolt "go.etcd.io/bbolt"
)

// Keeper keeps the records of a bucket in memory.
type Keeper interface {
	// Kept returns all records of a bucket, in the order of their IDs, as the
	// transaction sees them. They stay in memory in the form that make gives them, and
	// make is called again only for a record that changed. So to read a large bucket
	// after a few changes costs little more than to read what changed.
	//
	// data names the bucket as in Revision. as names the form: another make, or another
	// type to decode to, needs another name.
	//
	// make gets the ID of a record as it is stored, and a function that decodes the
	// record. It must not use the database. Everybody who asks gets the same records
	// and the same slice, at the same time, so nobody may change them.
	//
	// Who reads in an older transaction still gets what that transaction sees, and a
	// transaction that wrote gets its own changes. Writes through NativeDB are not
	// noticed, as in Revision, but the ones of a node of Attach are. Only one DB may
	// write to the file, also through UseDB.
	Kept(ctx context.Context, data any, as string, make func(id string, decode func(to any) error) (any, error)) ([]*KeptRecord, error)
}

// KeptRecord is a record that stays in memory. The same record has the same address for
// as long as it does not change and is kept.
type KeptRecord struct {
	ID    string // the key of the record in the file
	Value any    // what make returned
	size  int
}

// defaultKeepMemory is the limit without KeepMemory.
const defaultKeepMemory = 256 << 20

// KeepMemory limits how many bytes the records of Kept take in memory, about: each is
// counted as twice its size in the file. The ones that were not asked for lately go
// first. What is larger than the limit is read each time. The default is 256 MiB, and
// with 0 nothing is kept.
func KeepMemory(bytes int) OpenOption {
	return func(opts *Options) error {
		opts.keepMemory = bytes
		return nil
	}
}

// KeptMemory is about how many bytes the records of Kept take now, and the limit of
// KeepMemory. Who loads much at once can see whether the next would push out the first.
func (s *DB) KeptMemory() (used, limit int) {
	s.kept.mu.Lock()
	defer s.kept.mu.Unlock()
	return s.kept.used, s.kept.limit
}

// keptRecords are the records in memory.
//
// Nothing of a transaction that was not committed gets in: only read transactions add to
// it. The log of a bucket does have changes that are not committed, at revisions that no
// other transaction sees. If they are rolled back, the revisions are used again, and then
// the log has the new changes in their place.
type keptRecords struct {
	mu     sync.Mutex
	limit  int
	used   int
	order  *list.List // of *keptForm, the last used first
	places map[string]*keptPlace
}

// keptPlace is a bucket of which something is kept.
type keptPlace struct {
	forms map[keptName]*keptForm

	// log has the IDs that changed lately: log[i] at revision base+1+i.
	base uint64
	log  []string
}

type keptName struct {
	as    string
	codec codec.MarshalUnmarshaler
}

// keptForm is what one make gave for a bucket.
type keptForm struct {
	place   string
	name    keptName
	reading chan struct{} // has an element while somebody brings it up to date

	// Guarded by keptRecords.mu. The records are never changed, only replaced.
	at      *list.Element // nil when nothing is kept
	records keptAt
}

type keptAt struct {
	revision uint64
	list     []*KeptRecord
	size     int
}

func newKeptRecords(limit int) *keptRecords {
	return &keptRecords{limit: limit, order: list.New(), places: map[string]*keptPlace{}}
}

// note takes note that a write gave a bucket its next revision.
func (k *keptRecords) note(place func() string, revision uint64, id []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.places) == 0 {
		return
	}
	p := k.places[place()]
	if p == nil {
		return
	}
	if before := revision - 1; before < p.base || before > p.base+uint64(len(p.log)) {
		p.base, p.log = before, nil
	}
	p.log = append(p.log[:revision-1-p.base], string(id))
	// To follow very many changes, reading everything again is as good.
	keep := changesKept
	for _, f := range p.forms {
		keep = max(keep, len(f.records.list)/4)
	}
	if len(p.log) > 2*keep {
		drop := len(p.log) - keep
		p.base, p.log = p.base+uint64(drop), slices.Clone(p.log[drop:])
	}
}

// dropped takes note that a bucket, and the ones in it, go on from a revision with
// nothing of what they had.
func (k *keptRecords) dropped(place string, revision uint64) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for at, p := range k.places {
		if at == place || strings.HasPrefix(at, place+"\x00") {
			p.base, p.log = revision, nil
		}
	}
}

// form finds what is kept, or makes the place for it.
func (k *keptRecords) form(place string, name keptName) *keptForm {
	k.mu.Lock()
	defer k.mu.Unlock()
	p := k.places[place]
	if p == nil {
		p = &keptPlace{forms: map[keptName]*keptForm{}}
		k.places[place] = p
	}
	f := p.forms[name]
	if f == nil {
		f = &keptForm{place: place, name: name, reading: make(chan struct{}, 1)}
		p.forms[name] = f
	}
	return f
}

// look gives what is kept and the IDs of the records that are not the same at a
// revision, in order. ok is false when that is not known.
func (k *keptRecords) look(f *keptForm, revision uint64) (kept keptAt, differ []string, ok bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if f.at == nil {
		return keptAt{}, nil, false
	}
	k.order.MoveToFront(f.at)
	kept = f.records
	if kept.revision == revision {
		return kept, nil, true
	}
	p := k.places[f.place]
	from, to := min(kept.revision, revision), max(kept.revision, revision)
	if from < p.base || to > p.base+uint64(len(p.log)) {
		return keptAt{}, nil, false
	}
	differ = slices.Clone(p.log[from-p.base : to-p.base])
	slices.Sort(differ)
	return kept, slices.Compact(differ), true
}

// keep puts records in the place of older ones, and lets go of what is over the limit.
func (k *keptRecords) keep(f *keptForm, records keptAt) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if f.at != nil && f.records.revision > records.revision {
		return
	}
	if records.size > k.limit {
		k.forget(f)
		return
	}
	if p := k.places[f.place]; p == nil || p.forms[f.name] != f {
		return // it was let go meanwhile, and the next one who asks begins again
	}
	if f.at == nil {
		f.at = k.order.PushFront(f)
	}
	k.used += records.size - f.records.size
	f.records = records
	for k.used > k.limit {
		k.forget(k.order.Back().Value.(*keptForm))
	}
}

func (k *keptRecords) forget(f *keptForm) {
	if f.at != nil {
		k.order.Remove(f.at)
		k.used -= f.records.size
		f.at, f.records = nil, keptAt{}
	}
	p := k.places[f.place]
	if p == nil || p.forms[f.name] != f {
		return
	}
	delete(p.forms, f.name)
	if len(p.forms) == 0 {
		delete(k.places, f.place) // and nobody needs its log
	}
}

// Kept returns the records of a bucket, of which it reads only what changed.
func (n *node) Kept(ctx context.Context, data any, as string, make func(id string, decode func(to any) error) (any, error)) ([]*KeptRecord, error) {
	if err := checkContext(ctx); err != nil {
		return nil, wrapError("kept", err)
	}
	if make == nil {
		return nil, wrapError("kept", ErrNilParam)
	}
	name, err := nameOfBucket(data)
	if err != nil {
		return nil, wrapError("kept", err)
	}
	place := n.place(name)
	if place == "" {
		return nil, wrapError("kept", ErrNoName)
	}
	var out []*KeptRecord
	err = n.readTx(ctx, func(tx *bolt.Tx) error {
		n.s.ready.read(tx, place)
		bucket := n.getBucket(tx, name)
		if bucket == nil {
			return nil
		}
		r := keptReader{n.codec, bucket, make}
		records, err := r.records(ctx, n.s.kept, place, as)
		out = records.list
		return err
	})
	if err != nil {
		return nil, wrapError("kept", err)
	}
	return out, nil
}

// keptReader reads the records that one transaction sees.
type keptReader struct {
	codec  codec.MarshalUnmarshaler
	bucket *bolt.Bucket
	make   func(id string, decode func(to any) error) (any, error)
}

func (r keptReader) records(ctx context.Context, k *keptRecords, place, as string) (keptAt, error) {
	if k.limit <= 0 || !reflect.ValueOf(r.codec).Comparable() {
		return r.all(ctx)
	}
	f, revision := k.form(place, keptName{as, r.codec}), r.bucket.Sequence()
	kept, differ, ok := k.look(f, revision)
	if ok && len(differ) == 0 {
		return kept, nil
	}
	if r.bucket.Writable() || ok && revision < kept.revision {
		// What this transaction sees is of no use to others.
		if ok {
			return r.changed(ctx, kept, differ)
		}
		return r.all(ctx)
	}

	// One reads, and who wants the same meanwhile waits for it.
	select {
	case f.reading <- struct{}{}:
		defer func() { <-f.reading }()
	case <-ctx.Done():
		return keptAt{}, ctx.Err()
	}
	kept, differ, ok = k.look(f, revision)
	if ok && len(differ) == 0 {
		return kept, nil
	}
	var now keptAt
	var err error
	if ok {
		now, err = r.changed(ctx, kept, differ)
	} else {
		now, err = r.all(ctx)
	}
	if err == nil {
		k.keep(f, now)
	}
	return now, err
}

// sizeOfKept is about what a record takes in memory.
func sizeOfKept(raw []byte) int { return 100 + 2*len(raw) }

func (r keptReader) one(id, raw []byte) (*KeptRecord, error) {
	out := &KeptRecord{ID: string(id), size: sizeOfKept(raw)}
	var err error
	out.Value, err = r.make(out.ID, func(to any) error { return r.codec.Unmarshal(raw, to) })
	return out, err
}

// all reads every record.
func (r keptReader) all(ctx context.Context) (keptAt, error) {
	out := keptAt{revision: r.bucket.Sequence()}
	err := r.bucket.ForEach(func(id, raw []byte) error {
		if raw == nil {
			return nil // an index, or another bucket
		}
		if len(out.list)%256 == 0 {
			if err := checkContext(ctx); err != nil {
				return err
			}
		}
		record, err := r.one(id, raw)
		out.list, out.size = append(out.list, record), out.size+record.size
		return err
	})
	if err != nil {
		return keptAt{}, err
	}
	return out, nil
}

// changed reads only the records that are not the same as in kept.
func (r keptReader) changed(ctx context.Context, kept keptAt, ids []string) (keptAt, error) {
	out := keptAt{revision: r.bucket.Sequence(), size: kept.size}
	out.list = slices.Grow(out.list, len(kept.list)+len(ids))
	rest := kept.list
	for i, id := range ids {
		if i%256 == 0 {
			if err := checkContext(ctx); err != nil {
				return keptAt{}, err
			}
		}
		at, had := slices.BinarySearchFunc(rest, id, func(r *KeptRecord, id string) int { return strings.Compare(r.ID, id) })
		out.list, rest = append(out.list, rest[:at]...), rest[at:]
		if had {
			out.size, rest = out.size-rest[0].size, rest[1:]
		}
		if raw := r.bucket.Get([]byte(id)); raw != nil {
			record, err := r.one([]byte(id), raw)
			if err != nil {
				return keptAt{}, err
			}
			out.list, out.size = append(out.list, record), out.size+record.size
		}
	}
	out.list = append(out.list, rest...)
	return out, nil
}
