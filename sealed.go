package rainstorm

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/AndersonBargas/rainstorm/v6/codec"
	"github.com/AndersonBargas/rainstorm/v6/index"
	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

// A bbolt index has the values as keys, in order, so whoever has the file can read them.
// A sealed index is for encrypted databases (see EncryptIndexes). In the file it is a
// column: for each record ID, the encrypted value of one field. It is written in the
// transaction that writes the record, so it is never behind. It tells neither the
// values, nor their order, nor which records have the same one.
//
// To search it, the column is kept in memory, in order. It is read once, and then
// follows the commits. A transaction that sees another moment than the memory does,
// because it is older or because it wrote, reads what differs from the column itself.

// EncryptIndexes keeps the indexes encrypted too, with the codec of the database, which
// must be a codec.Sealer such as AES. Without it, the values of the indexed fields can be
// read in the file. The IDs of the records are never encrypted.
//
// The values of the indexed fields stay in memory from the first time that an index is
// used. When a type has records from before the option, or from before one of its
// indexes, its next write makes the encrypted index and removes the readable one. Until
// then a search reads the records. Turning the option off needs a ReIndex of each type.
//
// Only one DB may have the file open for writing with it, also through UseDB.
func EncryptIndexes() OpenOption {
	return func(opts *Options) error {
		opts.encryptIndexes = true
		return nil
	}
}

// sealedPrefix starts as indexPrefix, so that whatever looks for indexes finds both.
// No field has a "#" in its name.
const (
	sealedPrefix     = indexPrefix + "#"
	generationBucket = "__rainstorm_generation"
	// keysKey is in the generation of the columns whose values come from
	// codec.KeyMarshaler. Before it, numbers with decimals, booleans, and other values
	// that the codec encodes were encrypted twice, and no search found them.
	keysKey = "keys"
)

// changesKept is how many changes of a small column are known by ID.
var changesKept = 4096

// index returns the index of a field, or an ordered index. In a transaction that can
// write it makes the index if it is not there, or is not right.
func (n *node) index(ctx context.Context, bucket *bolt.Bucket, bucketName string, cfg *structConfig, fieldName string) (index.Index, error) {
	idx, err := n.openIndex(ctx, bucket, bucketName, cfg, fieldName)
	if o := cfg.Fields[fieldName].ordered; err == nil && o != nil && bucket.Writable() {
		name := indexPrefix + fieldName
		if n.s.encryptIndexes {
			name = sealedPrefix + fieldName
		}
		if !o.current(bucket, name) {
			err = stampOf(bucket, name).SetSequence(o.stamp(bucket))
		}
	}
	return idx, err
}

