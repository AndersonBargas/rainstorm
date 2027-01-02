package rainstorm

import (
	"context"
	"encoding/binary"
	"reflect"
	"slices"
	"strings"

	bolt "go.etcd.io/bbolt"
)

// droppedBucket keeps, below dbinfo, the revision from which a dropped bucket goes on.
const droppedBucket = "__rainstorm_dropped"

// Reviser tells whether a bucket changed.
//
// Every bucket that Rainstorm writes records or keys to has a revision. Each saved
// or deleted key adds exactly 1 to it, in the transaction that makes the change. Two
// transactions that see the same revision see the same content. So who keeps something
// that was made from a bucket, such as the result of a report, knows that it is still
// right by comparing one number, read in its own transaction.
//
// Writes through NativeDB or native transactions are not counted.
type Reviser interface {
	// Revision returns the revision of a bucket, or 0 when nothing was ever written
	// to it. It never goes back, not even when the bucket is dropped. data names the
	// bucket as in Drop: a structure, or the name of the bucket.
	Revision(ctx context.Context, data any) (uint64, error)
}

// placeOf joins the names of a bucket path.
func placeOf(path []string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(path), func(name string) bool { return name == "" }), "\x00")
}

func (n *node) place(bucketName string) string {
	return placeOf(append(slices.Clone(n.rootBucket), bucketName))
}

// changed gives a bucket its next revision, after the key id was saved or deleted in it.
func (n *node) changed(bucket *bolt.Bucket, bucketName string, id []byte) error {
	if bucket.Sequence() == 0 {
		if err := bucket.SetSequence(droppedAt(bucket.Tx(), n.place(bucketName))); err != nil {
			return err
		}
	}
	revision, err := bucket.NextSequence()
	if err == nil {
		n.s.ready.write(bucket.Tx(), n.place(bucketName))
		n.s.kept.note(func() string { return n.place(bucketName) }, revision, id)
	}
	return err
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
	n.s.ready.write(tx, place)
	n.s.kept.dropped(place, last)
	return dropped.Put([]byte(place), binary.BigEndian.AppendUint64(nil, last))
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

// nameOfBucket is the bucket that data names, a structure or the name itself.
func nameOfBucket(data any) (string, error) {
	if name, ok := data.(string); ok {
		return name, nil
	}
	v := reflect.ValueOf(data)
	info, err := extract(&v)
	if err != nil {
		return "", err
	}
	return info.Name, nil
}

// Revision returns the revision of a bucket.
func (n *node) Revision(ctx context.Context, data any) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, wrapError("revision", err)
	}
	name, err := nameOfBucket(data)
	if err != nil {
		return 0, wrapError("revision", err)
	}
	place := n.place(name)
	if place == "" {
		return 0, wrapError("revision", ErrNoName)
	}
	var revision uint64
	err = n.readTx(ctx, func(tx *bolt.Tx) error {
		n.s.ready.read(tx, place)
		if bucket := n.getBucket(tx, name); bucket != nil {
			revision = bucket.Sequence()
		}
		if revision == 0 {
			revision = droppedAt(tx, place)
		}
		return checkContext(ctx)
	})
	if err != nil {
		return 0, wrapError("revision", err)
	}
	return revision, nil
}
