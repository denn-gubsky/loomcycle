package workspacelink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// LinkStore is what the handler reads and acks a workspace's channels with:
// under the workspace's own subscriber, never the shared cursor.
type LinkStore interface {
	ChannelReadAs(ctx context.Context, key store.ChannelCursorKey, fromCursor string, limit int) ([]store.ChannelMessage, string, error)
	ChannelCommittedCursorAs(ctx context.Context, key store.ChannelCursorKey) (string, error)
	ChannelAckAs(ctx context.Context, key store.ChannelCursorKey, cursor string) error
}

// Call is one call of a workspace's application on its link (RFC HL §3).
type Call struct {
	// Name is one of the wsspec.LinkCall names.
	Name    string
	Channel string
	Body    []byte
	Wait    time.Duration
	Limit   int
	Cursor  string
}

// Answer is a call's answer: an HTTP status, a JSON body and, with 429, the
// seconds to wait.
type Answer struct {
	Status     int
	Body       []byte
	RetryAfter int
}

// Handler performs the calls a linked workspace's applications make, against
// the workspace's declaration (RFC HL §2, §3, plan B9, B10). It is the only
// thing that writes a workspace's channel for its application, and it writes
// through the channel writer as every other writer does.
//
// Every call is decided from the workspace's row, which the caller read from
// the store for the worker that carried the call: the handler names only that
// workspace's channels, in its tenant.
type Handler struct {
	Store  LinkStore
	Writer channels.Writer
	// Bus wakes a waiting read when the agent publishes; nil polls nothing
	// and a read answers what is there at once.
	Bus *channels.Bus
	// WakesPerMinute is channel_listen.max_wakes_per_minute: the waking
	// publishes a workspace's applications may make each minute.
	WakesPerMinute int
	// Rate counts each channel's max_per_minute; Wakes the waking
	// publishes. Per replica (plan §6).
	Rate  *RateGate
	Wakes *RateGate
	// Check is a further check of a message an application publishes, run
	// after the declaration's own: SurfaceCheck holds a FluidUI surface's
	// events to its tree (RFC HM §5). nil checks nothing more. An error
	// wrapping ErrCheckUnavailable answers 503, any other 422.
	Check func(ctx context.Context, row store.WorkspaceRow, channel string, body []byte) error
	// Now is the clock a message's expiry is set from, and the throttled
	// notices' minute; nil is time.Now.
	Now func() time.Time
	// throttle is when each channel was last reported throttled.
	throttle throttleNotes
}

// NewHandler returns a handler with its gates on the wall clock.
func NewHandler(st LinkStore, w channels.Writer, bus *channels.Bus, wakesPerMinute int) *Handler {
	return &Handler{Store: st, Writer: w, Bus: bus, WakesPerMinute: wakesPerMinute, Rate: NewRateGate(nil), Wakes: NewRateGate(nil)}
}

// Serve performs call for the workspace of row.
func (h *Handler) Serve(ctx context.Context, row store.WorkspaceRow, c Call) Answer {
	if c.Name == wsspec.LinkCallUpdate {
		return h.update(ctx, row, c)
	}
	if row.Channels == nil || len(*row.Channels) == 0 {
		return refusal(http.StatusForbidden, "not_linked", "the workspace declares no channels")
	}
	decl := *row.Channels
	switch c.Name {
	case wsspec.LinkCallPublish:
		return h.publish(ctx, row, decl, c)
	case wsspec.LinkCallRead:
		return h.read(ctx, row, decl, c)
	case wsspec.LinkCallAck:
		return h.ack(ctx, row, decl, c)
	case wsspec.LinkCallChannels:
		return jsonAnswer(http.StatusOK, map[string]any{"channels": decl})
	case wsspec.LinkCallNotice:
		return h.workerNotice(ctx, row, c)
	}
	return refusal(http.StatusNotFound, "unknown_call", fmt.Sprintf("the link takes %s, %s, %s and %s",
		wsspec.LinkCallPublish, wsspec.LinkCallRead, wsspec.LinkCallAck, wsspec.LinkCallChannels))
}

