package rainstorm

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"

	bolt "go.etcd.io/bbolt"
)

// defaultChangesKept is how many changes of one bucket are known by key.
const defaultChangesKept = 10_000

// droppedBucket keeps, below dbinfo, the revision from which a dropped bucket goes on.
const droppedBucket = "__rainstorm_dropped"

// Follower tells what changed in a bucket, and when.
//
// Every bucket that Rainstorm writes records or keys to has a revision. Each saved
// or deleted key adds exactly 1 to it, in the transaction that makes the change.
// Two transactions that see the same revision see the same content, and the
// difference between two revisions is the number of changes between them. So a
// copy of a bucket, such as a cache or an index in memory, can prove that it is up
// to date by comparing one number.
//
// data names the bucket as in Drop: a structure, or the name of the bucket.
//
// Writes through NativeDB or native transactions are not followed.
type Follower interface {
	// Revision returns the revision of a bucket, or 0 when nothing was ever
	// written to it. It never goes back, not even when the bucket is dropped.
	Revision(ctx context.Context, data any) (uint64, error)

	// Changes returns what is not the same in the revision since and now. Now is
	// what the transaction of the node sees.
	Changes(ctx context.Context, data any, since uint64) (*Changes, error)

	// Subscribe returns a subscription that is told after each commit that changed
	// the bucket. A rolled back transaction tells nobody.
	Subscribe(data any) (*Subscription, error)
}

// Changes is the difference between two revisions of a bucket.
type Changes struct {
	// Revision is the one to ask from the next time.
	Revision uint64
	// Complete is false when some of the changes are not known, because they are
	// too many (see KeepChanges), were made before the database was opened, or
	// because the bucket was dropped. The bucket has to be read again as a whole.
	Complete bool
	// Keys are the keys that were saved or deleted, sorted, each once. A string ID
	// is its own key.
	Keys [][]byte
}

// Subscription tells that a bucket changed. It does not say how: ask Changes, in the
// transaction that reads the new content.
//
// Subscribe before the first read. A change is then either in what was read, or told.
type Subscription struct {
	// C receives a value after a commit that changed the bucket. When the last one
	// was not received yet, no other is added, so a slow subscriber never holds up
	// who writes, and misses nothing by it.
	C <-chan struct{}

	c   chan struct{}
	end func()
}

// Close ends the subscription. C is not closed.
func (s *Subscription) Close() { s.end() }

// changeLog knows which keys changed lately. Only one process can have the file open
// for writing, so it is complete without being stored.
type changeLog struct {
	keep int

	mu     sync.Mutex
	places map[string]*changedPlace // by bucket path
}

type changedPlace struct {
	known       bool
	base        uint64 // keys[i] was changed at revision base+1+i
	keys        [][]byte
	telling     *bolt.Tx // whose commit tells the subscribers
	subscribers map[*Subscription]struct{}
}

func (l *changeLog) at(place string) *changedPlace {
	p := l.places[place]
	if p == nil {
		if l.places == nil {
			l.places = map[string]*changedPlace{}
		}
		p = &changedPlace{}
		l.places[place] = p
	}
	return p
}

// placeOf joins the names of a bucket path.
func placeOf(path []string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(path), func(name string) bool { return name == "" }), "\x00")
}

func (n *node) place(bucketName string) string {
	return placeOf(append(slices.Clone(n.rootBucket), bucketName))
}

// changed gives a bucket its next revision, after key was saved or deleted in it.
func (n *node) changed(bucket *bolt.Bucket, bucketName string, key []byte) error {
	tx, place := bucket.Tx(), n.place(bucketName)
	if bucket.Sequence() == 0 {
		if err := bucket.SetSequence(droppedAt(tx, place)); err != nil {
			return err
		}
	}
	revision, err := bucket.NextSequence()
	if err != nil {
		return err
	}

	l := &n.s.changes
	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.at(place)
	// The numbers of a transaction that was rolled back are used again. Nobody saw
	// them, so what it noted is replaced.
	if !p.known || revision <= p.base || revision > p.base+uint64(len(p.keys))+1 {
		p.known, p.base, p.keys = true, revision-1, nil
	}
	p.keys = append(p.keys[:revision-1-p.base], bytes.Clone(key))
	if len(p.keys) > l.keep {
		drop := len(p.keys) - l.keep/2
		p.keys, p.base = slices.Clone(p.keys[drop:]), p.base+uint64(drop)
	}
	l.tell(p, tx)
	return nil
}

// tell makes the commit of tx tell the subscribers. l.mu is held.
func (l *changeLog) tell(p *changedPlace, tx *bolt.Tx) {
	if p.telling == tx {
		return
	}
	p.telling = tx
	tx.OnCommit(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if p.telling == tx {
			p.telling = nil
		}
		for s := range p.subscribers {
			select {
			case s.c <- struct{}{}:
			default: // it was told already, and did not look yet
			}
		}
	})
}

