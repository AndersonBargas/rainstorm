package rainstorm

import (
	"context"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

// Ready keeps in memory what its work reads, so that nobody has to wait for it. See
// KeepReady.
type Ready struct {
	s    *DB
	work func(ctx context.Context, tx *bolt.Tx) error
	ctx  context.Context
	stop context.CancelFunc

	// Guarded by readies.mu.
	asked, done uint64          // the reasons to work, and up to which the work is done
	err         error           // of the last work
	ended       chan struct{}   // closed, and made again, each time that done grows
	running     bool            // the goroutine is there
	reads       map[string]bool // the places that the last work read; nil before it, and when it failed: all
	meanwhile   map[string]bool // what was committed since the work that goes on began; nil when none does
}

// readies is what a database keeps ready.
type readies struct {
	mu      sync.Mutex
	all     map[*Ready]bool
	reading map[*bolt.Tx]map[string]bool // what each work that goes on did read
	working atomic.Int32                 // how many go on
	closed  bool
	going   sync.WaitGroup

	// The places that a transaction writes. There is one at a time, and one that is
	// rolled back stays here until the next.
	writer *bolt.Tx
	wrote  map[string]bool
}

// KeepReady does the work now, and again after each commit that changed something that the
// work read, before anybody asks. So the first who asks after the program starts, or after
// a write, finds it done. The work is usually to ask for Kept, and to make Columns of it:
//
//	ready, err := db.KeepReady(func(ctx context.Context, tx rainstorm.Node) error {
//		_, err := tx.Kept(ctx, &User{}, "row", makeRow)
//		return err
//	})
//
// What it read is each bucket whose Kept or Revision it asked for. Other reads do not
// count.
//
// It does not wait for the work, and neither does who writes. The work runs in a
// goroutine, one at a time, in a read transaction that sees the last commit. Several
// commits in the meantime are followed by one work, and it rests for as long as it
// worked. Who reads while it works gets what their own transaction sees, as always: Kept
// waits for who is reading the same bucket already, and never gives a part of it.
//
// If the work fails, it is done again after the next commit that is a reason for it. It
// must not write, begin another transaction, or close the database. Writes through NativeDB are not noticed,
// as in Revision.
func (s *DB) KeepReady(work func(ctx context.Context, tx Node) error) (*Ready, error) {
	if s == nil || work == nil {
		return nil, wrapError("keep ready", ErrNilParam)
	}
	return s.NativeKeepReady(func(ctx context.Context, tx *bolt.Tx) error {
		node, err := s.transactionNode(tx)
		if err != nil {
			return err
		}
		return work(ctx, node)
	})
}

// NativeKeepReady is KeepReady with the transaction of bbolt, for Attach. Only what is
// read through Attach counts.
func (s *DB) NativeKeepReady(work func(ctx context.Context, tx *bolt.Tx) error) (*Ready, error) {
	if s == nil || s.bolt == nil || work == nil {
		return nil, wrapError("keep ready", ErrNilParam)
	}
	r := &Ready{s: s, work: work, ended: make(chan struct{})}
	r.ctx, r.stop = context.WithCancel(context.Background())
	a := &s.ready
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		r.stop()
		return nil, wrapError("keep ready", berrors.ErrDatabaseNotOpen)
	}
	if a.all == nil {
		a.all = map[*Ready]bool{}
	}
	a.all[r] = true
	r.ask()
	return r, nil
}

// Again does the work again, for a reason that is not in the database, such as a new day.
// It does not wait.
func (r *Ready) Again() {
	a := &r.s.ready
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.all[r] {
		r.ask()
	}
}

