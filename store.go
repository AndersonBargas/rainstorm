package rainstorm

import (
	"bytes"
	"context"
	"errors"
	"reflect"

	"github.com/AndersonBargas/rainstorm/v6/index"
	"github.com/AndersonBargas/rainstorm/v6/internal"
	bolt "go.etcd.io/bbolt"
)

// TypeStore stores user defined types in BoltDB.
type TypeStore interface {
	Finder
	// Init creates the indexes and buckets for a given structure
	Init(ctx context.Context, data any) error

	// ReIndex rebuilds all the indexes of a bucket
	ReIndex(ctx context.Context, data any) error

	// Save a structure
	Save(ctx context.Context, data any) error

	// Update a structure
	Update(ctx context.Context, data any) error

	// UpdateField updates a single field
	UpdateField(ctx context.Context, data any, fieldName string, value any) error

	// Drop a bucket
	Drop(ctx context.Context, data any) error

	// DeleteStruct deletes a structure from the associated bucket
	DeleteStruct(ctx context.Context, data any) error
}

// Init creates the indexes and buckets for a given structure
func (n *node) Init(ctx context.Context, data any) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("init", err)
	}

	v := reflect.ValueOf(data)
	cfg, err := extract(&v)
	if err != nil {
		return wrapError("init", err)
	}

	if err := checkContext(ctx); err != nil {
		return wrapError("init", err)
	}

	return wrapError("init", n.readWriteTx(ctx, func(tx *bolt.Tx) error {
		return n.init(ctx, tx, cfg)
	}))
}

func (n *node) init(ctx context.Context, tx *bolt.Tx, cfg *structConfig) error {
	if err := checkContext(ctx); err != nil {
		return err
	}

	bucket, err := n.createBucketIfNotExists(tx, cfg.Name)
	if err != nil {
		return err
	}

	// save node configuration in the bucket
	_, err = newMeta(bucket, n)
	if err != nil {
		return err
	}

	if err := checkContext(ctx); err != nil {
		return err
	}

	for fieldName, fieldCfg := range cfg.Fields {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if fieldCfg.Index == "" {
			continue
		}
		switch fieldCfg.Index {
		case tagID:
			_, err = index.NewIDIndex(bucket, []byte(indexPrefix+fieldName))
		default:
			_, err = n.index(ctx, bucket, cfg.Name, cfg, fieldName)
		}

		if err != nil {
			return err
		}
		if err := checkContext(ctx); err != nil {
			return err
		}
	}

	return nil
}

func (n *node) ReIndex(ctx context.Context, data any) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("reindex", err)
	}

	ref := reflect.ValueOf(data)

	if !ref.IsValid() || ref.Kind() != reflect.Ptr || ref.Elem().Kind() != reflect.Struct {
		return wrapError("reindex", ErrStructPtrNeeded)
	}

	cfg, err := extract(&ref)
	if err != nil {
		return wrapError("reindex", err)
	}
	if err := checkContext(ctx); err != nil {
		return wrapError("reindex", err)
	}

	return wrapError("reindex", n.readWriteTx(ctx, func(tx *bolt.Tx) error {
		return n.reIndex(ctx, tx, data, cfg)
	}))
}

func (n *node) reIndex(ctx context.Context, tx *bolt.Tx, data interface{}, cfg *structConfig) error {
	if err := checkContext(ctx); err != nil {
		return err
	}

	root := n.withTransaction(tx)
	nodes, err := root.From(cfg.Name).PrefixScan(ctx, indexPrefix)
	if err != nil {
		return err
	}

	if err := checkContext(ctx); err != nil {
		return err
	}

	bucket := root.getBucket(tx, cfg.Name)
	if bucket == nil {
		return ErrNotFound
	}

	// Delete existing index buckets.
	for _, idxNode := range nodes {
		if err := checkContext(ctx); err != nil {
			return err
		}
		buckets := idxNode.Bucket()
		name := buckets[len(buckets)-1]
		err := bucket.DeleteBucket([]byte(name))
		if err != nil {
			return err
		}
		if err := checkContext(ctx); err != nil {
			return err
		}
	}

	if err := checkContext(ctx); err != nil {
		return err
	}

	if err := root.createIndexes(bucket, cfg); err != nil {
		return err
	}

	// Collect the IDs first: updating records while iterating moves the cursor.
	var ids [][]byte
	c := bucket.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if v != nil {
			ids = append(ids, bytes.Clone(k))
		}
	}

	destination := reflect.ValueOf(data).Elem()
	for _, id := range ids {
		if err := checkContext(ctx); err != nil {
			return err
		}

		// Decode into a temporary: codecs can keep fields the record leaves out.
		record := reflect.New(destination.Type())
		if err := n.codec.Unmarshal(bucket.Get(id), record.Interface()); err != nil {
			return err
		}

		if err := checkContext(ctx); err != nil {
			return err
		}
		destination.Set(record.Elem())

		if err := checkContext(ctx); err != nil {
			return err
		}

		err = root.Update(ctx, data)
		if err != nil {
			return err
		}

		if err := checkContext(ctx); err != nil {
			return err
		}
	}

	return nil
}

