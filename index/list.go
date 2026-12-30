package index

import (
	"bytes"
	"context"

	"github.com/AndersonBargas/rainstorm/v6/internal"
	bolt "go.etcd.io/bbolt"
)

// NewListIndex loads a ListIndex
func NewListIndex(parent *bolt.Bucket, indexName []byte) (*ListIndex, error) {
	if parent == nil || len(indexName) == 0 {
		return nil, wrapError("index new list", ErrNilParam)
	}
	var err error
	b := parent.Bucket(indexName)
	if b == nil {
		if !parent.Writable() {
			return nil, wrapError("index new list", ErrNotFound)
		}
		b, err = parent.CreateBucket(indexName)
		if err != nil {
			return nil, wrapError("index new list", err)
		}
	}

	ids, err := NewUniqueIndex(b, []byte("rainstorm__ids"))
	if err != nil {
		return nil, wrapError("index new list", err)
	}

	return &ListIndex{
		IndexBucket: b,
		Parent:      parent,
		IDs:         ids,
	}, nil
}

// ListIndex is an index that references values and the corresponding IDs.
type ListIndex struct {
	// Parent contains the record bucket and its index buckets.
	Parent *bolt.Bucket
	// IndexBucket stores value-to-ID list entries.
	IndexBucket *bolt.Bucket
	// IDs tracks indexed IDs for cleanup and full-record traversal.
	IDs *UniqueIndex
}

// Add a value to the list index
func (idx *ListIndex) Add(ctx context.Context, newValue []byte, targetID []byte) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("index add", err)
	}
	if len(newValue) == 0 {
		return wrapError("index add", ErrNilParam)
	}
	if len(targetID) == 0 {
		return wrapError("index add", ErrNilParam)
	}

	key, err := idx.IDs.Get(ctx, targetID)
	if err != nil {
		return wrapError("index add", err)
	}

	if err := checkContext(ctx); err != nil {
		return wrapError("index add", err)
	}

	if key != nil {
		err := idx.IndexBucket.Delete(key)
		if err != nil {
			return wrapError("index add", err)
		}

		if err := checkContext(ctx); err != nil {
			return wrapError("index add", err)
		}

		err = idx.IDs.Remove(ctx, targetID)
		if err != nil {
			return wrapError("index add", err)
		}

		if err := checkContext(ctx); err != nil {
			return wrapError("index add", err)
		}
	}

	key = internal.ListIndexKey(newValue, targetID)

	err = idx.IDs.Add(ctx, targetID, key)
	if err != nil {
		return wrapError("index add", err)
	}

	if err := checkContext(ctx); err != nil {
		return wrapError("index add", err)
	}

	if err := idx.IndexBucket.Put(key, targetID); err != nil {
		return wrapError("index add", err)
	}

	return wrapError("index add", checkContext(ctx))
}

// Remove a value from the unique index
func (idx *ListIndex) Remove(ctx context.Context, value []byte) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("index remove", err)
	}

	var err error
	var keys, ids [][]byte

	c := idx.IndexBucket.Cursor()
	prefix := generatePrefix(value)

	for k, id := c.Seek(prefix); bytes.HasPrefix(k, prefix); k, id = c.Next() {
		if err := checkContext(ctx); err != nil {
			return wrapError("index remove", err)
		}
		if !holdsValue(k, id, value) {
			continue
		}
		// Defensive copy: cursor buffer is not stable across mutations.
		keys = append(keys, bytes.Clone(k))
		ids = append(ids, bytes.Clone(id))
	}

	for i, k := range keys {
		if err := checkContext(ctx); err != nil {
			return wrapError("index remove", err)
		}
		err = idx.IndexBucket.Delete(k)
		if err != nil {
			return wrapError("index remove", err)
		}
		err = idx.IDs.Remove(ctx, ids[i])
		if err != nil {
			return wrapError("index remove", err)
		}
		if err := checkContext(ctx); err != nil {
			return wrapError("index remove", err)
		}
	}

	return wrapError("index remove", checkContext(ctx))
}

// RemoveID removes an ID from the list index
func (idx *ListIndex) RemoveID(ctx context.Context, targetID []byte) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("index remove id", err)
	}

	value, err := idx.IDs.Get(ctx, targetID)
	if err != nil {
		return wrapError("index remove id", err)
	}
	if value == nil {
		return nil
	}

	if err := checkContext(ctx); err != nil {
		return wrapError("index remove id", err)
	}

	err = idx.IndexBucket.Delete(value)
	if err != nil {
		return wrapError("index remove id", err)
	}

	if err := checkContext(ctx); err != nil {
		return wrapError("index remove id", err)
	}

	err = idx.IDs.Remove(ctx, targetID)
	if err != nil {
		return wrapError("index remove id", err)
	}

	return wrapError("index remove id", checkContext(ctx))
}

