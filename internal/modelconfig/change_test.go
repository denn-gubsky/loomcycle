package modelconfig

import (
	"slices"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

func TestChange_PathsNameTheEntriesThatDiffer(t *testing.T) {
	c := &Change{
		Body:    `{"models":{"kept":{"provider":"a"},"new":{"provider":"a"},"moved":{"provider":"b"}},"provider_priority":["a"],"defaults":{"model":"x"}}`,
		current: store.ModelConfigRow{Body: `{"models":{"kept":{"provider":"a"},"moved":{"provider":"a"}},"tiers":{"low":["kept"]},"defaults":{"model":"x"}}`},
	}
	if got, want := c.Paths(), []string{"models.moved", "models.new", "provider_priority", "tiers.low"}; !slices.Equal(got, want) {
		t.Errorf("paths = %v, want %v", got, want)
	}
}

func TestCallLimiter_SpacesTheCallsOfOneKey(t *testing.T) {
	var l callLimiter
	now := time.Now()
	for _, tc := range []struct {
		key  string
		at   time.Duration
		want bool
	}{{"acme", 0, true}, {"acme", CallInterval - 1, false}, {"beta", 1, true}, {"acme", CallInterval, true}, {"acme", CallInterval + 1, false}} {
		if got := l.allow(tc.key, now.Add(tc.at)); got != tc.want {
			t.Errorf("%s after %s: %v, want %v", tc.key, tc.at, got, tc.want)
		}
	}
	if l.allow("gamma", now.Add(time.Hour)); len(l.last) != 1 {
		t.Errorf("%d old entries are kept", len(l.last)-1)
	}
}
