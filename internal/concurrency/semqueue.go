package concurrency

// semWaiter is one Semaphore request waiting for a slot. ch is buffered 1; the
// releasing holder sends the slot into it under Semaphore.mu.
type semWaiter struct {
	ch  chan struct{}
	key userKey
	// ticket, reason and pos serve Admit's Position (admit.go). pos is set
	// only for a cluster-mode run polling the shared per-user counter, which
	// has no ch and no place in any queue.
	ticket string
	reason string
	pos    int
	// woken marks a run taking back the slot it lent while it waited for a
	// person (RunSlot.Reclaim), or work beside a run doing so (RunSlot.Hold):
	// counted in Semaphore.woken, not in queued.
	woken bool
}

// semBucket is one (tenant, user)'s waiting requests: its new ones and its
// woken runs, each FIFO. On the bucket's turns the two alternate while both
// wait, so a person who wakes many chats does not hold back their own new runs
// (a schedule of theirs among them), nor the other way round.
type semBucket struct {
	key     userKey
	waiters []*semWaiter // new requests
	woken   []*semWaiter
	newNext bool // the last turn went to a woken run
}

func (b *semBucket) size() int { return len(b.waiters) + len(b.woken) }

// pop takes the waiter the bucket's turn goes to. Caller has checked size > 0.
func (b *semBucket) pop() *semWaiter {
	line := &b.woken
	if len(b.woken) == 0 || (b.newNext && len(b.waiters) > 0) {
		line = &b.waiters
	}
	w := (*line)[0]
	(*line)[0] = nil
	*line = (*line)[1:]
	b.newNext = w.woken
	return w
}

// turnOf is how many of the bucket's turns come before that of its i-th new
// request.
func (b *semBucket) turnOf(i int) int {
	ahead := i + 1
	if b.newNext {
		ahead = i
	}
	return i + min(len(b.woken), ahead)
}

// semQueue holds the Semaphore's Acquire waiters and the runs woken after a
// wait for a person: round-robin across (tenant, user), and see semBucket
// within one. ring holds only non-empty buckets, in the order they
// will be served. It mirrors the lane's laneQueue, for whole runs instead of
// model calls.
type semQueue struct {
	buckets map[userKey]*semBucket
	ring    []*semBucket
	n       int
}

func (q *semQueue) push(w *semWaiter) {
	b := q.buckets[w.key]
	if b == nil {
		if q.buckets == nil {
			q.buckets = map[userKey]*semBucket{}
		}
		b = &semBucket{key: w.key}
		q.buckets[w.key] = b
		// A bucket that just became non-empty joins at the back: it waits one
		// full round, the same as a bucket that was just served.
		q.ring = append(q.ring, b)
	}
	if w.woken {
		b.woken = append(b.woken, w)
	} else {
		b.waiters = append(b.waiters, w)
	}
	q.n++
}

// pop takes the next waiter of the bucket whose turn it is and moves that
// bucket to the back. Caller has checked n > 0.
func (q *semQueue) pop() *semWaiter {
	b := q.ring[0]
	w := b.pop()
	q.ring[0] = nil
	q.ring = q.ring[1:]
	if b.size() == 0 {
		delete(q.buckets, b.key)
	} else {
		q.ring = append(q.ring, b)
	}
	q.n--
	return w
}

// remove drops a waiter that is still queued and reports whether it was. It
// keeps the bucket's place in the ring: a cancel must not cost the bucket's
// other waiters their turn.
func (q *semQueue) remove(w *semWaiter) bool {
	b := q.buckets[w.key]
	if b == nil {
		return false
	}
	line := &b.waiters
	if w.woken {
		line = &b.woken
	}
	for i, x := range *line {
		if x != w {
			continue
		}
		*line = append((*line)[:i], (*line)[i+1:]...)
		q.n--
		if b.size() == 0 {
			delete(q.buckets, w.key)
			for j, rb := range q.ring {
				if rb == b {
					q.ring = append(q.ring[:j], q.ring[j+1:]...)
					break
				}
			}
		}
		return true
	}
	return false
}

// nextWaiter removes and returns the waiter that gets the next free slot, or
// nil when none waits: already-admitted work (Wait, a run taking back the slot a
// lane wait lent) first, then the round-robin queue. Caller holds s.mu.
func (s *Semaphore) nextWaiter() *semWaiter {
	if len(s.admitted) > 0 {
		w := s.admitted[0]
		s.admitted[0] = nil
		s.admitted = s.admitted[1:]
		return w
	}
	if s.queue.n > 0 {
		w := s.queue.pop()
		s.untrack(w)
		return w
	}
	return nil
}

// removeWaiter drops w from whichever queue holds it and reports whether it was
// still queued. Caller holds s.mu.
func (s *Semaphore) removeWaiter(w *semWaiter) bool {
	for i, x := range s.admitted {
		if x == w {
			s.admitted = append(s.admitted[:i], s.admitted[i+1:]...)
			return true
		}
	}
	if s.queue.remove(w) {
		s.untrack(w)
		return true
	}
	return false
}
