package storetest

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RunRunVerdicts is the contract of store.RunVerdictStore (RFC JT).
func RunRunVerdicts(t *testing.T, factory Factory) {
	s, cleanup := factory(t)
	defer cleanup()
	ctx := context.Background()
	at := time.Date(2027, 1, 2, 3, 4, 5, 678901000, time.UTC)
	back := store.RunVerdict{RunID: "r_1", Round: 1, Verdict: "sent_back", At: at, RuledBy: "bob", RuledByTenant: "acme"}
	// Held again at the same round, after a restart.
	again := store.RunVerdict{RunID: "r_1", Round: 1, Verdict: "approved", At: at.Add(time.Microsecond)}
	other := store.RunVerdict{RunID: "r_2", Round: 1, Verdict: "expired", At: at}
	changed := back
	changed.Verdict, changed.RuledBy = "approved", "mallory"
	for _, v := range []store.RunVerdict{again, back, other, changed} {
		if err := s.RunVerdictPut(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	// More ids than one statement takes.
	ids := []string{"r_1"}
	for i := range 1200 {
		ids = append(ids, fmt.Sprintf("r_none_%d", i))
	}
	got, err := s.RunVerdictsOf(ctx, append(ids, "r_2"))
	if want := map[string][]store.RunVerdict{"r_1": {back, again}, "r_2": {other}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("RunVerdictsOf = %+v, %v\nwant %+v", got, err, want)
	}
	if got, err := s.RunVerdictsOf(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("RunVerdictsOf of no runs = %v, %v", got, err)
	}
}
