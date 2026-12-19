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

// PendingStreams is the streams of every grant yet to send a first frame.
func PendingStreams(d *Dispatcher) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, c := range d.pending {
		n += c
	}
	return n
}

// MaxPendingPerGrant is the bound on one grant's streams yet to send a
// first frame.
const MaxPendingPerGrant = maxPendingPerGrant

// ApiEngineRefusalFor is the dispatcher's engine check for the app address
// on a worker of engine, serving more than one tenant when shared, with the
// operator's allow_host_engine read from allow.
func ApiEngineRefusalFor(shared bool, engine string, allow func() bool) (ApiAnswer, bool) {
	d := &Dispatcher{}
	d.apiHost.Store(&allow)
	w := &worker{engine: engine}
	w.serves.Shared = shared
	return d.apiEngineRefusal(w)
}