// Save a structure
func (n *node) Save(ctx context.Context, data any) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("save", err)
	}

	ref := reflect.ValueOf(data)

	if !ref.IsValid() || ref.Kind() != reflect.Ptr || ref.Elem().Kind() != reflect.Struct {
		return wrapError("save", ErrStructPtrNeeded)
	}

	cfg, err := extract(&ref)
	if err != nil {
		return wrapError("save", err)
	}

	if cfg.ID.IsZero {
		if !cfg.ID.IsInteger || !cfg.ID.Increment {
			return wrapError("save", ErrZeroID)
		}
	}

	if err := checkContext(ctx); err != nil {
		return wrapError("save", err)
	}

	return wrapError("save", n.readWriteTx(ctx, func(tx *bolt.Tx) error {
		return n.save(ctx, tx, cfg, data, false)
	}))
}

func (n *node) save(ctx context.Context, tx *bolt.Tx, cfg *structConfig, data interface{}, update bool) error {
	if err := checkContext(ctx); err != nil {
		return err
	}

	bucket, err := n.createBucketIfNotExists(tx, cfg.Name)
	if err != nil {
		return err
	}

	n.writing(tx, cfg.Name)

	// save node configuration in the bucket
	meta, err := newMeta(bucket, n)
	if err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	if cfg.ID.IsZero {
		err = meta.increment(cfg.ID)
		if err != nil {
			return err
		}
	}

	if err := checkContext(ctx); err != nil {
		return err
	}

	id, err := toBytes(cfg.ID.Value.Interface(), n.codec)
	if err != nil {
		return err
	}

	if err := checkContext(ctx); err != nil {
		return err
	}

	// First all numbers that the record gets: an ordered index has several fields.
	for _, fieldCfg := range cfg.Fields {
		if !update && !fieldCfg.IsID && fieldCfg.Increment && fieldCfg.IsInteger && fieldCfg.IsZero {
			err = meta.increment(fieldCfg)
			if err != nil {
				return err
			}
			if err := checkContext(ctx); err != nil {
				return err
			}
		}
	}

	for fieldName, fieldCfg := range cfg.Fields {
		if err := checkContext(ctx); err != nil {
			return err
		}

		if fieldCfg.Index == "" {
			continue
		}

		idx, err := n.index(ctx, bucket, cfg.Name, cfg, fieldName)
		if err != nil {
			return err
		}
		if err := checkContext(ctx); err != nil {
			return err
		}

		if update && fieldCfg.IsZero && !fieldCfg.ForceUpdate {
			continue
		}

		if fieldCfg.IsZero {
			err = idx.RemoveID(ctx, id)
			if err != nil {
				return err
			}
			if err := checkContext(ctx); err != nil {
				return err
			}
			continue
		}

		value, err := fieldCfg.bytesOf(n.codec)
		if err != nil {
			return err
		}

		if err := checkContext(ctx); err != nil {
			return err
		}

		found, err := isIndexed(ctx, idx, value, id)
		if err != nil {
			return err
		}
		if err := checkContext(ctx); err != nil {
			return err
		}

		if found {
			continue
		}

		if _, ok := idx.(*sealedIndex); !ok { // Add of a sealed index replaces the old value
			err = idx.RemoveID(ctx, id)
			if err != nil {
				return err
			}
			if err := checkContext(ctx); err != nil {
				return err
			}
		}

		err = idx.Add(ctx, value, id)
		if err != nil {
			if errors.Is(err, index.ErrAlreadyExists) {
				return ErrAlreadyExists
			}
			return err
		}
		if err := checkContext(ctx); err != nil {
			return err
		}
	}

	if err := n.follow(ctx, bucket, cfg.Name, cfg, id, reflect.Indirect(reflect.ValueOf(data))); err != nil {
		return err
	}

	raw, err := n.codec.Marshal(data)
	if err != nil {
		return err
	}

	if err := checkContext(ctx); err != nil {
		return err
	}

	if err := bucket.Put(id, raw); err != nil {
		return err
	}
	if err := n.changed(bucket, cfg.Name, id); err != nil {
		return err
	}
	if err := stampOrdered(bucket, cfg.Type); err != nil {
		return err
	}
	return checkContext(ctx)
}

