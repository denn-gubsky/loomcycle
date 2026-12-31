package retention

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

type fakeEstimate struct {
	rows int64
	err  error
}

func (f fakeEstimate) EventsEstimate(context.Context) (int64, error) { return f.rows, f.err }

func TestCheckEventsSize_WarnsOnlyPastTheBound(t *testing.T) {
	for name, c := range map[string]struct {
		est    fakeEstimate
		pruned bool
		want   string // "" = silent
	}{
		"at the bound":            {fakeEstimate{rows: eventsWarnRows}, false, ""},
		"past it, nothing prunes": {fakeEstimate{rows: eventsWarnRows + 1}, false, "retention.chats.mode"},
		"past it, chats pruned":   {fakeEstimate{rows: eventsWarnRows + 1}, true, "retention.chats.max_age"},
		"unreadable":              {fakeEstimate{err: errors.New("boom")}, false, "boom"},
	} {
		var logs bytes.Buffer
		checkEventsSize(context.Background(), c.est, c.pruned, slog.New(slog.NewTextHandler(&logs, nil)))
		if got := logs.String(); (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: logged %q, want %q", name, got, c.want)
		}
	}
}
