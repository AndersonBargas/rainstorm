package rainstorm

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"reflect"
	"strings"
	"time"

	"github.com/AndersonBargas/rainstorm/v6/codec"
	"github.com/AndersonBargas/rainstorm/v6/index"
	bolt "go.etcd.io/bbolt"
)

// An ordered index is a list index whose values are made of several fields. The
// fields are encoded so that the bytes have the order of the values: first by the
// first field, then by the second, and so on. Everything else, in the file, in memory
// and with EncryptIndexes, is as for the index of one field.
//
// Two things differ. Every record is in it, also with empty fields, so it can stand in
// for the whole list. And it has a stamp of the revision of its bucket, so that a
// write that did not know of it, by a version of Rainstorm from before, is noticed.

// Values are the values of the first fields of an ordered index, in their order.
type Values []any

const (
	tagWith    = "with="
	orderedSep = "+" // no field has it in its name
)

func isOrdered(indexName string) bool { return strings.Contains(indexName, orderedSep) }

// ordered is how the values of an ordered index are made for one type.
type ordered struct {
	name  string
	paths [][]int
	types []reflect.Type
}

// orderedOf finds the fields of an ordered index in a type.
func orderedOf(t reflect.Type, name string) (*ordered, error) {
	o := &ordered{name: name}
	for _, fieldName := range strings.Split(name, orderedSep) {
		f, ok := t.FieldByName(fieldName)
		if !ok || !f.IsExported() {
			return nil, fmt.Errorf("%w: index %s: field %s not found", ErrBadOrder, name, fieldName)
		}
		for i := 1; i < len(f.Index); i++ {
			if t.FieldByIndex(f.Index[:i]).Type.Kind() == reflect.Pointer {
				return nil, fmt.Errorf("%w: index %s: field %s is behind a pointer", ErrBadOrder, name, fieldName)
			}
		}
		if orderOf(f.Type) == 0 {
			return nil, fmt.Errorf("%w: index %s: a field of type %s has no order", ErrBadOrder, name, f.Type)
		}
		o.paths, o.types = append(o.paths, f.Index), append(o.types, f.Type)
	}
	return o, nil
}

// orderedFields adds the ordered indexes that the tag of a field asks for.
func orderedFields(s reflect.Value, field reflect.StructField, m *structConfig) error {
	tag := field.Tag.Get("rainstorm")
	if !strings.Contains(tag, tagWith) {
		return nil
	}
	for _, one := range strings.Split(tag, ",") {
		with, ok := strings.CutPrefix(one, tagWith)
		if !ok {
			continue
		}
		o, err := orderedOf(s.Type(), field.Name+orderedSep+with)
		if err != nil {
			return err
		}
		m.Fields[o.name] = &fieldConfig{Name: o.name, Index: tagIdx, ordered: o, record: s}
	}
	return nil
}

// orderedField is orderedFields for the one index that is asked for by its name.
func orderedField(s reflect.Value, name string, m *structConfig) error {
	first, _, _ := strings.Cut(name, orderedSep)
	if f, ok := s.Type().FieldByName(first); ok {
		if err := orderedFields(s, f, m); err != nil {
			return err
		}
	}
	if m.Fields[name] == nil {
		return fmt.Errorf("index %s not found", name)
	}
	return nil
}

// bytesOf encodes the value of a field for its index.
func (f *fieldConfig) bytesOf(c codec.MarshalUnmarshaler) ([]byte, error) {
	if f.ordered != nil {
		return f.ordered.value(f.record), nil
	}
	return toBytes(f.Value.Interface(), c)
}

// The letters are part of the stamp in the file.
func orderOf(t reflect.Type) byte {
	if t == reflect.TypeFor[time.Time]() {
		return 't'
	}
	switch t.Kind() {
	case reflect.String:
		return 's'
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return 's'
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return 'i'
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return 'u'
	case reflect.Float32, reflect.Float64:
		return 'f'
	case reflect.Bool:
		return 'b'
	case reflect.Pointer:
		if t.Elem().Kind() != reflect.Pointer {
			return orderOf(t.Elem())
		}
	}
	return 0
}

// value encodes the fields of a record.
func (o *ordered) value(record reflect.Value) []byte {
	var out []byte
	for _, path := range o.paths {
		out = appendOrdered(out, record.FieldByIndex(path))
	}
	return out
}