func (n *node) openIndex(ctx context.Context, bucket *bolt.Bucket, bucketName string, cfg *structConfig, fieldName string) (index.Index, error) {
	kind := cfg.Fields[fieldName].Index
	if kind == tagID {
		return getIndex(bucket, kind, fieldName)
	}
	if kind != tagUniqueIdx && kind != tagIdx {
		return nil, ErrIdxNotFound
	}
	if !n.s.encryptIndexes {
		return n.readableIndex(ctx, bucket, cfg, fieldName)
	}
	sealer, ok := n.codec.(codec.Sealer)
	if !ok {
		return nil, ErrSealerNeeded
	}
	name := []byte(sealedPrefix + fieldName)
	x := &sealedIndex{
		column:  bucket.Bucket(name),
		sealer:  sealer,
		place:   n.columnPlace(bucketName, fieldName),
		columns: n.s.sealed,
		unique:  kind == tagUniqueIdx,
	}
	stale := false
	if o := cfg.Fields[fieldName].ordered; x.column != nil && o != nil {
		stale = !o.current(bucket, string(name))
	} else if x.column != nil {
		stale = n.unsearchable(x.column, cfg.Fields[fieldName].Value.Type())
	}
	if x.column == nil || stale {
		records := hasRecords(bucket)
		if !bucket.Writable() {
			if !records {
				return nil, index.ErrNotFound
			}
			// The records are from before the index. The next write makes it.
			x.column = bucket
			x.whole = func(ctx context.Context) (*sortedEntries, error) {
				return n.s.unsealed.values(bucket.Tx().ID(), n.columnPlace(bucketName, ""), cfg.Type, fieldName, func() (*sortedEntries, error) {
					return n.entries(ctx, bucket, cfg.Type, fieldName)
				})
			}
			return x, nil
		}
		if stale {
			if err := bucket.DeleteBucket(name); err != nil {
				return nil, err
			}
		}
		if err := n.createColumn(bucket, x.place, fieldName); err != nil {
			return nil, err
		}
		x.column = bucket.Bucket(name)
		if err := x.find(); err != nil {
			return nil, err
		}
		if !records {
			return x, nil
		}
		if err := n.eachValue(ctx, bucket, cfg.Type, fieldName, func(e sealedEntry) error {
			return x.Add(ctx, []byte(e.value), []byte(e.id))
		}); err != nil {
			return nil, err
		}
		// What was readable goes. bbolt says so when there is none.
		if err := bucket.DeleteBucket([]byte(indexPrefix + fieldName)); err != nil && !errors.Is(err, berrors.ErrBucketNotFound) {
			return nil, err
		}
		return x, nil
	}
	return x, x.find()
}

// unsearchable reports whether a column is from before keysKey and has values that it
// matters for. It is made again as if it was not there.
func (n *node) unsearchable(column *bolt.Bucket, t reflect.Type) bool {
	if _, ok := n.codec.(codec.KeyMarshaler); !ok || !encodedByCodec(t) {
		return false
	}
	generation := column.Bucket([]byte(generationBucket))
	return generation != nil && generation.Get([]byte(keysKey)) == nil
}

// readableIndex returns the index of a field in a database that does not encrypt them.
// A field can get its index when there are records already. The next write of the type
// makes the index of all of them, and until then each search reads the records.
func (n *node) readableIndex(ctx context.Context, bucket *bolt.Bucket, cfg *structConfig, fieldName string) (index.Index, error) {
	kind := cfg.Fields[fieldName].Index
	if name := []byte(indexPrefix + fieldName); bucket.Bucket(name) != nil {
		if o := cfg.Fields[fieldName].ordered; o == nil || o.current(bucket, string(name)) {
			return existingIndex(ctx, bucket, kind, fieldName)
		}
		if bucket.Writable() {
			if err := bucket.DeleteBucket(name); err != nil {
				return nil, err
			}
		} else if !hasRecords(bucket) {
			return nil, index.ErrNotFound
		}
	}
	if !hasRecords(bucket) {
		return getIndex(bucket, kind, fieldName)
	}
	if !bucket.Writable() {
		return &sealedIndex{column: bucket, unique: kind == tagUniqueIdx, whole: func(ctx context.Context) (*sortedEntries, error) {
			return n.entries(ctx, bucket, cfg.Type, fieldName)
		}}, nil
	}
	idx, err := getIndex(bucket, kind, fieldName)
	if err != nil {
		return nil, err
	}
	if err := n.eachValue(ctx, bucket, cfg.Type, fieldName, func(e sealedEntry) error {
		return idx.Add(ctx, []byte(e.value), []byte(e.id))
	}); err != nil {
		return nil, err
	}
	// An encrypted index from before would not follow what changes from here on.
	if err := bucket.DeleteBucket([]byte(sealedPrefix + fieldName)); err != nil && !errors.Is(err, berrors.ErrBucketNotFound) {
		return nil, err
	}
	return idx, nil
}

// entries reads the value that each record has in a field.
func (n *node) entries(ctx context.Context, bucket *bolt.Bucket, t reflect.Type, fieldName string) (*sortedEntries, error) {
	var entries []sealedEntry
	err := n.eachValue(ctx, bucket, t, fieldName, func(e sealedEntry) error {
		entries = append(entries, e)
		return nil
	})
	own := sorted(entries)
	return &own, err
}

