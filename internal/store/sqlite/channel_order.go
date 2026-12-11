package sqlite

import "time"

// Channel order: keeps a channel's delivery order equal to commit order, which
// a cursor reader depends on.
//
// A reader's cursor is a (visible_at, id) position, and a read returns only
// what sorts after it, up to visible_at <= the read's clock reading. A writer
// that makes a message readable (publish, release, a hook chain's release)
// stamps visible_at from this process's clock and commits later — after
// waiting for SQLite's write lock, up to busy_timeout. A row that became
// readable in between at a later position (a deferred message falling due,
// another write that won the lock first) let a reader move its cursor past
// the still-uncommitted row, which then committed behind the cursor and was
// never delivered to that reader.
//
// So every such writer holds channelOrder shared from before it reads the
// clock until it has committed, and a read takes its clock reading
// (channelReadBound) under channelOrder exclusive. The read thus waits for the
// writers already stamping to commit, and its query, which starts after,
// sees them; a writer that starts after the reading stamps a later time, so it
// lands ahead of any cursor the read returns.
//
// Writers share the lock, and SQLite admits one writer at a time anyway, so
// writers lose nothing to each other. A read holds the lock only for the
// clock reading, not for its query; it waits for the channel writes already in
// flight in this process, and new channel writes wait for it. One lock per
// store rather than per stream: SQLite already serialises every write in the
// file, so a per-stream lock would buy no write concurrency. This assumes one
// process per database file, the only SQLite deployment loomcycle supports
// (several replicas need Postgres); a second process's writers are not
// ordered by this lock.

// channelReadBound is a channel read's visibility bound, in UnixNano: every
// channel write in flight when it is taken has committed, and every later one
// stamps a time above it. One nanosecond under the clock reading, because a
// later writer's own reading can EQUAL it on a coarse clock, and an equal
// visible_at with a lower id would still sort behind the read's cursor.
func (s *Store) channelReadBound() int64 {
	s.channelOrder.Lock()
	defer s.channelOrder.Unlock()
	return time.Now().UnixNano() - 1
}
