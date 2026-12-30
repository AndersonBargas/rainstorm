package rainstorm

import (
	"context"
	"sync"

	bolt "go.etcd.io/bbolt"
)

// together makes one commit of what many ask to write at the same time.
type together struct {
	mu      sync.Mutex
	waiting []*groupedWrite
	running bool
}

type groupedWrite struct {
	ctx  context.Context
	fn   func(*bolt.Tx) error
	done chan groupedResult
}

type groupedResult struct {
	err      error
	panicked any
}

// WriteTogether is WriteTransaction for small writes that many make at the same time.
// Each commit waits for the disk, and commits wait for each other. Writes that come
// while the database is busy share the next commit.
//
// It returns when fn is committed, or failed, so what it wrote is as durable as with
// WriteTransaction. Nobody waits for company: a write that comes alone is committed at
// once, without the delay of bbolt's Batch.
//
// The writes do not affect each other. When one fails or panics, nothing of the shared
// transaction is kept, and each is run again in a transaction of its own. So fn may be
// called more than once: it must only write to the node, and leave no other trace. In
// the shared transaction it can see what the others wrote.
//
// fn runs in another goroutine. A panic in it is given to the caller. It must not end
// the goroutine, as FailNow of a test does.
func (s *DB) WriteTogether(ctx context.Context, fn func(Node) error) error {
	if fn == nil {
		return wrapError("write together", ErrNilParam)
	}
	return s.NativeWriteTogether(ctx, func(tx *bolt.Tx) error {
		n, err := s.transactionNode(tx)
		if err != nil {
			return err
		}
		return fn(n)
	})
}

// NativeWriteTogether is WriteTogether for programs that also write to their own
// buckets. Attach gives the node of the transaction. fn must not commit it or roll it
// back. What NativeDB says about native operations holds here too.
func (s *DB) NativeWriteTogether(ctx context.Context, fn func(*bolt.Tx) error) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("write together", err)
	}
	if fn == nil {
		return wrapError("write together", ErrNilParam)
	}
	w := &groupedWrite{ctx: ctx, fn: fn, done: make(chan groupedResult, 1)}
	g := &s.together
	g.mu.Lock()
	g.waiting = append(g.waiting, w)
	if !g.running {
		g.running = true
		go s.writeGroups()
	}
	g.mu.Unlock()
	r := <-w.done
	if r.panicked != nil {
		panic(r.panicked)
	}
	return wrapError("write together", r.err)
}

func (s *DB) writeGroups() {
	g := &s.together
	for {
		g.mu.Lock()
		if len(g.waiting) == 0 {
			g.running = false
			g.mu.Unlock()
			return
		}
		g.mu.Unlock()

		tx, err := s.bolt.Begin(true) // others come while it waits
		g.mu.Lock()
		group := g.waiting
		g.waiting = nil
		g.mu.Unlock()

		result, refused := groupedResult{err: err}, false
		if err == nil {
			result, refused = writeGroup(tx, group)
		}
		for _, w := range group {
			if refused && len(group) > 1 {
				result = s.writeAlone(w)
			}
			w.done <- result
		}
	}
}

// writeGroup commits the writes in one transaction. refused says that one of them
// failed, and not the commit.
func writeGroup(tx *bolt.Tx, group []*groupedWrite) (_ groupedResult, refused bool) {
	defer func() { _ = tx.Rollback() }() // nothing after a commit
	for _, w := range group {
		if r := w.run(tx); r.err != nil || r.panicked != nil {
			return r, true
		}
	}
	return groupedResult{err: tx.Commit()}, false
}

func (w *groupedWrite) run(tx *bolt.Tx) (r groupedResult) {
	defer func() {
		if p := recover(); p != nil {
			r.panicked = p
		}
	}()
	if err := checkContext(w.ctx); err != nil {
		return groupedResult{err: err}
	}
	if err := w.fn(tx); err != nil {
		return groupedResult{err: err}
	}
	return groupedResult{err: checkContext(w.ctx)}
}

func (s *DB) writeAlone(w *groupedWrite) groupedResult {
	tx, err := s.bolt.Begin(true)
	if err != nil {
		return groupedResult{err: err}
	}
	r, _ := writeGroup(tx, []*groupedWrite{w})
	return r
}