// find finds the column in memory.
func (x *sealedIndex) find() error {
	generation := x.column.Bucket([]byte(generationBucket))
	if generation == nil {
		return errors.New("an encrypted index is damaged: reindex this type")
	}
	x.memory = x.columns.of(x.place, string(generation.Get([]byte("id"))))
	return nil
}

// unsealedValues has what searches read from records without an encrypted index, so
// that a type that nobody writes to is read only once.
type unsealedValues struct {
	mu sync.Mutex
	by map[string]*unsealedPlace // by bucket of records
}

type unsealedPlace struct {
	mu    sync.Mutex
	wrote int // the last write transaction that touched the records
	have  map[unsealedField]unsealedEntries
}

type unsealedField struct {
	t    reflect.Type
	name string
}

type unsealedEntries struct {
	tx      int // the ID of the read transaction
	entries *sortedEntries
}

func (u *unsealedValues) at(place string) *unsealedPlace {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.by == nil {
		u.by = map[string]*unsealedPlace{}
	}
	if u.by[place] == nil {
		u.by[place] = &unsealedPlace{have: map[unsealedField]unsealedEntries{}}
	}
	return u.by[place]
}

// values returns the entries of a field for the read transaction tx. A read
// transaction sees every write transaction up to its own ID, so two of them see the
// same records when the last write came before both.
func (u *unsealedValues) values(tx int, place string, t reflect.Type, name string, read func() (*sortedEntries, error)) (*sortedEntries, error) {
	p, field := u.at(place), unsealedField{t, name}
	p.mu.Lock()
	if tx < p.wrote {
		p.mu.Unlock()
		return read()
	}
	defer p.mu.Unlock() // others that ask meanwhile wait for the same answer
	if have, ok := p.have[field]; ok && have.tx >= p.wrote {
		return have.entries, nil
	}
	entries, err := read()
	if err == nil {
		p.have[field] = unsealedEntries{tx, entries}
	}
	return entries, err
}

// writing takes note that a transaction changes the records of a bucket.
func (n *node) writing(tx *bolt.Tx, bucketName string) {
	if !n.s.encryptIndexes {
		return
	}
	p := n.s.unsealed.at(n.columnPlace(bucketName, ""))
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wrote = tx.ID()
	clear(p.have)
}

// eachValue gives what the records have in a field, except for zero values, which are
// not indexed.
func (n *node) eachValue(ctx context.Context, bucket *bolt.Bucket, t reflect.Type, fieldName string, fn func(sealedEntry) error) error {
	_, own := t.FieldByName(fieldName)
	c := bucket.Cursor()
	for id, raw := c.First(); id != nil; id, raw = c.Next() {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if raw == nil {
			continue
		}
		record := reflect.New(t).Elem()
		if err := n.codec.Unmarshal(raw, record.Addr().Interface()); err != nil {
			return err
		}
		var one *structConfig
		var err error
		if own {
			one, err = extractSingleField(&record, fieldName)
		} else { // in an inline structure
			one, err = extract(&record)
		}
		if err != nil {
			return err
		}
		field := one.Fields[fieldName]
		if field == nil || field.IsZero {
			continue
		}
		value, err := field.bytesOf(n.codec)
		if err != nil {
			return err
		}
		if err := fn(sealedEntry{string(value), string(id)}); err != nil {
			return err
		}
	}
	return nil
}

func hasRecords(bucket *bolt.Bucket) bool {
	c := bucket.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		if v != nil {
			return true
		}
	}
	return false
}

func (n *node) createColumn(bucket *bolt.Bucket, place, fieldName string) error {
	column, err := bucket.CreateBucket([]byte(sealedPrefix + fieldName))
	if err != nil {
		return err
	}
	// A column that is made again starts again at revision 0. Its name in memory must
	// be another, or an old copy would seem up to date.
	generation, err := column.CreateBucket([]byte(generationBucket))
	if err != nil {
		return err
	}
	id := rand.Text()
	if err := generation.Put([]byte("id"), []byte(id)); err != nil {
		return err
	}
	if err := generation.Put([]byte(keysKey), []byte{1}); err != nil {
		return err
	}
	n.s.sealed.born(bucket.Tx(), place, id)
	return nil
}

