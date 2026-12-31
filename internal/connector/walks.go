package connector

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Page bounds of a listing of walks.
const (
	DefaultWalksPage = 50
	MaxWalksPage     = 100
)

// ErrInvalidWalkFilter is a listing of walks asked for with a filter no walk
// could match. Transports map it to their bad-request answer.
var ErrInvalidWalkFilter = errors.New("invalid walk filter")

// WalkFilter is the input of ListWalks. A zero field does not filter.
type WalkFilter struct {
	Team string `json:"team,omitempty"`
	// Labels must all be on the walk, each with exactly this value.
	Labels map[string]string `json:"labels,omitempty"`
	// Statuses: a walk in any of them. Empty = every status.
	Statuses []string `json:"statuses,omitempty"`
	// BoardChunkID: the walks started on this Document chunk (`board_chunk_id`
	// of op=run). BoardScope narrows it to the chunk's scope, and is refused
	// without a chunk.
	BoardChunkID string `json:"board_chunk_id,omitempty"`
	BoardScope   string `json:"board_scope,omitempty"`
	// Tenant focuses an admin's listing on one tenant. Ignored for a caller
	// who has a tenant of its own.
	Tenant string `json:"tenant,omitempty"`
	Limit  int    `json:"limit,omitempty"` // 0 = DefaultWalksPage, at most MaxWalksPage
	Cursor string `json:"cursor,omitempty"`
}

// ForStore checks the filter and turns it into the store's, with the page
// size to use. The caller adds the tenant and the user it is confined to.
func (f WalkFilter) ForStore() (store.WalkFilter, int, error) {
	if err := ValidateWalkLabels(f.Labels); err != nil {
		return store.WalkFilter{}, 0, err
	}
	if strings.ContainsFunc(f.BoardChunkID, unicode.IsControl) {
		return store.WalkFilter{}, 0, fmt.Errorf("%w: board_chunk_id is not a chunk id", ErrInvalidWalkFilter)
	}
	switch f.BoardScope {
	case "":
	case "agent", "user", "tenant":
		if f.BoardChunkID == "" {
			return store.WalkFilter{}, 0, fmt.Errorf("%w: board_scope needs a board_chunk_id", ErrInvalidWalkFilter)
		}
	default:
		return store.WalkFilter{}, 0, fmt.Errorf("%w: board_scope must be agent, user or tenant", ErrInvalidWalkFilter)
	}
	out := store.WalkFilter{Team: f.Team, Labels: f.Labels, BoardChunkID: f.BoardChunkID, BoardScope: f.BoardScope}
	for _, v := range f.Statuses {
		if !store.IsRunStatus(store.RunStatus(v)) {
			return store.WalkFilter{}, 0, fmt.Errorf("%w: %q is not a run status", ErrInvalidWalkFilter, v)
		}
		out.Statuses = append(out.Statuses, store.RunStatus(v))
	}
	limit := f.Limit
	if limit == 0 {
		limit = DefaultWalksPage
	}
	if limit < 1 || limit > MaxWalksPage {
		return store.WalkFilter{}, 0, fmt.Errorf("%w: limit must be 1..%d", ErrInvalidWalkFilter, MaxWalksPage)
	}
	if f.Cursor != "" {
		if _, _, err := store.DecodeRunCursor(f.Cursor); err != nil {
			return store.WalkFilter{}, 0, err
		}
	}
	return out, limit, nil
}

// ValidateWalkLabels refuses labels no walk can carry.
func ValidateWalkLabels(labels map[string]string) error {
	if err := runident.ValidateLabels(labels); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidWalkFilter, err)
	}
	return nil
}

// WalkStreamRequest is the input of StreamWalks. A zero field does not filter.
type WalkStreamRequest struct {
	// Labels must all be on the walk, each with exactly this value.
	Labels map[string]string `json:"labels,omitempty"`
	Team   string            `json:"team,omitempty"`
	// WalksOnly sends the walks' own rows and not those of the runs in them.
	WalksOnly bool `json:"walks_only,omitempty"`
	// Tenant focuses an admin's stream on one tenant. Ignored for a caller who
	// has a tenant of its own.
	Tenant string `json:"tenant,omitempty"`
}

// WalkStreamFrame is one thing StreamWalks says; exactly one field is set.
type WalkStreamFrame struct {
	// Open is the first frame: from here on nothing is missed, so list the
	// walks now.
	Open  bool
	Event *RunStateEvent
	// Lost is how many events were dropped here because the reader fell
	// behind: what it knows may be wrong, so list the walks again.
	Lost int64
}

// WalkStreamVisitor is called once per frame. ErrStopStreaming ends the stream
// cleanly; any other error is returned.
type WalkStreamVisitor func(WalkStreamFrame) error

// ParseWalkLabels reads labels written "name:value", as a query string has
// them. The value is everything after the first colon.
func ParseWalkLabels(list []string) (map[string]string, error) {
	var out map[string]string
	for _, l := range list {
		name, value, ok := strings.Cut(l, ":")
		if !ok {
			return nil, fmt.Errorf("%w: a label is written name:value", ErrInvalidWalkFilter)
		}
		if was, dup := out[name]; dup && was != value {
			return nil, fmt.Errorf("%w: a walk has one value for a label, two were given for one name", ErrInvalidWalkFilter)
		}
		if out == nil {
			out = map[string]string{}
		}
		out[name] = value
	}
	return out, nil
}

// WalkTerminal is the end state a team walk reached, read from its result; ""
// while it runs, and when it failed or was cancelled.
func WalkTerminal(result json.RawMessage) string {
	var r struct {
		Terminal string `json:"terminal"`
	}
	if len(result) == 0 || json.Unmarshal(result, &r) != nil {
		return ""
	}
	return r.Terminal
}
