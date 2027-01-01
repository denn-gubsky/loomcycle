package coord

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// PostgresBackplane implements Backplane via Postgres LISTEN/NOTIFY.
//
// Architecture:
//
//   - Publish acquires a connection from the *pgxpool.Pool and issues
//     `SELECT pg_notify($1, $2)`. The envelope is `{"r":"<replica>","p":"<b64>"}`.
//
//   - All subscriptions share ONE dedicated connection, which runs a
//     LISTEN per topic and is dialled at the first Subscribe — NOT taken
//     from the pool: it stays blocked in WaitForNotification, and holding
//     a pooled connection out of the pool indefinitely would starve
//     everyone else. Each subscriber has its own buffer, so a slow one
//     loses only its own events.
//
//   - Self-message filter: Postgres delivers your own NOTIFYs back to
//     you on the same connection. The receive goroutine drops events
//     whose envelope.r matches the publisher replica_id.
//
//   - Reconnect: when the connection drops, it is dialled again with
//     exponential backoff (500ms → 30s, ±20% jitter, back to 500ms after
//     a healthy minute) and every topic is listened to again. Events sent
//     in between are lost for every topic, so each subscriber then gets an
//     Event with Resync set. A subscriber whose buffer overflowed gets one
//     too.
//
//   - Payload cap: enforced at Publish (returns ErrPayloadTooLarge).
//     Receive-side does NOT validate — a malformed/oversize NOTIFY
//     payload from a buggy peer is logged and dropped.
//
//   - Topic validation: every Publish/Subscribe checks the topic
//     starts with TopicPrefix ("loomcycle.") and contains no shell-
//     unsafe characters. pgx parameter-substitutes pg_notify args so
//     SQL injection isn't the concern here; the concern is collision
//     with other LISTEN/NOTIFY consumers on the same database.
type PostgresBackplane struct {
	pool      *pgxpool.Pool
	dsn       string
	replicaID string

	mu     sync.Mutex
	closed bool
	subs   map[uint64]*backplaneSub
	nextID uint64
	// topicsChanged is set when a subscription was added, and cleared by the
	// listener when it reads the topics. interrupt ends the listener's current
	// wait so that it reads them; nil while it is not waiting.
	topicsChanged bool
	interrupt     context.CancelFunc

	// The listener's lifetime: started by the first Subscribe, ended by Close.
	listenCtx    context.Context
	listenCancel context.CancelFunc
	started      bool
	wg           sync.WaitGroup

	// listenOnce replaces listenSession in tests; nil = listenSession.
	listenOnce func(ctx context.Context, up func()) error
	// retryResync is how long a resync a full buffer had no room for waits
	// before it is tried again. Only tests change it.
	retryResync time.Duration
}

// backplaneSub is one Subscribe call. Every field but the first is guarded by
// PostgresBackplane.mu, under which out is sent to and closed.
type backplaneSub struct {
	topic string
	out   chan Event
	// resync: events were lost and the subscriber has not been told, its
	// buffer being full.
	resync bool
	stop   func() bool // detaches the subscription from its ctx
}

const (
	listenBackoffMin = 500 * time.Millisecond
	listenBackoffMax = 30 * time.Second
	// listenHealthyAfter is how long a session must have lasted for the next
	// drop to start the backoff again.
	listenHealthyAfter = time.Minute
	// listenCheckEvery is how long the connection may be silent before a query
	// checks it: a peer that vanished without closing it would otherwise leave
	// every topic of this replica deaf until the kernel gives up.
	listenCheckEvery = 30 * time.Second
	listenIOTimeout  = 10 * time.Second
)

// PostgresBackplaneConfig is the constructor input.
type PostgresBackplaneConfig struct {
	// Pool is the shared pgxpool used for Publish. Required.
	Pool *pgxpool.Pool

	// DSN is the Postgres connection string used for Subscribe's
	// dedicated connection. Required — pgxpool does not expose the
	// original DSN, so the caller passes it in alongside the pool.
	DSN string

	// ReplicaID is this replica's identity. Used in the envelope
	// header and the self-message filter. Required.
	ReplicaID string
}