// createIndexes makes the empty indexes of a type that ReIndex will fill.
func (n *node) createIndexes(bucket *bolt.Bucket, cfg *structConfig) error {
	for name, field := range cfg.Fields {
		if field.Index != tagUniqueIdx && field.Index != tagIdx {
			continue
		}
		var err error
		if n.s.encryptIndexes {
			err = n.createColumn(bucket, n.columnPlace(cfg.Name, name), name)
		} else {
			_, err = getIndex(bucket, field.Index, name)
		}
		if err != nil {
			return err
		}
	}
	return stampOrdered(bucket, cfg.Type)
}

func (n *node) columnPlace(bucketName, fieldName string) string {
	return strings.Join(append(slices.Clone(n.rootBucket), bucketName, fieldName), "\x00")
}

// sealedColumns are the columns in memory, by place and generation.
type sealedColumns struct {
	mu sync.Mutex
	by map[string][]*sealedColumn
}

func newSealedColumns() *sealedColumns {
	return &sealedColumns{by: map[string][]*sealedColumn{}}
}

func (s *sealedColumns) of(place, generation string) *sealedColumn {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.by[place] {
		if c.generation == generation {
			return c
		}
	}
	return s.add(place, generation)
}

func (s *sealedColumns) add(place, generation string) *sealedColumn {
	c := &sealedColumn{generation: generation}
	s.by[place] = append(s.by[place], c)
	return c
}

// born takes note of a column that tx makes. When tx commits, there is no other.
func (s *sealedColumns) born(tx *bolt.Tx, place, generation string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// There is one writer at a time: the others that were not committed never will be.
	s.by[place] = slices.DeleteFunc(s.by[place], func(c *sealedColumn) bool { return c.unborn })
	c := s.add(place, generation)
	c.unborn = true
	tx.OnCommit(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if slices.Contains(s.by[place], c) {
			c.unborn = false
			s.by[place] = []*sealedColumn{c}
		}
	})
}

// sealedColumn is one column in memory, as some commit left it.
//
// The revision of a column is the bbolt sequence of its bucket: each changed entry adds 1.
type sealedColumn struct {
	generation string
	unborn     bool // guarded by sealedColumns.mu

	mu      sync.RWMutex
	loaded  bool
	at      uint64 // the revision of entries and values
	entries sortedEntries
	values  map[string]string // by ID

	// log has the IDs that changed lately: log[i] at revision base+1+i. What a
	// transaction that was rolled back noted stays until its revisions are used
	// again, and no transaction sees them before that.
	base uint64
	log  []string

	// What the last write transaction that used the column did to it.
	writer  *bolt.Tx
	from    uint64 // the revision that it found
	last    uint64 // the one that it made
	changed map[string]sealedChange
	written sortedEntries // the values that changed has now
}

type sealedChange struct {
	was []byte // as found in the column, or nil
	now string
	has bool // false when the entry was removed
}

// known tells whether the log has every change between two committed revisions.
func (c *sealedColumn) known(a, b uint64) bool {
	return a >= c.base && b <= c.base+uint64(len(c.log))
}

// note adds a change to the log.
func (c *sealedColumn) note(revision uint64, id string) {
	if before := revision - 1; before < c.base || before > c.base+uint64(len(c.log)) {
		c.base, c.log = before, nil
	}
	c.log = append(c.log[:revision-1-c.base], id)
	// To follow more changes than the column has entries, reading it again is as good.
	if keep := max(changesKept, len(c.values)); len(c.log) > keep {
		drop := len(c.log) - keep/2
		c.base, c.log = c.base+uint64(drop), slices.Clone(c.log[drop:])
	}
}

