package connector

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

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
	// Tenant focuses an admin's listing on one tenant. Ignored for a caller
	// who has a tenant of its own.
	Tenant string `json:"tenant,omitempty"`
	Limit  int    `json:"limit,omitempty"` // 0 = DefaultWalksPage, at most MaxWalksPage
	Cursor string `json:"cursor,omitempty"`
}

// ForStore checks the filter and turns it into the store's, with the page
// size to use. The caller adds the tenant and the user it is confined to.
func (f WalkFilter) ForStore() (store.WalkFilter, int, error) {
	if err := runident.ValidateLabels(f.Labels); err != nil {
		return store.WalkFilter{}, 0, fmt.Errorf("%w: %w", ErrInvalidWalkFilter, err)
	}
	out := store.WalkFilter{Team: f.Team, Labels: f.Labels}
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
