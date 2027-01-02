package snapshot

import (
	"context"
	"encoding/json"
	"fmt"
)

// sizeMeter counts the serialised bytes of an envelope while it is read, so a
// store larger than the cap is refused before it is in memory. The count is
// never more than the envelope's real size (separators and the envelope's own
// fields are not counted): a snapshot that fits is never refused here, and the
// exact check is the one on the finished bytes.
type sizeMeter struct {
	n, max int64
	// stop ends the query being read. Without it, closing a Postgres result
	// early still receives every remaining row.
	stop context.CancelFunc
}

// add counts v as the envelope will carry it.
func (m *sizeMeter) add(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("measure: %w", err)
	}
	return m.addBytes(int64(len(b)))
}

// section counts the parts of the envelope a read just filled, unless the read
// failed (err). Parts are pointers, so they are looked at after the read. One
// left nil is absent from the envelope: not counted.
func (m *sizeMeter) section(err error, parts ...any) error {
	if err != nil {
		return err
	}
	for _, p := range parts {
		b, err := json.Marshal(p)
		if err != nil {
			return fmt.Errorf("snapshot capture: measure: %w", err)
		}
		if string(b) == "null" {
			continue
		}
		if err := m.addBytes(int64(len(b))); err != nil {
			return fmt.Errorf("snapshot capture: %w", err)
		}
	}
	return nil
}

func (m *sizeMeter) addBytes(n int64) error {
	m.n += n
	if m.n <= m.max {
		return nil
	}
	m.stop()
	return &ErrSnapshotTooLarge{SizeBytes: m.n, MaxBytes: m.max, AtLeast: true}
}

// metered is the row check of a bulk read whose rows travel as entry(row).
func metered[R, E any](m *sizeMeter, entry func(R) E) func(R) error {
	return func(r R) error { return m.add(entry(r)) }
}

// entriesOf converts the rows of a bulk read. Never nil: an empty section
// serialises as [], not null.
func entriesOf[R, E any](rows []R, entry func(R) E) []E {
	out := make([]E, 0, len(rows))
	for _, r := range rows {
		out = append(out, entry(r))
	}
	return out
}