// Wait waits until the work is done for everything that was committed before, and gives
// the error of the last work. After Stop or Close it gives context.Canceled.
func (r *Ready) Wait(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("wait", err)
	}
	a := &r.s.ready
	a.mu.Lock()
	defer a.mu.Unlock()
	for until := r.asked; r.done < until; {
		ended := r.ended
		a.mu.Unlock()
		var err error
		select {
		case <-ended:
		case <-r.ctx.Done():
			err = r.ctx.Err()
		case <-ctx.Done():
			err = ctx.Err()
		}
		a.mu.Lock()
		if err != nil {
			return wrapError("wait", err)
		}
	}
	return wrapError("wait", r.err)
}

// Stop ends it. It does not wait for a work that goes on, whose context it cancels. What
// is in memory stays there as KeepMemory says.
func (r *Ready) Stop() {
	a := &r.s.ready
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.all, r)
	r.stop()
}

// ask gives a reason to work. Who calls it holds the lock.
func (r *Ready) ask() {
	r.asked++
	if !r.running {
		r.running = true
		r.s.ready.going.Add(1)
		go r.run()
	}
}

func (r *Ready) run() {
	a := &r.s.ready
	defer a.going.Done()
	a.mu.Lock()
	defer a.mu.Unlock()
	for r.done < r.asked && r.ctx.Err() == nil {
		until := r.asked // the transaction begins after this, and so sees all of it
		r.meanwhile = map[string]bool{}
		a.mu.Unlock()
		began := time.Now()
		reads, err := r.once()
		worked := time.Since(began)
		a.mu.Lock()

		if r.reads, r.err = reads, err; err != nil {
			r.reads = nil
		}
		if r.done = until; !r.concerns(r.meanwhile) {
			r.done = r.asked
		}
		r.meanwhile = nil
		close(r.ended)
		r.ended = make(chan struct{})
		a.mu.Unlock()
		select {
		case <-time.After(worked):
		case <-r.ctx.Done():
		}
		a.mu.Lock()
	}
	r.running = false
}

func (r *Ready) once() (reads map[string]bool, err error) {
	a := &r.s.ready
	a.working.Add(1)
	defer a.working.Add(-1)
	err = r.s.bolt.View(func(tx *bolt.Tx) error {
		reads = map[string]bool{}
		a.mu.Lock()
		if a.reading == nil {
			a.reading = map[*bolt.Tx]map[string]bool{}
		}
		a.reading[tx] = reads
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			delete(a.reading, tx)
			a.mu.Unlock()
		}()
		return r.work(r.ctx, tx)
	})
	return reads, err
}

// concerns reports whether the last work read one of the places.
func (r *Ready) concerns(places map[string]bool) bool {
	for place := range places {
		if r.reads == nil || r.reads[place] {
			return true
		}
		for read := range r.reads {
			if strings.HasPrefix(read, place+"\x00") {
				return true // it was in a bucket that was dropped
			}
		}
	}
	return false
}

// read takes note that a transaction asked for a place.
func (a *readies) read(tx *bolt.Tx, place string) {
	if a.working.Load() == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if reads := a.reading[tx]; reads != nil {
		reads[place] = true
	}
}

// write takes note that a transaction changed a place, for when it is committed.
func (a *readies) write(tx *bolt.Tx, place string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.writer != tx {
		wrote := map[string]bool{}
		a.writer, a.wrote = tx, wrote
		tx.OnCommit(func() { a.committed(tx, wrote) })
	}
	a.wrote[place] = true
}

func (a *readies) committed(tx *bolt.Tx, wrote map[string]bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.writer == tx {
		a.writer, a.wrote = nil, nil
	}
	for r := range a.all {
		switch {
		case r.meanwhile != nil: // whether it concerns the work is known when that ends
			maps.Copy(r.meanwhile, wrote)
			r.ask()
		case r.concerns(wrote):
			r.ask()
		}
	}
}

// close stops all of them, and waits.
func (a *readies) close() {
	a.mu.Lock()
	a.closed = true
	for r := range a.all {
		delete(a.all, r)
		r.stop()
	}
	a.mu.Unlock()
	a.going.Wait()
}