// update maps a post to the workspace's update address onto its update
// channel (RFC HL D9, plan B12): a publish there, with every check a publish
// has, when the workspace declares it from: app. Otherwise not_declared,
// which the worker takes as "queue it for await, as before the link": a
// workspace with no declaration, or one without that channel, keeps the
// update address it had.
func (h *Handler) update(ctx context.Context, row store.WorkspaceRow, c Call) Answer {
	if row.Channels != nil {
		if ch, ok := (*row.Channels)[wsspec.UpdateChannel]; ok && ch.From == store.WorkspaceChannelFromApp {
			return h.publish(ctx, row, *row.Channels, Call{Name: wsspec.LinkCallPublish, Channel: wsspec.UpdateChannel, Body: c.Body})
		}
	}
	return refusal(http.StatusForbidden, "not_declared", fmt.Sprintf("the workspace declares no from: app channel %q", wsspec.UpdateChannel))
}

// declared is channel c of decl when it is declared in direction from.
func declared(decl store.WorkspaceChannels, name, from string) (store.WorkspaceChannel, *Answer) {
	ch, ok := decl[name]
	if !ok {
		a := refusal(http.StatusForbidden, "not_declared", fmt.Sprintf("the workspace declares no channel %q", name))
		return ch, &a
	}
	if ch.From != from {
		a := refusal(http.StatusForbidden, "wrong_direction", fmt.Sprintf("channel %q is from: %s; the application may not %s it", name, ch.From, verb(from)))
		return ch, &a
	}
	return ch, nil
}

func verb(from string) string {
	if from == store.WorkspaceChannelFromApp {
		return "publish on"
	}
	return "read"
}

// publish checks a message in the plan's order (B10) and writes it.
func (h *Handler) publish(ctx context.Context, row store.WorkspaceRow, decl store.WorkspaceChannels, c Call) Answer {
	ch, refused := declared(decl, c.Channel, store.WorkspaceChannelFromApp)
	if refused != nil {
		return *refused
	}
	if err := ValidateMessage(ch, c.Body); err != nil {
		if errors.Is(err, ErrTooLarge) {
			return refusal(http.StatusRequestEntityTooLarge, "too_large", err.Error())
		}
		return refusal(http.StatusUnprocessableEntity, "invalid_message", err.Error())
	}
	if h.Check != nil {
		if err := h.Check(ctx, row, c.Channel, c.Body); err != nil {
			if errors.Is(err, ErrCheckUnavailable) {
				return refusal(http.StatusServiceUnavailable, "unavailable", "the runtime could not check the message; try again")
			}
			if errors.Is(err, ErrSurfaceOwned) {
				return refusal(http.StatusForbidden, "surface_owned", err.Error())
			}
			return refusal(http.StatusUnprocessableEntity, "invalid_event", err.Error())
		}
	}
	return h.gateAndWrite(ctx, row, ch, c.Channel, c.Body, wsspec.PublisherApp, SurfacePerson{}, nil)
}

// PublishPerson publishes the person's own event or bound input on a
// workspace's surface channel, for the core's FluidUI intake (RFC HM
// Amendment 1): the page posted it through the exposure route, which
// authenticated subject, and the intake checked it against the surface's
// tree. It is held to the channel's declaration and the link's bounds as an
// application's publish is, and published as wsspec.PersonPublisher(subject),
// a publisher no principal can carry, so a listener's delivery names the
// person.
func (h *Handler) PublishPerson(ctx context.Context, row store.WorkspaceRow, channel string, body []byte, subject string) Answer {
	return h.PublishPersonAfter(ctx, row, channel, body, subject, nil)
}

// BeforeWrite runs once a surface's message has passed every check and gate
// (declaration, size, schema, the person's bounds, the channel's rate, the
// wake bound) and just before it is written: the intake applies the event's
// prepared reaction there (RFC HM Amendment 3), so a refused or throttled
// event never moves the surface's tree, and checks an exclusive or claimed
// gesture against the stored tree by compare-and-set (RFC IH §6.7). When it
// reports refused, its answer is the publish's and nothing is written.
type BeforeWrite func(context.Context) (refusal Answer, refused bool)