// NewPostgresBackplane validates the config and returns a ready-to-use
// backplane. Does not dial — connections are opened lazily by
// Publish / Subscribe.
func NewPostgresBackplane(cfg PostgresBackplaneConfig) (*PostgresBackplane, error) {
	if cfg.Pool == nil {
		return nil, errors.New("coord: pgxpool is required")
	}
	if cfg.DSN == "" {
		return nil, errors.New("coord: DSN is required for Subscribe")
	}
	if err := ValidateReplicaID(cfg.ReplicaID); err != nil {
		return nil, err
	}
	return newPostgresBackplane(cfg), nil
}

func newPostgresBackplane(cfg PostgresBackplaneConfig) *PostgresBackplane {
	ctx, cancel := context.WithCancel(context.Background())
	return &PostgresBackplane{
		pool:         cfg.Pool,
		dsn:          cfg.DSN,
		replicaID:    cfg.ReplicaID,
		subs:         make(map[uint64]*backplaneSub),
		listenCtx:    ctx,
		listenCancel: cancel,
		retryResync:  time.Second,
	}
}

// envelope is the wire shape carried inside the NOTIFY payload.
// Short field names ("r", "p") to maximise the usable payload space
// under the 8000-byte Postgres cap.
type envelope struct {
	R string `json:"r"` // publisher replica_id
	P string `json:"p"` // base64-encoded payload
}

// validateTopic returns nil if t is a valid loomcycle backplane topic.
// Must start with TopicPrefix; the suffix is [A-Za-z0-9_.-]+ to stay
// within shell-safe and LISTEN-quote-safe identifiers.
func validateTopic(t string) error {
	if !strings.HasPrefix(t, TopicPrefix) {
		return fmt.Errorf("%w: topic %q must start with %q", ErrInvalidTopic, t, TopicPrefix)
	}
	suffix := t[len(TopicPrefix):]
	if suffix == "" {
		return fmt.Errorf("%w: topic %q has empty suffix", ErrInvalidTopic, t)
	}
	for _, r := range suffix {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '_' || r == '-' || r == '.':
		default:
			return fmt.Errorf("%w: topic %q has invalid character %q", ErrInvalidTopic, t, r)
		}
	}
	return nil
}

// Publish encodes the payload, sends it via pg_notify, returns.
func (b *PostgresBackplane) Publish(ctx context.Context, topic string, payload []byte) error {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return ErrBackplaneClosed
	}
	if err := validateTopic(topic); err != nil {
		return err
	}
	if len(payload) > MaxPayloadBytes {
		return fmt.Errorf("%w: %d > %d", ErrPayloadTooLarge, len(payload), MaxPayloadBytes)
	}
	env := envelope{
		R: b.replicaID,
		P: base64.StdEncoding.EncodeToString(payload),
	}
	body, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("coord: marshal envelope: %w", err)
	}
	// Final wire size check — base64 + envelope JSON overhead might
	// push us past the 8000-byte cap even when payload is under
	// MaxPayloadBytes. Cap the marshaled size strictly to 7900 to keep
	// the publisher errors deterministic.
	if len(body) > 7900 {
		return fmt.Errorf("%w: envelope %d bytes (payload was %d)", ErrPayloadTooLarge, len(body), len(payload))
	}
	if _, err := b.pool.Exec(ctx, `SELECT pg_notify($1, $2)`, topic, string(body)); err != nil {
		return fmt.Errorf("coord: pg_notify %s: %w", topic, err)
	}
	return nil
}

// Subscribe adds topic to the shared LISTEN connection and returns a channel
// of its events. The channel closes when ctx is cancelled or the backplane is
// closed. It returns before the LISTEN is in force.
//
// Buffer policy: 64 items. What does not fit is dropped, and the subscriber is
// sent a Resync once there is room.
func (b *PostgresBackplane) Subscribe(ctx context.Context, topic string) (<-chan Event, error) {
	if err := validateTopic(topic); err != nil {
		return nil, err
	}
	sub := &backplaneSub{topic: topic, out: make(chan Event, 64)}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, ErrBackplaneClosed
	}
	id := b.nextID
	b.nextID++
	b.subs[id] = sub
	b.topicsChanged = true
	if b.interrupt != nil {
		b.interrupt()
	}
	sub.stop = context.AfterFunc(ctx, func() { b.unsubscribe(id) })
	if !b.started {
		b.started = true
		b.wg.Add(1)
		safego.Go(b.listenCtx, "coord.backplane_listener", func() {
			defer b.wg.Done()
			b.runListener(b.listenCtx)
		})
	}
	return sub.out, nil
}