// isIndexed reports whether idx already associates value with id.
func isIndexed(ctx context.Context, idx index.Index, value []byte, id []byte) (bool, error) {
	// A list index can hold many IDs for the same value: look the pair up by its
	// key instead of reading them all. Distinct pairs can build the same key when
	// they contain the separator, so the stored ID must match too.
	if u, ok := idx.(uniqueList); ok {
		idx = u.ListIndex
	}
	if list, ok := idx.(*index.ListIndex); ok {
		return bytes.Equal(list.IndexBucket.Get(internal.ListIndexKey(value, id)), id), nil
	}

	if sealed, ok := idx.(*sealedIndex); ok {
		return sealed.holds(value, id)
	}

	saved, err := idx.Get(ctx, value)
	if err != nil {
		return false, err
	}
	return bytes.Equal(saved, id), nil
}

// Update a structure
func (n *node) Update(ctx context.Context, data any) error {
	return wrapError("update", n.update(ctx, data, func(ref *reflect.Value, current *reflect.Value, cfg *structConfig) error {
		numfield := ref.NumField()
		for i := 0; i < numfield; i++ {
			if err := checkContext(ctx); err != nil {
				return err
			}
			f := ref.Field(i)
			if ref.Type().Field(i).PkgPath != "" {
				continue
			}
			zero := reflect.Zero(f.Type()).Interface()
			actual := f.Interface()
			if !reflect.DeepEqual(actual, zero) {
				cf := current.Field(i)
				cf.Set(f)
				idxInfo, ok := cfg.Fields[ref.Type().Field(i).Name]
				if ok {
					idxInfo.Value = &cf
				}
			}
		}
		return nil
	}))
}

// UpdateField updates a single field
func (n *node) UpdateField(ctx context.Context, data any, fieldName string, value any) error {
	return wrapError("update field", n.update(ctx, data, func(ref *reflect.Value, current *reflect.Value, cfg *structConfig) error {
		f := current.FieldByName(fieldName)
		if !f.IsValid() {
			return ErrNotFound
		}
		tf, _ := current.Type().FieldByName(fieldName)
		if tf.PkgPath != "" {
			return ErrNotFound
		}
		v := reflect.ValueOf(value)
		if v.Kind() != f.Kind() {
			return ErrIncompatibleValue
		}
		if err := checkContext(ctx); err != nil {
			return err
		}
		f.Set(v)
		if err := checkContext(ctx); err != nil {
			return err
		}
		idxInfo, ok := cfg.Fields[fieldName]
		if ok {
			idxInfo.Value = &f
			idxInfo.IsZero = isZero(idxInfo.Value)
			idxInfo.ForceUpdate = true
		}
		return nil
	}))
}

func (n *node) update(ctx context.Context, data interface{}, fn func(*reflect.Value, *reflect.Value, *structConfig) error) error {
	if err := checkContext(ctx); err != nil {
		return err
	}

	ref := reflect.ValueOf(data)
	if !ref.IsValid() || ref.Kind() != reflect.Ptr || ref.Elem().Kind() != reflect.Struct {
		return ErrStructPtrNeeded
	}

	cfg, err := extract(&ref)
	if err != nil {
		return err
	}

	if cfg.ID.IsZero {
		return ErrNoID
	}

	if err := checkContext(ctx); err != nil {
		return err
	}

	current := reflect.New(reflect.Indirect(ref).Type())

	return n.readWriteTx(ctx, func(tx *bolt.Tx) error {
		if err := checkContext(ctx); err != nil {
			return err
		}

		err = n.withTransaction(tx).One(ctx, cfg.ID.Name, cfg.ID.Value.Interface(), current.Interface())
		if err != nil {
			return err
		}

		if err := checkContext(ctx); err != nil {
			return err
		}

		ref := reflect.ValueOf(data).Elem()
		cref := current.Elem()
		err = fn(&ref, &cref, cfg)
		if err != nil {
			return err
		}

		if err := checkContext(ctx); err != nil {
			return err
		}

		// What is indexed is what is saved, and not what data has besides the change.
		saved, err := extract(&current)
		if err != nil {
			return err
		}
		saved.Name = cfg.Name
		for name, field := range saved.Fields {
			if given := cfg.Fields[name]; given != nil {
				field.ForceUpdate = given.ForceUpdate
			}
		}
		return n.save(ctx, tx, saved, current.Interface(), true)
	})
}