// appendOrdered adds a value so that the bytes sort as the values do, and that no
// encoded value is the start of another. A nil pointer comes before every value.
func appendOrdered(out []byte, v reflect.Value) []byte {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return append(out, 0)
		}
		v = v.Elem()
	}
	out = append(out, 1)
	switch orderOf(v.Type()) {
	case 't':
		t := v.Interface().(time.Time)
		out = binary.BigEndian.AppendUint64(out, uint64(t.Unix())^1<<63)
		out = binary.BigEndian.AppendUint32(out, uint32(t.Nanosecond()))
	case 's':
		var text []byte
		if v.Kind() == reflect.String {
			text = []byte(v.String())
		} else {
			text = v.Bytes()
		}
		out = append(out, bytes.ReplaceAll(text, []byte{0}, []byte{0, 0xff})...)
		out = append(out, 0, 1)
	case 'i':
		out = binary.BigEndian.AppendUint64(out, uint64(v.Int())^1<<63)
	case 'u':
		out = binary.BigEndian.AppendUint64(out, v.Uint())
	case 'f':
		number := math.Float64bits(v.Float() + 0) // -0 is 0
		if number>>63 == 1 {
			number = ^number
		} else {
			number |= 1 << 63
		}
		out = binary.BigEndian.AppendUint64(out, number)
	case 'b':
		if v.Bool() {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
	}
	return out
}

// sought encodes the values that somebody looks for. The records have them when their
// value in the index is between from and to, both included.
func (o *ordered) sought(value any) (from, to []byte, err error) {
	values, ok := value.(Values)
	if !ok {
		values = Values{value}
	}
	if len(values) > len(o.types) {
		return nil, nil, fmt.Errorf("%w: index %s has %d fields", ErrIncompatibleValue, o.name, len(o.types))
	}
	for i, given := range values {
		v, ok := asOrdered(given, o.types[i])
		if !ok {
			return nil, nil, fmt.Errorf("%w: index %s: %T for a field of type %s", ErrIncompatibleValue, o.name, given, o.types[i])
		}
		from = appendOrdered(from, v)
	}
	if len(values) == len(o.types) {
		return from, from, nil
	}
	// The other fields follow, so no value is as short as this one.
	to = append(bytes.Clone(from), 0xff)
	return from, to, nil
}

// asOrdered gives a value in the type of a field.
func asOrdered(given any, t reflect.Type) (reflect.Value, bool) {
	v := reflect.ValueOf(given)
	if v.IsValid() && v.Kind() == reflect.Pointer {
		if v.IsNil() {
			given, v = nil, reflect.Value{}
		} else {
			v = v.Elem()
		}
	}
	if t.Kind() == reflect.Pointer {
		if !v.IsValid() {
			return reflect.Zero(t), true
		}
		t = t.Elem()
	}
	if !v.IsValid() {
		return v, false
	}
	from, to := orderOf(v.Type()), orderOf(t)
	switch {
	case from == to && from != 0:
		return v, true // its bytes do not depend on its size
	case from == 'i' && to == 'u' && v.Int() >= 0:
		return reflect.ValueOf(uint64(v.Int())), true
	case from == 'i' && to == 'f':
		return reflect.ValueOf(float64(v.Int())), true
	}
	return v, false
}

// leading looks for the first fields of an ordered index.
type leading struct {
	index.Index
	to []byte
}

func (l leading) Get(ctx context.Context, from []byte) ([]byte, error) {
	opts := index.NewOptions()
	opts.Limit = 1
	ids, err := l.Range(ctx, from, l.to, opts)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return ids[0], nil
}

func (l leading) All(ctx context.Context, from []byte, opts *index.Options) ([][]byte, error) {
	return l.Range(ctx, from, l.to, opts)
}

// seek encodes the value that somebody looks for in an index.
func (n *node) seek(field *fieldConfig, value any) (from, to []byte, err error) {
	if field.ordered != nil {
		return field.ordered.sought(value)
	}
	from, err = toBytes(value, n.codec)
	return from, from, err
}

