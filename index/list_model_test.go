package index_test

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"

	"github.com/AndersonBargas/rainstorm/v6/index"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// TestListIndexAgainstModel compares every lookup of a list index with a plain
// scan, over values and IDs built to collide with the "__" separator.
func TestListIndexAgainstModel(t *testing.T) {
	ctx := context.Background()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "x.db"), 0600, &bolt.Options{NoSync: true})
	require.NoError(t, err)
	defer db.Close()

	word := func(r *rand.Rand) []byte {
		alphabet := []string{"a", "b", "0", "_", "__", "`", "\xff", "rainstorm"}
		var w []byte
		for n := 1 + r.Intn(3); n > 0; n-- {
			w = append(w, alphabet[r.Intn(len(alphabet))]...)
		}
		return w
	}

	for seed := int64(0); seed < 300; seed++ {
		r := rand.New(rand.NewSource(seed))
		type entry struct{ key, value, id []byte }
		var entries []entry

		require.NoError(t, db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucket(fmt.Appendf(nil, "b%d", seed))
			require.NoError(t, err)
			idx, err := index.NewListIndex(b, []byte("idx"))
			require.NoError(t, err)

			for range 25 {
				e := entry{value: word(r), id: word(r)}
				e.key = slices.Concat(e.value, []byte("__"), e.id)
				if slices.ContainsFunc(entries, func(o entry) bool { return bytes.Equal(o.key, e.key) || bytes.Equal(o.id, e.id) }) ||
					string(e.key) == "rainstorm__ids" {
					continue
				}
				require.NoError(t, idx.Add(ctx, e.value, e.id))
				entries = append(entries, e)
			}
			slices.SortFunc(entries, func(a, b entry) int { return bytes.Compare(a.key, b.key) })

			check := func(what string, match func(v []byte) bool, get func(*index.Options) ([][]byte, error)) {
				for _, reverse := range []bool{false, true} {
					var want []string
					for _, e := range entries {
						if match(e.value) {
							want = append(want, string(e.id))
						}
					}
					if reverse {
						slices.Reverse(want)
					}
					for _, page := range [][2]int{{0, -1}, {1, 2}} {
						expected := want[min(page[0], len(want)):]
						if page[1] >= 0 {
							expected = expected[:min(page[1], len(expected))]
						}
						ids, err := get(&index.Options{Skip: page[0], Limit: page[1], Reverse: reverse})
						require.NoError(t, err)
						require.Len(t, ids, len(expected), "seed %d %s reverse=%t page=%v", seed, what, reverse, page)
						for i, id := range ids {
							require.Equal(t, expected[i], string(id), "seed %d %s reverse=%t", seed, what, reverse)
						}
					}
				}
			}

			for range 25 {
				lo, hi := word(r), word(r)
				check(fmt.Sprintf("range %q %q", lo, hi),
					func(v []byte) bool { return bytes.Compare(v, lo) >= 0 && bytes.Compare(v, hi) <= 0 },
					func(o *index.Options) ([][]byte, error) { return idx.Range(ctx, lo, hi, o) })
				check(fmt.Sprintf("all %q", lo),
					func(v []byte) bool { return bytes.Equal(v, lo) },
					func(o *index.Options) ([][]byte, error) { return idx.All(ctx, lo, o) })
				check(fmt.Sprintf("prefix %q", lo),
					func(v []byte) bool { return bytes.HasPrefix(v, lo) },
					func(o *index.Options) ([][]byte, error) { return idx.Prefix(ctx, lo, o) })
			}
			check("everything", func([]byte) bool { return true },
				func(o *index.Options) ([][]byte, error) { return idx.Prefix(ctx, nil, o) })

			// Removing a value leaves the others, and forgets its IDs.
			gone := entries[0].value
			require.NoError(t, idx.Remove(ctx, gone))
			for _, e := range entries {
				saved, err := idx.IDs.Get(ctx, e.id)
				require.NoError(t, err)
				require.Equal(t, bytes.Equal(e.value, gone), saved == nil)
			}
			return nil
		}))
	}
}
