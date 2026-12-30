package index

import (
	"bytes"

	"github.com/AndersonBargas/rainstorm/v6/internal"
	bolt "go.etcd.io/bbolt"
)

// listRange walks, in key order, the entries of a list index whose value is
// between min and max, both included.
//
// The key of an entry is its value, "__", and its ID. Keys are therefore not
// sorted by value when one value is the start of another: "a0__1" sorts before
// "a__1", although "a" < "a0". An entry in the range has a key lower than max, or
// a key that starts with "p__", where p is max or the start of it. listRange
// visits only those regions, so the cost does not depend on the entries outside
// of them.
type listRange struct {
	c        *bolt.Cursor
	min, max []byte
	reverse  bool

	// regions are the prefixes "p__" that can hold values in the range.
	regions [][]byte
}

func newListRange(c *bolt.Cursor, min, max []byte, reverse bool) *listRange {
	r := &listRange{c: c, min: min, max: max, reverse: reverse}
	for i := len(max); i > 0 && bytes.Compare(max[:i], min) >= 0; i-- {
		r.regions = append(r.regions, generatePrefix(max[:i]))
	}
	return r
}

// first returns the ID of the first entry, or nil if there is none.
func (r *listRange) first() []byte {
	if !r.reverse {
		return r.settle(r.c.Seek(r.min))
	}

	last := r.max
	for _, region := range r.regions {
		if end := regionEnd(region); bytes.Compare(end, last) > 0 {
			last = end
		}
	}
	return r.settle(internal.SeekBefore(r.c, last))
}

// next returns the ID of the following entry, or nil if there is none.
func (r *listRange) next() []byte {
	return r.settle(r.step())
}

func (r *listRange) step() ([]byte, []byte) {
	if r.reverse {
		return r.c.Prev()
	}
	return r.c.Next()
}

// settle moves from the entry at k to the nearest one in the range.
func (r *listRange) settle(k, id []byte) []byte {
	for k != nil {
		if r.reverse && bytes.Compare(k, r.min) < 0 {
			// A key is never lower than its value.
			return nil
		}

		value, ok := internal.ListIndexValue(k, id)
		switch {
		case !ok:
			k, id = r.step()
		case bytes.Compare(value, r.max) > 0:
			k, id = r.leave(k)
		case bytes.Compare(value, r.min) < 0:
			k, id = r.step()
		default:
			return id
		}
	}
	return nil
}

// leave moves away from k, whose value is above max, to the next region.
func (r *listRange) leave(k []byte) ([]byte, []byte) {
	for _, region := range r.regions {
		if bytes.HasPrefix(k, region) {
			return r.step()
		}
	}

	if r.reverse {
		// k is above max, so the keys lower than max are always left to visit.
		end := r.max
		for _, region := range r.regions {
			if e := regionEnd(region); bytes.Compare(e, k) <= 0 && bytes.Compare(e, end) > 0 {
				end = e
			}
		}
		return internal.SeekBefore(r.c, end)
	}

	var start []byte
	for _, region := range r.regions {
		if bytes.Compare(region, k) > 0 && (start == nil || bytes.Compare(region, start) < 0) {
			start = region
		}
	}
	if start == nil {
		return nil, nil
	}
	return r.c.Seek(start)
}

// regionEnd returns the lowest key above every key of region, which ends in "_".
func regionEnd(region []byte) []byte {
	end := bytes.Clone(region)
	end[len(end)-1]++
	return end
}