// stampOf finds where an index has its stamp: the sequence of a bucket in it.
func stampOf(bucket *bolt.Bucket, name string) *bolt.Bucket {
	idx := bucket.Bucket([]byte(name))
	if idx == nil {
		return nil
	}
	if strings.HasPrefix(name, sealedPrefix) {
		return idx.Bucket([]byte(generationBucket))
	}
	return idx.Bucket([]byte("rainstorm__ids"))
}

// stamp tells the revision of the records and the types of the fields that an index
// is right for.
func (o *ordered) stamp(bucket *bolt.Bucket) uint64 {
	h := fnv.New64a()
	for _, t := range o.types {
		_, _ = h.Write([]byte{orderOf(t)})
	}
	_, _ = h.Write(binary.BigEndian.AppendUint64(nil, bucket.Sequence()))
	return h.Sum64()
}

func (o *ordered) current(bucket *bolt.Bucket, name string) bool {
	at := stampOf(bucket, name)
	return at != nil && at.Sequence() == o.stamp(bucket)
}

// stampOrdered marks the ordered indexes of a bucket as right, at the end of a write
// that kept them so.
func stampOrdered(bucket *bolt.Bucket, t reflect.Type) error {
	return eachIndex(bucket, func(name, fieldName string, _ bool) error {
		if !isOrdered(fieldName) {
			return nil
		}
		o, err := orderedOf(t, fieldName)
		if err != nil {
			return bucket.DeleteBucket([]byte(name))
		}
		at := stampOf(bucket, name)
		if at == nil {
			return bucket.DeleteBucket([]byte(name))
		}
		return at.SetSequence(o.stamp(bucket))
	})
}

// eachIndex calls fn for the indexes that are in the file. It may delete them.
func eachIndex(bucket *bolt.Bucket, fn func(name, fieldName string, sealed bool) error) error {
	var names []string
	c := bucket.Cursor()
	for k, v := c.Seek([]byte(indexPrefix)); bytes.HasPrefix(k, []byte(indexPrefix)); k, v = c.Next() {
		if v == nil {
			names = append(names, string(k))
		}
	}
	for _, name := range names {
		fieldName, sealed := strings.CutPrefix(name, sealedPrefix)
		if !sealed {
			fieldName = strings.TrimPrefix(name, indexPrefix)
		}
		if err := fn(name, fieldName, sealed); err != nil {
			return err
		}
	}
	return nil
}

// IDs returns the IDs of records by an index, without reading the records.
func (n *node) IDs(ctx context.Context, data any, fieldName string, value any, options ...FindOption) ([]string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, wrapError("ids", err)
	}
	ref := reflect.Indirect(reflect.ValueOf(data))
	if ref.Kind() != reflect.Struct {
		return nil, wrapError("ids", ErrStructPtrNeeded)
	}
	cfg, err := extractSingleField(&ref, fieldName)
	if err != nil {
		return nil, wrapError("ids", err)
	}
	cfg.Name = bucketNameFromValue(&ref)
	if cfg.Name == "" && len(n.rootBucket) == 0 {
		return nil, wrapError("ids", ErrNoName)
	}
	field := cfg.Fields[fieldName]
	if field == nil || field.Index != tagIdx && field.Index != tagUniqueIdx {
		return nil, wrapError("ids", ErrIdxNotFound)
	}
	var from, to []byte
	if value != nil {
		if from, to, err = n.seek(field, value); err != nil {
			return nil, wrapError("ids", err)
		}
	}
	opts := index.NewOptions()
	for _, fn := range options {
		fn(opts)
	}
	var out []string
	err = n.readTx(ctx, func(tx *bolt.Tx) error {
		bucket := n.getBucket(tx, cfg.Name)
		if bucket == nil {
			return nil
		}
		idx, err := n.index(ctx, bucket, cfg.Name, cfg, fieldName)
		if err != nil {
			return err
		}
		var ids [][]byte
		switch {
		case value == nil:
			ids, err = idx.AllRecords(ctx, opts)
		case field.ordered != nil:
			ids, err = idx.Range(ctx, from, to, opts)
		default:
			ids, err = idx.All(ctx, from, opts)
		}
		out = make([]string, len(ids))
		for i, id := range ids {
			out[i] = string(id)
		}
		return err
	})
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, wrapError("ids", err)
	}
	return out, nil
}
