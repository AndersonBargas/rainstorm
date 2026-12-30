package internal

import (
	"bytes"

	bolt "go.etcd.io/bbolt"
)

// Cursor that can be reversed
type Cursor struct {
	C       *bolt.Cursor
	Reverse bool
}

// First element
func (c *Cursor) First() ([]byte, []byte) {
	if c.Reverse {
		return c.C.Last()
	}

	return c.C.First()
}

// Next element
func (c *Cursor) Next() ([]byte, []byte) {
	if c.Reverse {
		return c.C.Prev()
	}

	return c.C.Next()
}

// SeekBefore moves c to the last key lower than bound.
func SeekBefore(c *bolt.Cursor, bound []byte) ([]byte, []byte) {
	if k, _ := c.Seek(bound); k == nil {
		// Every key is lower than bound.
		return c.Last()
	}
	return c.Prev()
}

// SeekLastPrefix moves c to the last key lower than or starting with prefix.
func SeekLastPrefix(c *bolt.Cursor, prefix []byte) ([]byte, []byte) {
	for i := len(prefix) - 1; i >= 0; i-- {
		if prefix[i] != 0xff {
			// The lowest key above every key that starts with prefix.
			bound := append([]byte(nil), prefix[:i+1]...)
			bound[i]++
			return SeekBefore(c, bound)
		}
	}
	return c.Last()
}

// RangeCursor walks the keys between Min and Max, both included. It can be reversed.
type RangeCursor struct {
	C       *bolt.Cursor
	Reverse bool
	Min     []byte
	Max     []byte
}

// First element
func (c *RangeCursor) First() ([]byte, []byte) {
	if !c.Reverse {
		return c.C.Seek(c.Min)
	}

	if k, v := c.C.Seek(c.Max); k != nil && bytes.Equal(k, c.Max) {
		return k, v
	}
	return SeekBefore(c.C, c.Max)
}

// Next element
func (c *RangeCursor) Next() ([]byte, []byte) {
	if c.Reverse {
		return c.C.Prev()
	}

	return c.C.Next()
}

// Continue tells if the loop needs to continue
func (c *RangeCursor) Continue(key []byte) bool {
	if c.Reverse {
		return key != nil && bytes.Compare(key, c.Min) >= 0
	}

	return key != nil && bytes.Compare(key, c.Max) <= 0
}

// PrefixCursor that can be reversed
type PrefixCursor struct {
	C       *bolt.Cursor
	Reverse bool
	Prefix  []byte
}

// First element
func (c *PrefixCursor) First() ([]byte, []byte) {
	if c.Reverse {
		return SeekLastPrefix(c.C, c.Prefix)
	}

	return c.C.Seek(c.Prefix)
}

// Next element
func (c *PrefixCursor) Next() ([]byte, []byte) {
	if c.Reverse {
		return c.C.Prev()
	}

	return c.C.Next()
}

// Continue tells if the loop needs to continue
func (c *PrefixCursor) Continue(val []byte) bool {
	return val != nil && bytes.HasPrefix(val, c.Prefix)
}

// ListIndexKey builds the key under which a list index stores id for value.
func ListIndexKey(value, id []byte) []byte {
	key := make([]byte, 0, len(value)+len("__")+len(id))
	key = append(key, value...)
	key = append(key, "__"...)
	return append(key, id...)
}

// ListIndexValue returns the value of a list index entry, given its key and the
// ID it stores. It reports false for a key that is not an entry, such as the
// nested bucket that tracks the IDs.
//
// The value cannot be found from the key alone, because the value and the ID can
// both contain the separator.
func ListIndexValue(key, id []byte) ([]byte, bool) {
	end := len(key) - len(id) - len("__")
	if id == nil || end < 0 || !bytes.HasSuffix(key, id) || string(key[end:end+2]) != "__" {
		return nil, false
	}
	return key[:end], true
}