// put changes one entry of the committed content.
func (c *sealedColumn) put(id, value string, has bool) {
	old, had := c.values[id]
	if had == has && old == value {
		return
	}
	if had {
		c.entries.remove(sealedEntry{old, id})
		delete(c.values, id)
	}
	if has {
		c.entries.insert(sealedEntry{value, id})
		c.values[id] = value
	}
}

// committed makes the memory follow the commit of tx.
func (c *sealedColumn) committed(tx *bolt.Tx) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writer != tx {
		return // another came already, and the log has it
	}
	if c.loaded && c.at == c.from {
		for id, change := range c.changed {
			c.put(id, change.now, change.has)
		}
		c.at = c.last
	}
	c.writer, c.changed, c.written = nil, nil, sortedEntries{}
}

// sealedIndex is the index of one field in one transaction.
type sealedIndex struct {
	column  *bolt.Bucket
	sealer  codec.Sealer
	place   string
	unique  bool
	columns *sealedColumns
	memory  *sealedColumn

	// whole gives the entries when there is no column, and column is only the bucket
	// of the records.
	whole func(context.Context) (*sortedEntries, error)
}

var _ index.Index = (*sealedIndex)(nil)

// context binds an entry to its place: moved to another record, it does not open.
func (x *sealedIndex) context(id []byte) []byte {
	return slices.Concat([]byte("rainstorm index\x00"), []byte(x.place), []byte{0}, id)
}

func (x *sealedIndex) open(id, raw []byte) (value string, has bool, err error) {
	if raw == nil {
		return "", false, nil
	}
	plain, err := x.sealer.Open(raw, x.context(id))
	return string(plain), true, err
}

// holds tells whether the record id has value.
func (x *sealedIndex) holds(value, id []byte) (bool, error) {
	now, has, err := x.open(id, x.column.Get(id))
	return has && now == string(value), err
}

// began takes note that tx uses the column. It has to come before what tx changes.
func (x *sealedIndex) began() {
	c, tx := x.memory, x.column.Tx()
	if c.writer != tx {
		c.writer, c.from, c.last = tx, x.column.Sequence(), x.column.Sequence()
		c.changed, c.written = map[string]sealedChange{}, sortedEntries{}
	}
}

// set writes the entry of a record, or removes it.
func (x *sealedIndex) set(id []byte, value string, has bool) error {
	raw := x.column.Get(id)
	old, had, err := x.open(id, raw)
	if err != nil || had == has && old == value {
		return err
	}
	raw = bytes.Clone(raw)

	c, tx := x.memory, x.column.Tx()
	c.mu.Lock()
	x.began()
	c.mu.Unlock()

	// Not while c is locked: bbolt can wait here for readers that wait for c.
	if has {
		sealed, err := x.sealer.Seal([]byte(value), x.context(id))
		if err != nil {
			return err
		}
		if err := x.column.Put(id, sealed); err != nil {
			return err
		}
	} else if err := x.column.Delete(id); err != nil {
		return err
	}
	revision, err := x.column.NextSequence()
	if err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == c.from {
		tx.OnCommit(func() { c.committed(tx) })
	}
	change, again := c.changed[string(id)]
	if !again {
		change.was = raw
	} else if change.has {
		c.written.remove(sealedEntry{change.now, string(id)})
	}
	change.now, change.has = value, has
	if has {
		c.written.insert(sealedEntry{value, string(id)})
	}
	c.changed[string(id)] = change
	c.last = revision
	c.note(revision, string(id))
	return nil
}

