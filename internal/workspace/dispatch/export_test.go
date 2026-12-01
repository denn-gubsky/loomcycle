package dispatch

// OpStreamsOf is the Op streams the core holds for the attached worker id,
// idle or busy: what a worker opening streams it was never asked for grows.
func OpStreamsOf(d *Dispatcher, id string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if w := d.workers[id]; w != nil {
		return len(w.streams)
	}
	return 0
}

// WorkerIdleStreams is the worker's default and largest idle stream count,
// as the dispatcher assumes them.
func WorkerIdleStreams() (def, max int) { return workerDefaultIdle, workerMaxIdle }

// DeclaresTimeout reports whether the dispatcher derives op's deadline from
// a timeout of its own.
func DeclaresTimeout(op string) bool { _, ok := declaredTimeouts[op]; return ok }