// PublishPersonAfter is PublishPerson with beforeWrite (BeforeWrite). A nil
// beforeWrite is PublishPerson.
func (h *Handler) PublishPersonAfter(ctx context.Context, row store.WorkspaceRow, channel string, body []byte, subject string, beforeWrite BeforeWrite) Answer {
	return h.publishForSurface(ctx, row, channel, body, wsspec.PersonPublisher(subject), SurfacePerson{}, beforeWrite)
}

// PublishComponent publishes an event a custom component of the surface
// emitted on the page of the person subject (RFC HM Amendment 3), checked
// by the intake against the component's node. It is held as PublishPerson
// is, and published as wsspec.ComponentPublisher(subject): the agent's code
// may emit with no gesture of the person's, so a listener's delivery says
// component, never person.
func (h *Handler) PublishComponent(ctx context.Context, row store.WorkspaceRow, channel string, body []byte, subject string) Answer {
	return h.publishForSurface(ctx, row, channel, body, wsspec.ComponentPublisher(subject), SurfacePerson{}, nil)
}

// publishForSurface is the core's own publish on a surface's channel, under
// one of its reserved publishers.
func (h *Handler) publishForSurface(ctx context.Context, row store.WorkspaceRow, channel string, body []byte, publisher string, person SurfacePerson, beforeWrite BeforeWrite) Answer {
	if row.Channels == nil || len(*row.Channels) == 0 {
		return refusal(http.StatusForbidden, "not_linked", "the workspace declares no channels")
	}
	ch, refused := declared(*row.Channels, channel, store.WorkspaceChannelFromApp)
	if refused != nil {
		return *refused
	}
	if err := ValidateMessage(ch, body); err != nil {
		if errors.Is(err, ErrTooLarge) {
			return refusal(http.StatusRequestEntityTooLarge, "too_large", err.Error())
		}
		return refusal(http.StatusUnprocessableEntity, "invalid_message", err.Error())
	}
	return h.gateAndWrite(ctx, row, ch, channel, body, publisher, person, beforeWrite)
}

// gateAndWrite applies the channel's rate and the workspace's wake bound to
// a checked message, runs beforeWrite (if any) once both let it through,
// then writes it under publisher.
func (h *Handler) gateAndWrite(ctx context.Context, row store.WorkspaceRow, ch store.WorkspaceChannel, channel string, body []byte, publisher string, person SurfacePerson, beforeWrite BeforeWrite) Answer {
	c := Call{Channel: channel, Body: body}
	// A person of a shared surface is held to their own bounds first (RFC
	// IH §6.9), so one person over theirs spends none of the surface's or
	// the run's, and the others are not refused for it.
	if a, refused := h.personGate(person, row, ch.Wake); refused {
		return a
	}
	// A call refused by the wake bound has already been counted against
	// the channel's rate: the cheaper check first, at the price of a
	// refused call costing one of the channel's publishes that minute.
	// The channel's declared rate bounds everyone together, and a shared
	// surface's members take at most their share of it, counted in the
	// same window, so the owner keeps a reserve and the total never passes
	// max_per_minute.
	if ok, wait := h.Rate.AllowShare(row.ID+"/"+c.Channel, ch.MaxPerMinute, membersShare(ch.MaxPerMinute), person.isMember()); !ok {
		h.throttledNotice(ctx, row, c.Channel)
		return throttled(wait, fmt.Sprintf("channel %q takes %d publishes a minute", c.Channel, ch.MaxPerMinute))
	}
	if ch.Wake {
		// The run's bound is the ceiling for everyone together (RFC IH
		// D20), and a shared surface's members take at most their share of
		// it, counted in the same window, so the owner keeps a reserve.
		if ok, wait := h.Wakes.AllowShare(row.ID, h.WakesPerMinute, membersShare(h.WakesPerMinute), person.isMember()); !ok {
			h.throttledNotice(ctx, row, c.Channel)
			return throttled(wait, fmt.Sprintf("the workspace's waking channels take %d publishes a minute (channel_listen.max_wakes_per_minute)", h.WakesPerMinute))
		}
	}
	if beforeWrite != nil {
		if a, refused := beforeWrite(ctx); refused {
			return a
		}
	}
	res, err := h.Writer.Write(ctx, channels.WriteRequest{
		Channel:  wsspec.StoredName(row.ID, c.Channel),
		TenantID: row.TenantID,
		Scope:    store.MemoryScopeTenant,
		Payload:  json.RawMessage(c.Body),
		// Bounds the declaration wrote in at its defaults; a stored zero
		// (none) is the store's default.
		ExpiresAt:   expiry(h.clock(), ch.TTLSeconds),
		PublishedBy: publisher,
		MaxMessages: ch.MaxMessages,
		Origin:      person.origin(),
	})
	if err != nil {
		return refusal(http.StatusServiceUnavailable, "unavailable", "the runtime could not publish the message; try again")
	}
	return jsonAnswer(http.StatusAccepted, map[string]any{"id": res.Message.ID})
}