// bring makes the memory equal to revision, which was committed. read gives an entry of
// the column at that revision, and each all of them. c is locked.
func (x *sealedIndex) bring(ctx context.Context, revision uint64, read func(id string) []byte, each func(func(id, raw []byte) error) error) error {
	c := x.memory
	if c.loaded && c.at < revision && c.known(c.at, revision) {
		type entry struct {
			id, value string
			has       bool
		}
		var news []entry
		ids := slices.Clone(c.log[c.at-c.base : revision-c.base])
		slices.Sort(ids)
		for _, id := range slices.Compact(ids) {
			value, has, err := x.open([]byte(id), read(id))
			if err != nil {
				return err
			}
			news = append(news, entry{id, value, has})
		}
		for _, e := range news {
			c.put(e.id, e.value, e.has)
		}
		c.at = revision
		return nil
	}
	entries, err := x.load(ctx, each)
	if err != nil {
		return err
	}
	c.values = make(map[string]string, len(entries))
	for _, e := range entries {
		c.values[e.id] = e.value
	}
	c.entries, c.at, c.loaded = sorted(entries), revision, true
	return nil
}

func (x *sealedIndex) load(ctx context.Context, each func(func(id, raw []byte) error) error) ([]sealedEntry, error) {
	var entries []sealedEntry
	err := each(func(id, raw []byte) error {
		if len(entries)%256 == 0 {
			if err := checkContext(ctx); err != nil {
				return err
			}
		}
		value, _, err := x.open(id, raw)
		entries = append(entries, sealedEntry{value, string(id)})
		return err
	})
	return entries, err
}

// eachRaw gives every entry of the column as the transaction sees it.
func (x *sealedIndex) eachRaw(fn func(id, raw []byte) error) error {
	return x.column.ForEach(func(id, raw []byte) error {
		if raw == nil {
			return nil // the bucket of the generation
		}
		return fn(id, raw)
	})
}

// look calls fn with the content that the transaction sees: base, but for the entries
// that hidden tells, which are in over.
func (x *sealedIndex) look(ctx context.Context, fn func(base, over *sortedEntries, hidden func(id string) bool)) error {
	if x.whole != nil {
		own, err := x.whole(ctx)
		if err != nil {
			return err
		}
		fn(own, &sortedEntries{}, func(string) bool { return false })
		return nil
	}
	c, revision := x.memory, x.column.Sequence()
	if x.column.Writable() {
		c.mu.Lock()
		defer c.mu.Unlock()
		x.began()
		if !c.loaded || c.at != c.from {
			// What it changed is read as it was.
			if err := x.bring(ctx, c.from, func(id string) []byte {
				if change, ok := c.changed[id]; ok {
					return change.was
				}
				return x.column.Get([]byte(id))
			}, func(fn func(id, raw []byte) error) error {
				for id, change := range c.changed {
					if change.was != nil {
						if err := fn([]byte(id), change.was); err != nil {
							return err
						}
					}
				}
				return x.eachRaw(func(id, raw []byte) error {
					if _, ok := c.changed[string(id)]; ok {
						return nil
					}
					return fn(id, raw)
				})
			}); err != nil {
				return err
			}
		}
		fn(&c.entries, &c.written, func(id string) bool { _, ok := c.changed[id]; return ok })
		return nil
	}

	c.mu.RLock()
	if !c.loaded || c.at < revision {
		c.mu.RUnlock()
		c.mu.Lock()
		var err error
		if !c.loaded || c.at < revision {
			err = x.bring(ctx, revision, func(id string) []byte { return x.column.Get([]byte(id)) }, x.eachRaw)
		}
		c.mu.Unlock()
		if err != nil {
			return err
		}
		c.mu.RLock()
	}
	defer c.mu.RUnlock()
	switch {
	case c.at == revision:
		fn(&c.entries, &sortedEntries{}, func(string) bool { return false })
	case c.known(revision, c.at):
		// The transaction is older than the memory.
		old, since := sortedEntries{}, map[string]bool{}
		for _, id := range c.log[revision-c.base : c.at-c.base] {
			if since[id] {
				continue
			}
			since[id] = true
			value, has, err := x.open([]byte(id), x.column.Get([]byte(id)))
			if err != nil {
				return err
			}
			if has {
				old.insert(sealedEntry{value, id})
			}
		}
		fn(&c.entries, &old, func(id string) bool { return since[id] })
	default:
		// Too old: it reads the column for itself.
		entries, err := x.load(ctx, x.eachRaw)
		if err != nil {
			return err
		}
		own := sorted(entries)
		fn(&own, &sortedEntries{}, func(string) bool { return false })
	}
	return nil
}