// dropping is called before a bucket is dropped. Its revision, and those of the
// buckets in it, must not start again: an old copy would seem up to date.
func (n *node) dropping(tx *bolt.Tx, bucketName string) error {
	bucket := n.getBucket(tx, bucketName)
	if bucket == nil {
		return nil // dropping it will fail
	}
	place := n.place(bucketName)
	last := max(highest(bucket), droppedAt(tx, place)) + 1

	info, err := tx.CreateBucketIfNotExists([]byte(dbinfo))
	if err != nil {
		return err
	}
	dropped, err := info.CreateBucketIfNotExists([]byte(droppedBucket))
	if err != nil {
		return err
	}
	if err := dropped.Put([]byte(place), binary.BigEndian.AppendUint64(nil, last)); err != nil {
		return err
	}

	l := &n.s.changes
	l.mu.Lock()
	defer l.mu.Unlock()
	for name, p := range l.places {
		if name == place || strings.HasPrefix(name, place+"\x00") {
			p.known, p.base, p.keys = false, 0, nil
			l.tell(p, tx)
		}
	}
	return nil
}

// highest is the highest revision in a bucket and the ones in it.
func highest(bucket *bolt.Bucket) uint64 {
	out := bucket.Sequence()
	_ = bucket.ForEachBucket(func(name []byte) error {
		out = max(out, highest(bucket.Bucket(name)))
		return nil
	})
	return out
}

// droppedAt is the revision from which a bucket goes on, because it, or one that it
// was in, was dropped.
func droppedAt(tx *bolt.Tx, place string) (out uint64) {
	info := tx.Bucket([]byte(dbinfo))
	if info == nil {
		return 0
	}
	dropped := info.Bucket([]byte(droppedBucket))
	if dropped == nil {
		return 0
	}
	for i := 0; i <= len(place); i++ {
		if i < len(place) && place[i] != 0 {
			continue
		}
		if raw := dropped.Get([]byte(place[:i])); len(raw) == 8 {
			out = max(out, binary.BigEndian.Uint64(raw))
		}
	}
	return out
}

func (n *node) revision(tx *bolt.Tx, bucketName string) uint64 {
	if bucket := n.getBucket(tx, bucketName); bucket != nil && bucket.Sequence() > 0 {
		return bucket.Sequence()
	}
	return droppedAt(tx, n.place(bucketName))
}

// followed returns the name of the bucket that data stands for.
func (n *node) followed(data any) (string, error) {
	name, ok := data.(string)
	if !ok {
		v := reflect.ValueOf(data)
		info, err := extract(&v)
		if err != nil {
			return "", err
		}
		name = info.Name
	}
	if n.place(name) == "" {
		return "", ErrNoName
	}
	return name, nil
}

// Revision returns the revision of a bucket.
func (n *node) Revision(ctx context.Context, data any) (uint64, error) {
	changes, err := n.differences(ctx, data, nil)
	if err != nil {
		return 0, wrapError("revision", err)
	}
	return changes.Revision, nil
}

// Changes returns what is not the same in two revisions of a bucket.
func (n *node) Changes(ctx context.Context, data any, since uint64) (*Changes, error) {
	changes, err := n.differences(ctx, data, &since)
	return changes, wrapError("changes", err)
}

func (n *node) differences(ctx context.Context, data any, since *uint64) (*Changes, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	name, err := n.followed(data)
	if err != nil {
		return nil, err
	}
	out := &Changes{}
	err = n.readTx(ctx, func(tx *bolt.Tx) error {
		out.Revision = n.revision(tx, name)
		if since != nil {
			out.Keys, out.Complete = n.s.changes.between(n.place(name), *since, out.Revision)
		}
		return checkContext(ctx)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// between returns the keys that differ between two revisions, in any order of them.
func (l *changeLog) between(place string, a, b uint64) (keys [][]byte, ok bool) {
	if a == b {
		return nil, true
	}
	a, b = min(a, b), max(a, b)
	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.places[place]
	if p == nil || !p.known || a < p.base || b > p.base+uint64(len(p.keys)) {
		return nil, false
	}
	keys = slices.Clone(p.keys[a-p.base : b-p.base])
	slices.SortFunc(keys, bytes.Compare)
	return slices.CompactFunc(keys, bytes.Equal), true
}

// Subscribe returns a subscription to the changes of a bucket.
func (n *node) Subscribe(data any) (*Subscription, error) {
	name, err := n.followed(data)
	if err != nil {
		return nil, wrapError("subscribe", err)
	}
	l := &n.s.changes
	c := make(chan struct{}, 1)
	s := &Subscription{C: c, c: c}
	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.at(n.place(name))
	s.end = func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(p.subscribers, s)
	}
	if p.subscribers == nil {
		p.subscribers = map[*Subscription]struct{}{}
	}
	p.subscribers[s] = struct{}{}
	return s, nil
}

// KeepChanges sets how many changes of each bucket are known by key, in memory only.
// Who follows a bucket and is further behind has to read it again. The default is
// 10,000.
func KeepChanges(n int) OpenOption {
	return func(opts *Options) error {
		if n < 1 {
			return errors.New("KeepChanges needs at least 1")
		}
		opts.keepChanges = n
		return nil
	}
}