func expiry(now time.Time, ttlS int) time.Time {
	if ttlS <= 0 {
		return time.Time{}
	}
	return now.Add(time.Duration(ttlS) * time.Second)
}

// linkMessage is one message a read answers.
type linkMessage struct {
	ID          string          `json:"id"`
	Payload     json.RawMessage `json:"payload"`
	PublishedAt time.Time       `json:"published_at"`
}

// read answers the messages of a from: agent channel after the workspace's
// cursor (or c.Cursor), waiting up to c.Wait for one. It does not advance
// the cursor: ack does (plan B9).
func (h *Handler) read(ctx context.Context, row store.WorkspaceRow, decl store.WorkspaceChannels, c Call) Answer {
	if _, refused := declared(decl, c.Channel, store.WorkspaceChannelFromAgent); refused != nil {
		return *refused
	}
	if c.Wait < 0 || c.Wait > wsspec.MaxLinkWaitMS*time.Millisecond || c.Limit < 0 || c.Limit > wsspec.MaxLinkReadLimit {
		return refusal(http.StatusBadRequest, "invalid", fmt.Sprintf("wait_s is at most %d and limit from 1 to %d", wsspec.MaxLinkWaitMS/1000, wsspec.MaxLinkReadLimit))
	}
	limit := c.Limit
	if limit == 0 {
		limit = wsspec.MaxLinkReadLimit
	}
	if _, _, _, err := store.DecodeChannelCursor(c.Cursor); err != nil {
		return refusal(http.StatusBadRequest, "invalid_cursor", "the cursor is not one a read answered")
	}
	key := linkKey(row, c.Channel)
	// Registered before the first read, so a publish between the read
	// and the wait still wakes it (channels.Bus.Register).
	var waker chan struct{}
	if h.Bus != nil && c.Wait > 0 {
		waker = h.Bus.Register(key.Channel)
		defer func() { h.Bus.Unregister(key.Channel, waker) }()
	}
	timer := time.NewTimer(c.Wait)
	defer timer.Stop()
	for {
		from := c.Cursor
		if from == "" {
			cur, err := h.Store.ChannelCommittedCursorAs(ctx, key)
			if err != nil {
				return refusal(http.StatusServiceUnavailable, "unavailable", "the runtime could not read the channel; try again")
			}
			from = cur
		}
		msgs, next, err := h.Store.ChannelReadAs(ctx, key, from, limit)
		if err != nil {
			return refusal(http.StatusServiceUnavailable, "unavailable", "the runtime could not read the channel; try again")
		}
		if len(msgs) > 0 || waker == nil {
			return readAnswer(msgs, next, from)
		}
		select {
		case <-waker:
			// The bus fires a waker once; register again for the next.
			h.Bus.Unregister(key.Channel, waker)
			waker = h.Bus.Register(key.Channel)
		case <-timer.C:
			return readAnswer(nil, "", from)
		case <-ctx.Done():
			return readAnswer(nil, "", from)
		}
	}
}

