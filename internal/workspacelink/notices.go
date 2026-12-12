package workspacelink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// The runtime's notices on a workspace's _runtime channel (RFC HL §4, plan
// B14). exited and a restarted worker's lost come from the worker over its
// link (the notice call); lost when the row is marked lost from the
// workspace's lifecycle (NoticeLost), and ready when it is back
// (NoticeReady); throttled from the handler itself when
// it refuses an application's publish over a bound. Each is published only
// beside a declaration: a workspace without one has no _runtime channel.

// throttleEvery is how often one channel of a workspace may be reported
// throttled (RFC HL §4: at most once a minute), per replica.
const throttleEvery = time.Minute

// NoticeLost publishes lost on the workspace's _runtime channel: its row was
// marked lost (a compare-and-set, so one replica of several does this). A
// workspace without a declaration has no such channel, and nothing is
// published.
func (h *Handler) NoticeLost(ctx context.Context, row store.WorkspaceRow) error {
	return h.notice(ctx, row, wsspec.LostNotice{Notice: wsspec.NoticeLost})
}

// NoticeReady publishes ready on the workspace's _runtime channel: its row
// went from lost back to ready at its worker's attach (a compare-and-set, so
// one replica of several does this). A workspace without a declaration has
// no such channel, and nothing is published.
func (h *Handler) NoticeReady(ctx context.Context, row store.WorkspaceRow) error {
	return h.notice(ctx, row, wsspec.ReadyNotice{Notice: wsspec.NoticeReady})
}

// notice writes v on row's _runtime channel as the runtime, under the
// channel's bounds.
func (h *Handler) notice(ctx context.Context, row store.WorkspaceRow, v any) error {
	if row.Channels == nil || len(*row.Channels) == 0 {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = h.Writer.Write(ctx, channels.WriteRequest{
		Channel:     wsspec.StoredName(row.ID, wsspec.RuntimeChannel),
		TenantID:    row.TenantID,
		Scope:       store.MemoryScopeTenant,
		Payload:     b,
		ExpiresAt:   expiry(h.clock(), wsspec.RuntimeTTLSeconds),
		PublishedBy: wsspec.PublisherRuntime,
		MaxMessages: wsspec.RuntimeMaxMessages,
	})
	return err
}

func (h *Handler) clock() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// workerNotice publishes a notice the workspace's worker sent: exited or
// lost, never throttled (the core's own). The message is rebuilt from what
// was decoded, so nothing but the notice's own fields reaches the channel.
func (h *Handler) workerNotice(ctx context.Context, row store.WorkspaceRow, c Call) Answer {
	var head struct {
		Notice string `json:"notice"`
	}
	if err := json.Unmarshal(c.Body, &head); err != nil {
		return refusal(http.StatusBadRequest, "invalid_notice", "a notice is a JSON object naming its notice")
	}
	var v any
	switch head.Notice {
	case wsspec.NoticeExited:
		var n wsspec.ExitedNotice
		if err := strictDecode(c.Body, &n); err != nil {
			return refusal(http.StatusBadRequest, "invalid_notice", "exited takes server, exit_code and output_tail")
		}
		if !wsspec.ValidServerName(n.Server) || len(n.OutputTail) > wsspec.MaxNoticeTail {
			return refusal(http.StatusBadRequest, "invalid_notice", fmt.Sprintf("exited names a server srv-<n> and an output_tail of at most %d bytes", wsspec.MaxNoticeTail))
		}
		v = n
	case wsspec.NoticeLost:
		var n wsspec.LostNotice
		if err := strictDecode(c.Body, &n); err != nil {
			return refusal(http.StatusBadRequest, "invalid_notice", "lost takes nothing")
		}
		v = n
	default:
		return refusal(http.StatusBadRequest, "invalid_notice", fmt.Sprintf("a worker sends %s or %s", wsspec.NoticeExited, wsspec.NoticeLost))
	}
	if err := h.notice(ctx, row, v); err != nil {
		return refusal(http.StatusServiceUnavailable, "unavailable", "the runtime could not publish the notice; try again")
	}
	return jsonAnswer(http.StatusAccepted, map[string]string{"notice": head.Notice})
}

// strictDecode decodes one JSON object into v, refusing a field v does not
// have and anything after the object.
func strictDecode(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one value")
	}
	return nil
}

// throttled reports a publish of row's application refused over a bound on
// channel: a throttled notice at most once a minute per channel, counting
// the refusals since the last one. A notice that cannot be written is not
// retried; the next refusal past the minute tries again.
func (h *Handler) throttledNotice(ctx context.Context, row store.WorkspaceRow, channel string) {
	send, dropped := h.throttle.drop(row.ID+"/"+channel, h.clock())
	if !send {
		return
	}
	_ = h.notice(ctx, row, wsspec.ThrottledNotice{Notice: wsspec.NoticeThrottled, Channel: channel, Dropped: dropped})
}

// throttleNotes counts each workspace channel's refused publishes and when
// it was last reported. The zero value is ready to use.
type throttleNotes struct {
	mu sync.Mutex
	m  map[string]throttleNote
}

type throttleNote struct {
	sentAt  time.Time
	dropped int
}

// drop counts one refusal under key and reports whether to send a notice
// now, with the refusals it reports.
func (t *throttleNotes) drop(key string, now time.Time) (bool, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]throttleNote{}
	}
	if len(t.m) >= pruneAbove {
		// Past the minute a key's next refusal sends anyway, so dropping
		// it loses only the count of refusals no notice reported yet.
		for k, n := range t.m {
			if !now.Before(n.sentAt.Add(throttleEvery)) {
				delete(t.m, k)
			}
		}
	}
	n := t.m[key]
	n.dropped++
	if !n.sentAt.IsZero() && now.Before(n.sentAt.Add(throttleEvery)) {
		t.m[key] = n
		return false, 0
	}
	t.m[key] = throttleNote{sentAt: now}
	return true, n.dropped
}
