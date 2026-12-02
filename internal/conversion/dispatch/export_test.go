package dispatch

import "time"

// SetClock makes d read the time from now.
func SetClock(d *Dispatcher, now func() time.Time) {
	d.mu.Lock()
	d.now = now
	d.mu.Unlock()
}

// Held is the slots each tenant's jobs hold.
func Held(d *Dispatcher) map[string]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]int, len(d.held))
	for k, v := range d.held {
		out[k] = v
	}
	return out
}
