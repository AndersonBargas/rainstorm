package rainstorm

import (
	"bytes"
	"context"
	"errors"
	"reflect"

	"github.com/AndersonBargas/rainstorm/v6/codec"
	"github.com/AndersonBargas/rainstorm/v6/index"
	bolt "go.etcd.io/bbolt"
)

// Types with different tags can write to the same bucket: two versions of a program, or
// one type whose tags changed and then changed back. The indexes belong to the bucket, so
// each write has to keep all of them right, also those that its own type does not declare.

// follow makes the indexes that the type of cfg does not declare follow what happens to
// the record id. record is its new content, or not valid when the record is deleted.
func (n *node) follow(ctx context.Context, bucket *bolt.Bucket, bucketName string, cfg *structConfig, id []byte, record reflect.Value) error {
	if err := eachIndex(bucket, func(name, fieldName string, sealed bool) error {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if f := cfg.Fields[fieldName]; f != nil && (f.Index == tagIdx || f.Index == tagUniqueIdx) {
			return nil
		}
		return n.followOne(ctx, bucket, bucketName, name, fieldName, sealed, id, cfg.Type, record)
	}); err != nil {
		return err
	}
	return checkContext(ctx)
}

func (n *node) followOne(ctx context.Context, bucket *bolt.Bucket, bucketName, name, fieldName string, sealed bool, id []byte, t reflect.Type, record reflect.Value) error {
	var field reflect.Value
	if isOrdered(fieldName) {
		o, err := orderedOf(t, fieldName)
		if err != nil || !o.current(bucket, name) {
			return bucket.DeleteBucket([]byte(name)) // and who declares it makes it again
		}
		if record.IsValid() {
			field = reflect.ValueOf(o.value(record))
		}
	} else if record.IsValid() {
		var nested bool
		if field, nested = fieldOf(record, fieldName); nested {
			// What the index has of this record is not known. The next write of a
			// type that declares the index makes it again.
			return bucket.DeleteBucket([]byte(name))
		}
	}
	var idx index.Index
	switch {
	case sealed != n.s.encryptIndexes:
		// Of before EncryptIndexes was turned on or off. Nobody reads it, and it must
		// not be there, out of date, when the option changes again.
		return bucket.DeleteBucket([]byte(name))
	case sealed:
		sealer, ok := n.codec.(codec.Sealer)
		if !ok {
			return ErrSealerNeeded
		}
		x := &sealedIndex{column: bucket.Bucket([]byte(name)), sealer: sealer, place: n.columnPlace(bucketName, fieldName), columns: n.s.sealed}
		if field.IsValid() && n.unsearchable(x.column, field.Type()) {
			return bucket.DeleteBucket([]byte(name))
		}
		if err := x.find(); err != nil {
			return err
		}
		idx = x
	case isList(bucket.Bucket([]byte(name))):
		list, err := index.NewListIndex(bucket, []byte(name))
		if err != nil {
			return err
		}
		idx = list
	default:
		unique, err := index.NewUniqueIndex(bucket, []byte(name))
		if err != nil {
			return err
		}
		idx = unique
	}

	if !field.IsValid() || isZero(&field) {
		return idx.RemoveID(ctx, id)
	}
	value, err := toBytes(field.Interface(), n.codec)
	if err != nil {
		return err
	}
	if found, err := isIndexed(ctx, idx, value, id); found || err != nil {
		return err
	}
	if _, ok := idx.(*index.UniqueIndex); ok {
		if err := idx.RemoveID(ctx, id); err != nil {
			return err
		}
	}
	err = idx.Add(ctx, value, id)
	if errors.Is(err, index.ErrAlreadyExists) {
		// The type does not ask for unique values, so it may repeat one.
		list, err := uniqueToList(ctx, bucket, []byte(name))
		if err != nil {
			return err
		}
		return list.Add(ctx, value, id)
	}
	return err
}

// fieldOf gives an exported field of a record. It is not valid when the type does not
// have it. nested tells that only a structure inside the record has that name.
func fieldOf(record reflect.Value, name string) (field reflect.Value, nested bool) {
	f, ok := record.Type().FieldByName(name)
	if !ok {
		return reflect.Value{}, hasNested(record.Type(), name, map[reflect.Type]bool{})
	}
	if !f.IsExported() {
		return reflect.Value{}, false
	}
	field, err := record.FieldByIndexErr(f.Index)
	if err != nil {
		return reflect.Value{}, false // in an embedded pointer that is nil
	}
	return field, false
}

func hasNested(t reflect.Type, name string, seen map[reflect.Type]bool) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || seen[t] {
		return false
	}
	seen[t] = true
	if f, ok := t.FieldByName(name); ok && f.IsExported() {
		return true
	}
	for i := range t.NumField() {
		if f := t.Field(i); f.IsExported() && hasNested(f.Type, name, seen) {
			return true
		}
	}
	return false
}

// isList tells a list index from a unique one, which keep their entries differently.
func isList(idx *bolt.Bucket) bool {
	return idx.Bucket([]byte("rainstorm__ids")) != nil
}

// uniqueToList makes a list index of a unique one.
func uniqueToList(ctx context.Context, bucket *bolt.Bucket, name []byte) (*index.ListIndex, error) {
	var entries []sealedEntry
	if err := bucket.Bucket(name).ForEach(func(value, id []byte) error {
		entries = append(entries, sealedEntry{string(value), string(id)})
		return checkContext(ctx)
	}); err != nil {
		return nil, err
	}
	if err := bucket.DeleteBucket(name); err != nil {
		return nil, err
	}
	list, err := index.NewListIndex(bucket, name)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if err := list.Add(ctx, []byte(e.value), []byte(e.id)); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// uniqueList is a unique field whose index is a list, since another type declares it
// with index, or declares none and repeated a value.
type uniqueList struct{ *index.ListIndex }

func (u uniqueList) Add(ctx context.Context, value, id []byte) error {
	ids, err := u.All(ctx, value, nil)
	if err != nil {
		return err
	}
	for _, other := range ids {
		if !bytes.Equal(other, id) {
			return index.ErrAlreadyExists
		}
	}
	return u.ListIndex.Add(ctx, value, id)
}

// existingIndex opens an index that is readable in the file and is there already, as the
// tag of a type asks.
func existingIndex(ctx context.Context, bucket *bolt.Bucket, kind, fieldName string) (index.Index, error) {
	name := []byte(indexPrefix + fieldName)
	list := isList(bucket.Bucket(name))
	switch {
	case kind == tagUniqueIdx && list:
		idx, err := index.NewListIndex(bucket, name)
		return uniqueList{idx}, err
	case kind == tagIdx && !list && bucket.Writable():
		return uniqueToList(ctx, bucket, name)
	case kind == tagIdx && !list:
		return index.NewUniqueIndex(bucket, name)
	}
	return getIndex(bucket, kind, fieldName)
}