// readAnswer is a read's answer: the messages that fit in the answer's bound
// and the cursor after the last of them (from when there are none, so an
// ack of it is harmless).
//
// The bound is on the answer as encoded, which is what reaches the
// application: each message is encoded on its own, with no HTML escaping
// (json.Marshal turns each <, > and & of a payload into six bytes, so a
// bound on the raw payloads let an answer grow to several times it). The
// first message is always answered: a channel's message is at most 64 KiB,
// well under the bound.
func readAnswer(msgs []store.ChannelMessage, next, from string) Answer {
	parts := make([][]byte, 0, len(msgs))
	size := 0
	for _, m := range msgs {
		b, err := encodeNoEscape(linkMessage{ID: m.ID, Payload: m.Payload, PublishedAt: m.PublishedAt})
		if err != nil {
			return refusal(http.StatusInternalServerError, "failed", "a message could not be encoded")
		}
		if len(parts) > 0 && size+len(b)+1 > maxMessagesBytes {
			// Cut: the cursor is after the last message answered, so
			// the rest is read again.
			prev := msgs[len(parts)-1]
			next = store.EncodeChannelCursor(prev.VisibleAt, prev.ID)
			break
		}
		parts = append(parts, b)
		size += len(b) + 1
	}
	if len(parts) == 0 {
		next = from
	}
	cursor, err := encodeNoEscape(next)
	if err != nil {
		return refusal(http.StatusInternalServerError, "failed", "the cursor could not be encoded")
	}
	// The keys in the order the map-encoded answer had: cursor first.
	body := make([]byte, 0, size+len(cursor)+32)
	body = append(body, `{"cursor":`...)
	body = append(body, cursor...)
	body = append(body, `,"messages":[`...)
	body = append(body, bytes.Join(parts, []byte(","))...)
	body = append(body, `]}`...)
	return Answer{Status: http.StatusOK, Body: body}
}

// maxMessagesBytes is what the messages of one answer may take, leaving the
// envelope and the cursor room under wsspec.MaxLinkAnswerBytes.
const maxMessagesBytes = wsspec.MaxLinkAnswerBytes - 1024

// encodeNoEscape is json.Marshal without HTML escaping.
func encodeNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ack commits the workspace's cursor on a from: agent channel.
func (h *Handler) ack(ctx context.Context, row store.WorkspaceRow, decl store.WorkspaceChannels, c Call) Answer {
	if _, refused := declared(decl, c.Channel, store.WorkspaceChannelFromAgent); refused != nil {
		return *refused
	}
	if c.Cursor == "" {
		return refusal(http.StatusBadRequest, "invalid_cursor", `ack takes {"cursor": "<the cursor a read answered>"}`)
	}
	if _, _, _, err := store.DecodeChannelCursor(c.Cursor); err != nil {
		return refusal(http.StatusBadRequest, "invalid_cursor", "the cursor is not one a read answered")
	}
	err := h.Store.ChannelAckAs(ctx, linkKey(row, c.Channel), c.Cursor)
	if errors.Is(err, store.ErrChannelCursorRegression) {
		return refusal(http.StatusConflict, "cursor_regression", "the cursor is older than the one already acked")
	}
	if err != nil {
		return refusal(http.StatusServiceUnavailable, "unavailable", "the runtime could not ack the cursor; try again")
	}
	return jsonAnswer(http.StatusOK, map[string]any{"cursor": c.Cursor})
}

// linkKey is the cursor key of channel name of row's workspace: its stored
// name, in the tenant scope, under the workspace's own subscriber.
func linkKey(row store.WorkspaceRow, name string) store.ChannelCursorKey {
	return store.ChannelCursorKey{
		TenantID:   row.TenantID,
		Channel:    wsspec.StoredName(row.ID, name),
		Scope:      store.MemoryScopeTenant,
		Subscriber: wsspec.LinkSubscriber(row.ID),
	}
}

func throttled(wait time.Duration, detail string) Answer {
	a := refusal(http.StatusTooManyRequests, "rate_limited", detail)
	a.RetryAfter = RetryAfterSeconds(wait)
	return a
}

// Refusal is the link's own refusal answer, {error, detail}: a BeforeWrite
// answers with it.
func Refusal(status int, class, detail string) Answer { return refusal(status, class, detail) }

func refusal(status int, class, detail string) Answer {
	return jsonAnswer(status, map[string]string{"error": class, "detail": detail})
}

func jsonAnswer(status int, v any) Answer {
	b, err := json.Marshal(v)
	if err != nil {
		return Answer{Status: http.StatusInternalServerError, Body: []byte(`{"error":"failed","detail":"the answer could not be encoded"}`)}
	}
	return Answer{Status: status, Body: b}
}
