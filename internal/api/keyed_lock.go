package api

import (
	"context"
	"slices"
	"sync"
)

// keyedLocks is a set of reader/writer locks, one per ID. Unlike a striped
// mutex, a lock held for hours never blocks an unrelated ID, and waiting for
// one ends with the caller's context. A lock exists only while it is held or
// waited for. The zero value is ready to use.
type keyedLocks struct {
	mu    sync.Mutex
	locks map[int64]*keyedLock
}

type keyedLock struct {
	readers int
	writer  bool
	waiting []*lockWaiter // served in order, so that readers cannot starve a writer
}

type lockWaiter struct {
	exclusive bool
	ready     chan struct{} // closed once the waiter holds the lock
}

// acquire takes the lock of id, exclusively or shared with other readers.
// Unless wait is set it returns a nil release function when the lock is busy.
func (l *keyedLocks) acquire(ctx context.Context, id int64, exclusive, wait bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release := func() { l.release(id, exclusive) }
	l.mu.Lock()
	k := l.locks[id]
	if k == nil {
		k = &keyedLock{}
		if l.locks == nil {
			l.locks = make(map[int64]*keyedLock)
		}
		l.locks[id] = k
	}
	if len(k.waiting) == 0 && k.take(exclusive) {
		l.mu.Unlock()
		return release, nil
	}
	if !wait {
		l.mu.Unlock()
		return nil, nil
	}
	w := &lockWaiter{exclusive: exclusive, ready: make(chan struct{})}
	k.waiting = append(k.waiting, w)
	l.mu.Unlock()
	select {
	case <-w.ready:
		return release, nil
	case <-ctx.Done():
	}
	l.mu.Lock()
	if i := slices.Index(k.waiting, w); i >= 0 {
		k.waiting = slices.Delete(k.waiting, i, i+1)
		l.settle(id, k) // readers queued behind this writer may go on
		l.mu.Unlock()
	} else {
		l.mu.Unlock()
		release() // the lock was handed over at the same moment
	}
	return nil, ctx.Err()
}

func (k *keyedLock) take(exclusive bool) bool {
	if k.writer || exclusive && k.readers > 0 {
		return false
	}
	if exclusive {
		k.writer = true
	} else {
		k.readers++
	}
	return true
}

func (l *keyedLocks) release(id int64, exclusive bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := l.locks[id]
	if exclusive {
		k.writer = false
	} else {
		k.readers--
	}
	l.settle(id, k)
}

// settle hands a lock to the next waiters, or forgets one nobody uses. The
// caller holds l.mu.
func (l *keyedLocks) settle(id int64, k *keyedLock) {
	for len(k.waiting) > 0 && k.take(k.waiting[0].exclusive) {
		close(k.waiting[0].ready)
		k.waiting = k.waiting[1:]
	}
	if !k.writer && k.readers == 0 && len(k.waiting) == 0 {
		delete(l.locks, id)
	}
}