// between returns the IDs of the entries from the value low, and before the value high
// when it is not nil, in the order of the values and then of the IDs.
func (x *sealedIndex) between(ctx context.Context, low string, high *string, opts *index.Options) ([][]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if opts == nil {
		opts = index.NewOptions()
	}
	var list [][]byte
	var canceled error
	err := x.look(ctx, func(base, over *sortedEntries, hidden func(string) bool) {
		start, step, before := sealedEntry{value: low}, 1, -1
		a, b := base.seek(start), over.seek(start)
		if opts.Reverse {
			step, before = -1, 1
			if high == nil {
				a, b = base.end(), over.end()
			} else {
				a, b = base.seek(sealedEntry{value: *high}), over.seek(sealedEntry{value: *high})
			}
			a.move(-1)
			b.move(-1)
		}
		for opts.Limit != 0 {
			if canceled = checkContext(ctx); canceled != nil {
				return
			}
			ea, oka := a.entry()
			for oka && hidden(ea.id) {
				a.move(step)
				ea, oka = a.entry()
			}
			e, ok := b.entry()
			if oka && (!ok || ea.compare(e) == before) {
				e, ok = ea, true
				a.move(step)
			} else {
				b.move(step)
			}
			if !ok || e.value < low || high != nil && e.value >= *high {
				return
			}
			if opts.Skip > 0 {
				opts.Skip--
				continue
			}
			if opts.Limit > 0 {
				opts.Limit--
			}
			list = append(list, []byte(e.id))
		}
	})
	return list, errors.Join(err, canceled)
}

// after is the lowest value that is higher than value.
func after(value []byte) *string {
	next := string(value) + "\x00"
	return &next
}

// Add gives a record its value, in the place of the one that it had.
func (x *sealedIndex) Add(ctx context.Context, value []byte, targetID []byte) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("index add", err)
	}
	if len(value) == 0 || len(targetID) == 0 {
		return wrapError("index add", index.ErrNilParam)
	}
	if x.unique {
		id, err := x.Get(ctx, value)
		if err != nil {
			return wrapError("index add", err)
		}
		if id != nil {
			if bytes.Equal(id, targetID) {
				return nil
			}
			return wrapError("index add", index.ErrAlreadyExists)
		}
	}
	return wrapError("index add", x.set(targetID, string(value), true))
}

// Remove removes the entries of a value.
func (x *sealedIndex) Remove(ctx context.Context, value []byte) error {
	ids, err := x.All(ctx, value, nil)
	if err != nil {
		return wrapError("index remove", err)
	}
	for _, id := range ids {
		if err := x.RemoveID(ctx, id); err != nil {
			return wrapError("index remove", err)
		}
	}
	return nil
}

// RemoveID removes the entry of a record.
func (x *sealedIndex) RemoveID(ctx context.Context, id []byte) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("index remove id", err)
	}
	return wrapError("index remove id", x.set(id, "", false))
}

// Get returns the first ID that has the value, or nil.
func (x *sealedIndex) Get(ctx context.Context, value []byte) ([]byte, error) {
	ids, err := x.All(ctx, value, &index.Options{Limit: 1})
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return ids[0], nil
}

// All returns the IDs that have the value.
func (x *sealedIndex) All(ctx context.Context, value []byte, opts *index.Options) ([][]byte, error) {
	ids, err := x.between(ctx, string(value), after(value), opts)
	return ids, wrapError("index all", err)
}

// AllRecords returns all the IDs.
func (x *sealedIndex) AllRecords(ctx context.Context, opts *index.Options) ([][]byte, error) {
	ids, err := x.between(ctx, "", nil, opts)
	return ids, wrapError("index all records", err)
}