// unsubscribe removes one subscription and closes its channel. The connection
// keeps its LISTEN: the topics are the runtime's fixed few, and an event
// nobody subscribed to is dropped in deliver.
func (b *PostgresBackplane) unsubscribe(id uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if sub, ok := b.subs[id]; ok {
		delete(b.subs, id)
		close(sub.out)
	}
}

// runListener keeps the shared connection up until ctx ends.
func (b *PostgresBackplane) runListener(ctx context.Context) {
	once := b.listenSession
	if b.listenOnce != nil {
		once = b.listenOnce
	}
	backoff := listenBackoffMin
	missed := false // a session failed, so events may have been lost
	for {
		var upAt time.Time
		err := listenRecovered(ctx, func() {
			upAt = time.Now()
			if missed {
				b.resyncAll()
			}
		}, once)
		if err == nil || ctx.Err() != nil {
			return
		}
		missed = true
		if !upAt.IsZero() && time.Since(upAt) >= listenHealthyAfter {
			backoff = listenBackoffMin
		}
		jittered := jitter(backoff)
		slog.Warn("coord: LISTEN dropped; reconnecting", "err", err, "backoff", jittered.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(jittered):
		}
		backoff = min(2*backoff, listenBackoffMax)
	}
}

// listenRecovered runs one LISTEN session and turns a panic in it into an
// error, so the loop reconnects with the usual backoff. Letting the panic end
// the loop would silently stop every listener on this replica (ACL and token
// invalidation among them), leaving it stale.
func listenRecovered(ctx context.Context, up func(), once func(context.Context, func()) error) (err error) {
	panicked := true
	safego.Run(ctx, "coord.backplane_listen", func() {
		err = once(ctx, up)
		panicked = false
	})
	if panicked {
		return errors.New("LISTEN session panicked")
	}
	return err
}

// listenSession holds one connection and delivers its notifications until ctx
// is cancelled (nil) or an error. It calls up once every topic subscribed so
// far is listened to.
func (b *PostgresBackplane) listenSession(ctx context.Context, up func()) error {
	dialCtx, dialCancel := context.WithTimeout(ctx, listenBackoffMax)
	conn, err := pgx.Connect(dialCtx, b.dsn)
	dialCancel()
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer func() {
		// pgx.Conn.Close sends a Terminate message over TCP. On a
		// dead network with context.Background() the write blocks
		// until the kernel send buffer drains (minutes). Cap it at
		// 3s so reconnect backoff + global Close() can make progress
		// when the peer has gone away (review finding #2).
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = conn.Close(closeCtx)
		closeCancel()
	}()
	exec := func(sql string) error {
		execCtx, cancel := context.WithTimeout(ctx, listenIOTimeout)
		defer cancel()
		_, err := conn.Exec(execCtx, sql)
		return err
	}
	listening := map[string]bool{}
	first := true
	for ctx.Err() == nil {
		for _, topic := range b.takeTopics() {
			if listening[topic] {
				continue
			}
			// LISTEN takes a literal identifier, not a parameter. The topic
			// passed validateTopic, so it is safe to splice; the quotes keep
			// its case and its dots.
			if err := exec(fmt.Sprintf(`LISTEN "%s"`, topic)); err != nil {
				return fmt.Errorf("LISTEN: %w", err)
			}
			listening[topic] = true
		}
		if first {
			first = false
			up()
		}
		waitCtx, done, ok := b.beginWait(ctx)
		if !ok {
			continue // a topic was added meanwhile
		}
		n, err := conn.WaitForNotification(waitCtx)
		interrupted := waitCtx.Err() != nil
		silent := errors.Is(waitCtx.Err(), context.DeadlineExceeded)
		done()
		switch {
		case err == nil:
			b.deliver(n.Channel, n.Payload)
		case ctx.Err() != nil:
			return nil
		case !interrupted || conn.IsClosed():
			return fmt.Errorf("wait: %w", err)
		case silent:
			if err := exec(`SELECT 1`); err != nil {
				return fmt.Errorf("check: %w", err)
			}
		}
	}
	return nil
}