// Get the first ID corresponding to the given value
func (idx *ListIndex) Get(ctx context.Context, value []byte) ([]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, wrapError("index get", err)
	}

	c := idx.IndexBucket.Cursor()
	prefix := generatePrefix(value)

	for k, id := c.Seek(prefix); bytes.HasPrefix(k, prefix); k, id = c.Next() {
		if err := checkContext(ctx); err != nil {
			return nil, wrapError("index get", err)
		}
		if holdsValue(k, id, value) {
			return id, nil
		}
	}

	if err := checkContext(ctx); err != nil {
		return nil, wrapError("index get", err)
	}

	return nil, nil
}

// All the IDs corresponding to the given value
func (idx *ListIndex) All(ctx context.Context, value []byte, opts *Options) ([][]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, wrapError("index all", err)
	}

	var list [][]byte
	c := internal.PrefixCursor{
		C:       idx.IndexBucket.Cursor(),
		Reverse: opts != nil && opts.Reverse,
		Prefix:  generatePrefix(value),
	}

	for k, id := c.First(); c.Continue(k); k, id = c.Next() {
		if err := checkContext(ctx); err != nil {
			return nil, wrapError("index all", err)
		}

		if !holdsValue(k, id, value) {
			continue
		}

		if opts != nil && opts.Skip > 0 {
			opts.Skip--
			continue
		}

		if opts != nil && opts.Limit == 0 {
			break
		}

		if opts != nil && opts.Limit > 0 {
			opts.Limit--
		}

		list = append(list, id)
	}

	if err := checkContext(ctx); err != nil {
		return nil, wrapError("index all", err)
	}

	return list, nil
}

// AllRecords returns all the IDs of this index
func (idx *ListIndex) AllRecords(ctx context.Context, opts *Options) ([][]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, wrapError("index all records", err)
	}

	var list [][]byte

	c := internal.Cursor{C: idx.IndexBucket.Cursor(), Reverse: opts != nil && opts.Reverse}

	for k, id := c.First(); k != nil; k, id = c.Next() {
		if err := checkContext(ctx); err != nil {
			return nil, wrapError("index all records", err)
		}

		if id == nil || bytes.Equal(k, []byte("rainstorm__ids")) {
			continue
		}

		if opts != nil && opts.Skip > 0 {
			opts.Skip--
			continue
		}

		if opts != nil && opts.Limit == 0 {
			break
		}

		if opts != nil && opts.Limit > 0 {
			opts.Limit--
		}

		list = append(list, id)
	}

	if err := checkContext(ctx); err != nil {
		return nil, wrapError("index all records", err)
	}

	return list, nil
}

// Range returns the ids corresponding to the given range of values
func (idx *ListIndex) Range(ctx context.Context, min []byte, max []byte, opts *Options) ([][]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, wrapError("index range", err)
	}

	var list [][]byte

	c := newListRange(idx.IndexBucket.Cursor(), min, max, opts != nil && opts.Reverse)

	for id := c.first(); id != nil; id = c.next() {
		if err := checkContext(ctx); err != nil {
			return nil, wrapError("index range", err)
		}

		if opts != nil && opts.Skip > 0 {
			opts.Skip--
			continue
		}

		if opts != nil && opts.Limit == 0 {
			break
		}

		if opts != nil && opts.Limit > 0 {
			opts.Limit--
		}

		list = append(list, id)
	}

	if err := checkContext(ctx); err != nil {
		return nil, wrapError("index range", err)
	}

	return list, nil
}

// Prefix returns the ids whose values have the given prefix.
func (idx *ListIndex) Prefix(ctx context.Context, prefix []byte, opts *Options) ([][]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, wrapError("index prefix", err)
	}

	var list [][]byte

	c := internal.PrefixCursor{
		C:       idx.IndexBucket.Cursor(),
		Reverse: opts != nil && opts.Reverse,
		Prefix:  prefix,
	}

	for k, id := c.First(); c.Continue(k); k, id = c.Next() {
		if err := checkContext(ctx); err != nil {
			return nil, wrapError("index prefix", err)
		}

		value, ok := internal.ListIndexValue(k, id)
		if !ok || !bytes.HasPrefix(value, prefix) {
			continue
		}

		if opts != nil && opts.Skip > 0 {
			opts.Skip--
			continue
		}

		if opts != nil && opts.Limit == 0 {
			break
		}

		if opts != nil && opts.Limit > 0 {
			opts.Limit--
		}

		list = append(list, id)
	}

	if err := checkContext(ctx); err != nil {
		return nil, wrapError("index prefix", err)
	}

	return list, nil
}

// generatePrefix returns the start shared by the keys of every entry of value.
// Entries of longer values can start with it too: see holdsValue.
func generatePrefix(value []byte) []byte {
	return internal.ListIndexKey(value, nil)
}

// holdsValue reports whether the entry stored under key belongs to value.
func holdsValue(key, id, value []byte) bool {
	saved, ok := internal.ListIndexValue(key, id)
	return ok && bytes.Equal(saved, value)
}