// Range returns the IDs of the values from min to max, both included.
func (x *sealedIndex) Range(ctx context.Context, min []byte, max []byte, opts *index.Options) ([][]byte, error) {
	ids, err := x.between(ctx, string(min), after(max), opts)
	return ids, wrapError("index range", err)
}

// Prefix returns the IDs of the values that start with prefix.
func (x *sealedIndex) Prefix(ctx context.Context, prefix []byte, opts *index.Options) ([][]byte, error) {
	var high *string
	for i := len(prefix) - 1; i >= 0; i-- {
		if prefix[i] != 0xff {
			end := bytes.Clone(prefix[:i+1])
			end[i]++
			s := string(end)
			high = &s
			break
		}
	}
	ids, err := x.between(ctx, string(prefix), high, opts)
	return ids, wrapError("index prefix", err)
}

type sealedEntry struct{ value, id string }

func (e sealedEntry) compare(o sealedEntry) int {
	return cmp.Or(cmp.Compare(e.value, o.value), cmp.Compare(e.id, o.id))
}

// sortedEntries is a sorted list in pieces, so that a change moves only one of them.
type sortedEntries struct{ pieces [][]sealedEntry }

const pieceSize = 512

func sorted(entries []sealedEntry) (s sortedEntries) {
	slices.SortFunc(entries, sealedEntry.compare)
	for piece := range slices.Chunk(entries, pieceSize/2) {
		s.pieces = append(s.pieces, slices.Clone(piece))
	}
	return s
}

func (s *sortedEntries) insert(e sealedEntry) {
	at := s.seek(e)
	if at.piece == len(s.pieces) {
		if at.piece == 0 {
			s.pieces = [][]sealedEntry{{e}}
			return
		}
		at.piece--
		at.i = len(s.pieces[at.piece])
	}
	piece := slices.Insert(s.pieces[at.piece], at.i, e)
	if len(piece) > pieceSize {
		half := slices.Clone(piece[pieceSize/2:])
		clear(piece[pieceSize/2:])
		piece = piece[:pieceSize/2]
		s.pieces = slices.Insert(s.pieces, at.piece+1, half)
	}
	s.pieces[at.piece] = piece
}

func (s *sortedEntries) remove(e sealedEntry) {
	at := s.seek(e)
	if found, ok := at.entry(); !ok || found != e {
		return
	}
	s.pieces[at.piece] = slices.Delete(s.pieces[at.piece], at.i, at.i+1)
	if len(s.pieces[at.piece]) == 0 {
		s.pieces = slices.Delete(s.pieces, at.piece, at.piece+1)
	}
}

// seek returns the position of the first entry that is not lower than e.
func (s *sortedEntries) seek(e sealedEntry) sealedPosition {
	piece := sort.Search(len(s.pieces), func(i int) bool {
		p := s.pieces[i]
		return p[len(p)-1].compare(e) >= 0
	})
	if piece == len(s.pieces) {
		return s.end()
	}
	i, _ := slices.BinarySearchFunc(s.pieces[piece], e, sealedEntry.compare)
	return sealedPosition{s, piece, i}
}

func (s *sortedEntries) end() sealedPosition { return sealedPosition{s, len(s.pieces), 0} }

type sealedPosition struct {
	s        *sortedEntries
	piece, i int
}

func (p *sealedPosition) entry() (sealedEntry, bool) {
	if p.piece < 0 || p.piece >= len(p.s.pieces) {
		return sealedEntry{}, false
	}
	return p.s.pieces[p.piece][p.i], true
}

// move goes one entry on, or back.
func (p *sealedPosition) move(step int) {
	p.i += step
	if p.i < 0 {
		if p.piece--; p.piece >= 0 {
			p.i = len(p.s.pieces[p.piece]) - 1
		}
	} else if p.piece >= 0 && (p.piece >= len(p.s.pieces) || p.i >= len(p.s.pieces[p.piece])) {
		p.piece, p.i = p.piece+1, 0
	}
}