// takeTopics returns the topics subscribed to now.
func (b *PostgresBackplane) takeTopics() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.topicsChanged = false
	topics := make([]string, 0, len(b.subs))
	for _, sub := range b.subs {
		topics = append(topics, sub.topic)
	}
	return topics
}

// beginWait returns the context of one wait for a notification, which a new
// subscription or listenCheckEvery ends. ok is false when a subscription came
// since takeTopics.
func (b *PostgresBackplane) beginWait(ctx context.Context) (waitCtx context.Context, done func(), ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.topicsChanged {
		return nil, nil, false
	}
	waitCtx, cancel := context.WithTimeout(ctx, listenCheckEvery)
	b.interrupt = cancel
	return waitCtx, func() {
		b.mu.Lock()
		b.interrupt = nil
		b.mu.Unlock()
		cancel()
	}, true
}

// deliver hands one notification to every subscriber of its topic, except one
// this replica published itself.
func (b *PostgresBackplane) deliver(topic, raw string) {
	evt, ok := b.decode(topic, raw)
	if !ok || evt.PublisherReplicaID == b.replicaID {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, sub := range b.subs {
		if sub.topic != topic {
			continue
		}
		b.sendResyncLocked(sub)
		if !sub.resync {
			select {
			case sub.out <- evt:
				continue
			default:
			}
			slog.Warn("coord: subscriber is slow, dropping events; it will be told to read its state again", "topic", topic, "publisher_replica", evt.PublisherReplicaID)
			b.needResyncLocked(id, sub)
		}
	}
}

// resyncAll tells every subscriber that events may have been lost.
func (b *PostgresBackplane) resyncAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, sub := range b.subs {
		b.needResyncLocked(id, sub)
	}
}

// needResyncLocked sends sub a Resync, now or as soon as it has room.
func (b *PostgresBackplane) needResyncLocked(id uint64, sub *backplaneSub) {
	if sub.resync {
		return // one is already waiting for room
	}
	sub.resync = true
	if b.sendResyncLocked(sub); sub.resync {
		b.retryResyncLater(id)
	}
}

func (b *PostgresBackplane) retryResyncLater(id uint64) {
	time.AfterFunc(b.retryResync, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		sub, ok := b.subs[id]
		if !ok || !sub.resync {
			return
		}
		if b.sendResyncLocked(sub); sub.resync {
			b.retryResyncLater(id)
		}
	})
}

func (b *PostgresBackplane) sendResyncLocked(sub *backplaneSub) {
	if !sub.resync {
		return
	}
	select {
	case sub.out <- Event{Topic: sub.topic, Resync: true}:
		sub.resync = false
	default:
	}
}

// decode parses a NOTIFY payload string. Returns ok=false on malformed
// payloads (logged); ok=true with a populated Event on success.
func (b *PostgresBackplane) decode(topic, raw string) (Event, bool) {
	var env envelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		slog.Warn("coord: malformed NOTIFY payload (decode env)", "topic", topic, "err", err)
		return Event{}, false
	}
	payload, err := base64.StdEncoding.DecodeString(env.P)
	if err != nil {
		slog.Warn("coord: malformed NOTIFY payload (decode b64)", "topic", topic, "err", err)
		return Event{}, false
	}
	return Event{
		Topic:              topic,
		Payload:            payload,
		PublisherReplicaID: env.R,
	}, true
}

// Close shuts down all subscribers and marks the backplane closed.
// Idempotent. Blocks up to 5s waiting for the listener to end.
func (b *PostgresBackplane) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	for id, sub := range b.subs {
		sub.stop()
		delete(b.subs, id)
		close(sub.out)
	}
	b.mu.Unlock()
	b.listenCancel()
	done := make(chan struct{})
	safego.Go(context.Background(), "coord.backplane_close_wait", func() {
		b.wg.Wait()
		close(done)
	})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		slog.Warn("coord: backplane close timed out waiting for the listener")
	}
	return nil
}

// jitter applies ±20% randomness to d for thundering-herd protection
// on reconnect bursts (multiple replicas waking up after a Postgres
// restart shouldn't all reconnect at the same tick).
func jitter(d time.Duration) time.Duration {
	delta := float64(d) * 0.2
	off := (rand.Float64()*2 - 1) * delta
	return d + time.Duration(off)
}