// Drop a bucket
func (n *node) Drop(ctx context.Context, data any) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("drop", err)
	}

	var bucketName string

	v := reflect.ValueOf(data)
	if v.Kind() != reflect.String {
		info, err := extract(&v)
		if err != nil {
			return wrapError("drop", err)
		}

		bucketName = info.Name
	} else {
		bucketName = v.Interface().(string)
	}

	if err := checkContext(ctx); err != nil {
		return wrapError("drop", err)
	}

	return wrapError("drop", n.readWriteTx(ctx, func(tx *bolt.Tx) error {
		return n.drop(ctx, tx, bucketName)
	}))
}

func (n *node) drop(ctx context.Context, tx *bolt.Tx, bucketName string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}

	if err := n.dropping(tx, bucketName); err != nil {
		return err
	}

	bucket := n.getBucket(tx)
	var err error
	if bucket == nil {
		err = tx.DeleteBucket([]byte(bucketName))
	} else {
		err = bucket.DeleteBucket([]byte(bucketName))
	}
	if err != nil {
		return err
	}
	return checkContext(ctx)
}

// DeleteStruct deletes a structure from the associated bucket
func (n *node) DeleteStruct(ctx context.Context, data any) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("delete struct", err)
	}

	ref := reflect.ValueOf(data)

	if !ref.IsValid() || ref.Kind() != reflect.Ptr || ref.Elem().Kind() != reflect.Struct {
		return wrapError("delete struct", ErrStructPtrNeeded)
	}

	cfg, err := extract(&ref)
	if err != nil {
		return wrapError("delete struct", err)
	}

	if err := checkContext(ctx); err != nil {
		return wrapError("delete struct", err)
	}

	id, err := toBytes(cfg.ID.Value.Interface(), n.codec)
	if err != nil {
		return wrapError("delete struct", err)
	}

	if err := checkContext(ctx); err != nil {
		return wrapError("delete struct", err)
	}

	return wrapError("delete struct", n.readWriteTx(ctx, func(tx *bolt.Tx) error {
		return n.deleteStruct(ctx, tx, cfg, id)
	}))
}

func (n *node) deleteStruct(ctx context.Context, tx *bolt.Tx, cfg *structConfig, id []byte) error {
	if err := checkContext(ctx); err != nil {
		return err
	}

	bucket := n.getBucket(tx, cfg.Name)
	if bucket == nil {
		return ErrNotFound
	}
	n.writing(tx, cfg.Name)

	for fieldName, fieldCfg := range cfg.Fields {
		if err := checkContext(ctx); err != nil {
			return err
		}

		if fieldCfg.Index == "" {
			continue
		}

		idx, err := n.index(ctx, bucket, cfg.Name, cfg, fieldName)
		if err != nil {
			return err
		}
		if err := checkContext(ctx); err != nil {
			return err
		}

		err = idx.RemoveID(ctx, id)
		if err != nil {
			if errors.Is(err, index.ErrNotFound) {
				return ErrNotFound
			}
			return err
		}
		if err := checkContext(ctx); err != nil {
			return err
		}
	}

	if err := checkContext(ctx); err != nil {
		return err
	}

	raw := bucket.Get(id)
	if raw == nil {
		return ErrNotFound
	}

	if err := checkContext(ctx); err != nil {
		return err
	}

	if err := n.follow(ctx, bucket, cfg.Name, cfg, id, reflect.Value{}); err != nil {
		return err
	}
	if err := bucket.Delete(id); err != nil {
		return err
	}
	if err := n.changed(bucket, cfg.Name, id); err != nil {
		return err
	}
	if err := stampOrdered(bucket, cfg.Type); err != nil {
		return err
	}
	return checkContext(ctx)
}
