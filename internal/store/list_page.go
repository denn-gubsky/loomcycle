package store

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// ListPage is how ListSessions and ListEvents read on and how far they count.
type ListPage struct {
	// Cursor, when set, returns the rows after that place in the listing's own
	// order (EncodeSessionCursor, EncodeEventCursor). It is only a place: the
	// filters apply as on the first page. Nothing is counted then, and the
	// offset must be 0.
	Cursor string
	// MaxTotal bounds the count: 0 counts every match, NoTotal none, and n
	// stops at n+1, which says that there are more than n (CapTotal).
	MaxTotal int64
}

const (
	// NoTotal is for a caller that does not use the total.
	NoTotal int64 = -1
	// ListTotalCap is how far the wire listings count.
	ListTotalCap int64 = 10_000
	// MaxListLimit is the largest page of a listing. The stores give one row
	// more when asked, so that a caller can tell whether another page follows.
	MaxListLimit = 500
)

// CapTotal splits a total counted with MaxTotal = ListTotalCap.
func CapTotal(total int64) (shown int64, capped bool) {
	return min(total, ListTotalCap), total > ListTotalCap
}

// CountLimitSQL is the LIMIT that bounds a count, "" for a full one.
func (p ListPage) CountLimitSQL() string {
	if p.MaxTotal <= 0 {
		return ""
	}
	return fmt.Sprintf(" LIMIT %d", p.MaxTotal+1)
}

// Counts reports whether the listing counts its matches at all.
func (p ListPage) Counts() bool { return p.Cursor == "" && p.MaxTotal != NoTotal }

// ErrInvalidListCursor is wrapped by every refusal of a listing cursor.
var ErrInvalidListCursor = errors.New("invalid cursor: pass the next_cursor of an earlier page of the same listing")

// SessionCursor is a place in ListSessions' order: pinned first, then by last
// activity, then by id.
type SessionCursor struct {
	Pinned       bool
	LastActivity time.Time
	ID           string
}

// EncodeSessionCursor renders the place of a row: chat_<0|1>_<16 hex ns>_<id>.
func EncodeSessionCursor(r SessionSummary) string {
	pinned := 0
	if r.Pinned {
		pinned = 1
	}
	return fmt.Sprintf("chat_%d_%016x_%s", pinned, uint64(r.LastActivity.UnixNano()), r.SessionID)
}

// DecodeSessionCursor parses a token from EncodeSessionCursor and refuses
// anything else.
func DecodeSessionCursor(token string) (SessionCursor, error) {
	part := strings.SplitN(token, "_", 4)
	if len(part) != 4 || part[0] != "chat" || (part[1] != "0" && part[1] != "1") || part[3] == "" || len(part[3]) > 256 {
		return SessionCursor{}, ErrInvalidListCursor
	}
	at, err := cursorTime(part[2])
	if err != nil {
		return SessionCursor{}, err
	}
	return SessionCursor{Pinned: part[1] == "1", LastActivity: at, ID: part[3]}, nil
}

// EventCursor is a place in ListEvents' order: newest first, then by seq.
type EventCursor struct {
	Timestamp time.Time
	Seq       int64
}

// EncodeEventCursor renders the place of a row: event_<16 hex ns>_<seq>.
func EncodeEventCursor(e Event) string {
	return fmt.Sprintf("event_%016x_%d", uint64(e.Timestamp.UnixNano()), e.Seq)
}

// DecodeEventCursor parses a token from EncodeEventCursor and refuses anything
// else.
func DecodeEventCursor(token string) (EventCursor, error) {
	part := strings.Split(token, "_")
	if len(part) != 3 || part[0] != "event" {
		return EventCursor{}, ErrInvalidListCursor
	}
	at, err := cursorTime(part[1])
	if err != nil {
		return EventCursor{}, err
	}
	seq, err := strconv.ParseInt(part[2], 10, 64)
	if err != nil {
		return EventCursor{}, ErrInvalidListCursor
	}
	return EventCursor{Timestamp: at, Seq: seq}, nil
}

func cursorTime(hex string) (time.Time, error) {
	ns, err := strconv.ParseUint(hex, 16, 64)
	if err != nil || len(hex) != 16 || ns > math.MaxInt64 {
		return time.Time{}, ErrInvalidListCursor
	}
	return time.Unix(0, int64(ns)), nil
}
