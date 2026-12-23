// Package fluidfeed runs the feeds of FluidUI surfaces (RFC HR §3.2): the
// core keeps a surface's data model filled from the sources its agent
// declared, with no model turn. One replica runs a surface's feeds at a
// time, under a lease kept on the exposure; another takes over when the
// lease lapses.
//
// P2 has the channel source (§3.4): a feed reads its channel as a peek
// does, from its own cursor, and never acks, claims or leases a message,
// so an agent awaiting the same channel loses nothing to a dashboard. It
// listens on the in-process channel bus (and, through the cluster
// backplane, on whichever replica holds the lease) while the surface is
// live, watched or not, since it sends nothing anywhere.
//
// P3 has the route source (§3.3): the core GETs a route the surface's
// workspace holds, through the gate a session's requests go through, once
// when the feed is declared and then every interval while someone watches
// the surface. Nobody watching, no request leaves.
//
// P4 has the mcp source (§3.5): the core calls an MCP tool the agent's
// author listed as a feed tool, as the run (its tenant, its user, its agent,
// so stored credentials resolve), on the same schedule as a route feed. One
// call at a time to a server for a surface, and every call holds one of the
// replica's places for feed requests in flight.
//
// RFC IR P5 has the document and the sql source (§4.10): the core reads a
// chunk, or runs a read-only query, as the run, on the same schedule.
package fluidfeed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Store is what the runner reads and writes.
type Store interface {
	WorkspaceExposureListFed(ctx context.Context) ([]store.WorkspaceExposure, error)
	WorkspaceExposureGet(ctx context.Context, tenantID, id string) (store.WorkspaceExposure, error)
	WorkspaceExposureClaimFeeds(ctx context.Context, tenantID, id, holder string, now, until time.Time) (bool, error)
	WorkspaceExposureReleaseFeeds(ctx context.Context, tenantID, id, holder string) error
	WorkspaceExposureSetFeedWrite(ctx context.Context, tenantID, id string, dataFrom, dataTo, feedsFrom, feedsTo *string) (bool, error)
	ChannelPeek(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, fromCursor string, limit int) ([]store.ChannelMessage, error)
}

// Waker is the channel bus: a waker registered on a name fires when a
// message is published there (on any replica, with the backplane). A fired
// waker is spent; the runner registers again before each read.
type Waker interface {
	Register(channel string) chan struct{}
	Unregister(channel string, waker chan struct{})
	Notify(channel string)
}

// Fetcher brings a route feed's answer: GET path under route for the
// surface's workspace, through the workspace's own egress grant. Its error
// is one line, safe to write into the data model; it never holds a
// credential or the request's query. lifecycle.Manager.FeedFetch is it.
type Fetcher func(ctx context.Context, exp store.WorkspaceExposure, route, path string) ([]byte, error)

// Caller calls an mcp feed's tool for the surface's run and returns what it
// produced as JSON: its structured content, else its first text block when
// that is JSON. Its error is one line, safe to write into the data model; it
// never holds a credential or the call's arguments.
type Caller func(ctx context.Context, exp store.WorkspaceExposure, f fluid.StoredFeed) ([]byte, error)

// Reader reads a document or a sql feed's source for the surface's run and
// returns it as JSON. Its error is one line, safe to write into the data
// model: it never names the chunk or the query.
type Reader func(ctx context.Context, exp store.WorkspaceExposure, f fluid.StoredFeed) ([]byte, error)

// Noter tells a surface's agent that a feed keeps failing (§3.2): one
// message on the workspace's input channel, which wakes no one.
type Noter func(ctx context.Context, exp store.WorkspaceExposure, feed, errLine string) error

// The bus names the runner listens on beside its channels. Neither can be
// a channel a person declares: a channel's name never starts with "_fluid".
const (
	// ScanKey wakes the runner to look for surfaces with feeds now, rather
	// than at its next scan: Surface op=feeds notifies it.
	ScanKey       = "_fluid/feeds"
	changedPrefix = "_fluid/feeds/"
)

// ChangedKey wakes the replica running exposure id's feeds to read its
// declaration again.
func ChangedKey(id string) string { return changedPrefix + id }

// FailuresBeforeNote is how many failures in a row put the note on the
// workspace's input channel (RFC HR §3.2).
const FailuresBeforeNote = 5

// Defaults of the runner's timing.
const (
	DefaultScan   = 5 * time.Second
	DefaultLease  = 30 * time.Second
	DefaultRenew  = 10 * time.Second
	DefaultMinGap = 500 * time.Millisecond
	DefaultPoll   = 15 * time.Second
	// DefaultWatchWindow is how recently a page must have used the surface
	// for it to count as watched. An open page stream records its use
	// every 30 to 45 seconds (lifecycle's exposure touch, on the stream's
	// recheck), so a closed page stops the polling within about a minute.
	DefaultWatchWindow = 60 * time.Second
	// DefaultWatchCheck is how often a surface with route feeds nobody
	// watches is read again to see whether someone does.
	DefaultWatchCheck = 5 * time.Second
	// DefaultMaxCalls bounds the feed requests in flight on one replica,
	// route and mcp together (RFC HR D9).
	DefaultMaxCalls = 16
	// DefaultFetchTimeout bounds one polling feed's request, and the wait
	// for a place among the requests in flight; and one server's mcp calls
	// of a surface together.
	DefaultFetchTimeout = 15 * time.Second
	// writeAttempts bounds how often a pass re-reads after losing its
	// compare-and-set to another writer (the agent, op=feeds).
	writeAttempts = 4
	// pageSize and maxPages bound one feed's read in one pass: past them
	// the pass applies the newest it read and the next pass goes on.
	pageSize = 100
	maxPages = 20
)

// Runner runs every surface's feeds this replica holds the lease of.
type Runner struct {
	Store Store
	Bus   Waker
	// Holder names this replica in the lease: its replica id, or a value
	// unique to the process.
	Holder string
	// Note sends the failure note; nil sends none.
	Note Noter
	// MaxDataBytes is workspace.surface.max_data_bytes.
	MaxDataBytes int
	// Fetch sends route feeds' requests; nil records each route feed as
	// failing ("this runtime fetches no route feeds").
	Fetch Fetcher
	// Call makes mcp feeds' calls; nil records each mcp feed as failing
	// ("this runtime calls no MCP tools for feeds").
	Call Caller
	// Read reads document and sql feeds' sources; nil records each as
	// failing.
	Read Reader
	// MaxCalls bounds route, mcp, document and sql feed requests in flight together
	// (workspace.surface.max_feed_calls); zero is DefaultMaxCalls.
	MaxCalls int
	// FetchTimeout: zero is DefaultFetchTimeout.
	FetchTimeout time.Duration
	Logger       *slog.Logger

	// Scan, Lease, Renew, MinGap and Poll: zero is the default. MinGap is
	// the least time between two writes of one surface (two a second,
	// §3.4: a burst coalesces to the newest message); Poll reads the
	// channels with no wake, for a message the bus did not announce (one
	// delivered at its deliver_at, or released by a hook).
	Scan, Lease, Renew, MinGap, Poll time.Duration
	// WatchWindow and WatchCheck: zero is DefaultWatchWindow and
	// DefaultWatchCheck.
	WatchWindow, WatchCheck time.Duration
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	mu      sync.Mutex
	running map[string]context.CancelFunc
	wg      sync.WaitGroup

	callsOnce sync.Once
	calls     chan struct{}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func (r *Runner) log() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

// Run scans for surfaces with feeds until ctx ends, taking the lease of
// each one free and running its feeds while it holds it. It returns once
// every surface it ran has stopped and released its lease.
func (r *Runner) Run(ctx context.Context) {
	r.mu.Lock()
	r.running = map[string]context.CancelFunc{}
	r.mu.Unlock()
	// The surfaces run under a context Run cancels before it waits for
	// them: a panic unwinding Run must not wait on loops only the caller's
	// context ends, or the supervisor never gets to start Run again.
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		r.wg.Wait()
	}()
	scan := time.NewTicker(orDefault(r.Scan, DefaultScan))
	defer scan.Stop()
	for {
		wake := r.Bus.Register(ScanKey)
		r.scanOnce(ctx)
		select {
		case <-ctx.Done():
			r.Bus.Unregister(ScanKey, wake)
			return
		case <-wake:
		case <-scan.C:
			r.Bus.Unregister(ScanKey, wake)
		}
	}
}

// scanOnce starts a surface loop for every surface with feeds that this
// replica can take the lease of and is not running already.
func (r *Runner) scanOnce(ctx context.Context) {
	fed, err := r.Store.WorkspaceExposureListFed(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.log().WarnContext(ctx, "fluid feeds: cannot list the surfaces with feeds", "err", err)
		}
		return
	}
	for _, e := range fed {
		r.mu.Lock()
		_, busy := r.running[e.ID]
		r.mu.Unlock()
		if busy || !r.leasable(e) {
			continue
		}
		now := r.now()
		won, err := r.Store.WorkspaceExposureClaimFeeds(ctx, e.TenantID, e.ID, r.Holder, now, now.Add(orDefault(r.Lease, DefaultLease)))
		if err != nil || !won {
			if err != nil && ctx.Err() == nil {
				r.log().WarnContext(ctx, "fluid feeds: cannot take a surface's lease", "exposure_id", e.ID, "err", err)
			}
			continue
		}
		sctx, cancel := context.WithCancel(ctx)
		r.mu.Lock()
		r.running[e.ID] = cancel
		r.mu.Unlock()
		r.wg.Add(1)
		tenantID, id := e.TenantID, e.ID
		safego.Go(sctx, "fluidfeed.surface", func() {
			defer r.wg.Done()
			defer func() {
				cancel()
				r.mu.Lock()
				delete(r.running, id)
				r.mu.Unlock()
				// Released with a context of its own: the surface's may
				// be the reason the loop ended.
				rctx, rcancel := context.WithTimeout(context.WithoutCancel(sctx), 5*time.Second)
				defer rcancel()
				if err := r.Store.WorkspaceExposureReleaseFeeds(rctx, tenantID, id, r.Holder); err != nil {
					r.log().WarnContext(rctx, "fluid feeds: cannot release a surface's lease; it lapses on its own", "exposure_id", id, "err", err)
				}
			}()
			r.surface(sctx, tenantID, id)
		})
	}
}

// leasable reports whether the row's lease looks free to this replica, so a
// scan does not write to every surface another replica holds.
func (r *Runner) leasable(e store.WorkspaceExposure) bool {
	return e.FeedLeaseHolder == "" || e.FeedLeaseHolder == r.Holder || e.FeedLeaseExpiresAt == nil || !e.FeedLeaseExpiresAt.After(r.now())
}

// surface runs one surface's feeds while this replica holds its lease and
// the surface is live with feeds.
func (r *Runner) surface(ctx context.Context, tenantID, id string) {
	renew := time.NewTicker(orDefault(r.Renew, DefaultRenew))
	defer renew.Stop()
	poll := time.NewTicker(orDefault(r.Poll, DefaultPoll))
	defer poll.Stop()
	minGap := orDefault(r.MinGap, DefaultMinGap)
	var last time.Time
	// polled is when each route feed was last fetched by this loop, by
	// pollKey: a feed declared again with another route or path is a new
	// one. A replica taking the lease over starts with none, so a watched
	// surface's route feeds are fetched at once there.
	polled := map[string]time.Time{}
	for {
		exp, err := r.Store.WorkspaceExposureGet(ctx, tenantID, id)
		// A parked surface's feeds stop (RFC IH D30): no run stands behind
		// them, so no credential is used for them. Its lease went with the
		// park; a run that adopts it starts them again.
		if err != nil || !exp.Live() || exp.FluidFeeds == nil || exp.Parked() {
			var nf *store.ErrNotFound
			if err != nil && !errors.As(err, &nf) && ctx.Err() == nil {
				r.log().WarnContext(ctx, "fluid feeds: cannot read a surface; its feeds stop here", "exposure_id", id, "err", err)
			}
			return
		}
		feeds, err := fluid.ParseStoredFeeds([]byte(*exp.FluidFeeds))
		if err != nil {
			r.log().WarnContext(ctx, "fluid feeds: a surface's stored feeds are unreadable; they stop here", "exposure_id", id, "err", err)
			return
		}
		// The wakers go in before the read, so a message published while it
		// runs wakes the next pass rather than being missed.
		wake, stop := r.listen(ctx, id, feeds)
		fetched, due := r.fetchDue(ctx, exp, feeds, polled)
		// A slow fetch may have taken a good part of the lease: renew it
		// here when due.
		select {
		case <-renew.C:
			if !r.renew(ctx, tenantID, id) {
				stop()
				return
			}
		default:
		}
		more, err := r.pass(ctx, exp, fetched)
		if err != nil && ctx.Err() == nil {
			r.log().WarnContext(ctx, "fluid feeds: a pass over a surface's feeds failed", "exposure_id", id, "err", err)
		}
		last = r.now()
		if more {
			// The pass read as much as it may and messages wait: go on
			// after the gap, with no wake needed.
			stop()
			// A drain may outlast the lease: renew it here too when due.
			select {
			case <-renew.C:
				if !r.renew(ctx, tenantID, id) {
					return
				}
			default:
			}
			if !r.sleep(ctx, minGap) {
				return
			}
			continue
		}
		renewed := true
		var dueC <-chan time.Time
		dueTimer := time.NewTimer(time.Hour)
		if due.IsZero() {
			dueTimer.Stop()
		} else {
			dueTimer.Reset(max(due.Sub(r.now()), 0))
			dueC = dueTimer.C
		}
		select {
		case <-ctx.Done():
			dueTimer.Stop()
			stop()
			return
		case <-wake:
		case <-poll.C:
		case <-dueC:
		case <-renew.C:
			renewed = r.renew(ctx, tenantID, id)
		}
		dueTimer.Stop()
		stop()
		if !renewed {
			return
		}
		if gap := minGap - r.now().Sub(last); gap > 0 && !r.sleep(ctx, gap) {
			return
		}
	}
}

// renew extends the lease; false when this replica no longer holds it.
func (r *Runner) renew(ctx context.Context, tenantID, id string) bool {
	now := r.now()
	held, err := r.Store.WorkspaceExposureClaimFeeds(ctx, tenantID, id, r.Holder, now, now.Add(orDefault(r.Lease, DefaultLease)))
	if err != nil {
		// A store fault is not a lost lease: the lease outlives a renew
		// interval, and the next renew tries again.
		if ctx.Err() == nil {
			r.log().WarnContext(ctx, "fluid feeds: cannot renew a surface's lease", "exposure_id", id, "err", err)
		}
		return true
	}
	return held
}

func (r *Runner) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// listen registers a waker on each channel feed's channel and on the
// surface's own change key, and merges them into one channel; stop
// unregisters them.
func (r *Runner) listen(ctx context.Context, id string, feeds fluid.StoredFeeds) (<-chan struct{}, func()) {
	names := map[string]bool{ChangedKey(id): true}
	for _, f := range feeds.Feeds {
		if f.Source.Channel != "" {
			names[f.Source.Channel] = true
		}
	}
	merged := make(chan struct{}, 1)
	done := make(chan struct{})
	type reg struct {
		name  string
		waker chan struct{}
	}
	regs := make([]reg, 0, len(names))
	for name := range names {
		w := r.Bus.Register(name)
		regs = append(regs, reg{name, w})
		safego.Go(ctx, "fluidfeed.wake", func() {
			select {
			case <-w:
				select {
				case merged <- struct{}{}:
				default:
				}
			case <-done:
			}
		})
	}
	var once sync.Once
	return merged, func() {
		once.Do(func() {
			close(done)
			for _, g := range regs {
				r.Bus.Unregister(g.name, g.waker)
			}
		})
	}
}

// pass reads each channel feed's source from its cursor and applies the
// newest message of each, and applies what fetchDue brought each route
// feed, all in one write of the data and the cursors. A write that lost to
// another writer reads again and applies again; a route feed's answer is
// applied again, never fetched again. more is true when a feed read as much
// as one pass may and messages still wait.
func (r *Runner) pass(ctx context.Context, exp store.WorkspaceExposure, fetched map[string]fetchResult) (more bool, err error) {
	opt := fluid.DataOptions{MaxBytes: r.MaxDataBytes}
	for attempt := 1; ; attempt++ {
		data, err := fluid.ParseData(bytesOf(exp.FluidData))
		if err != nil {
			return false, fmt.Errorf("stored data: %w", err)
		}
		feeds, err := fluid.ParseStoredFeeds(bytesOf(exp.FluidFeeds))
		if err != nil {
			return false, fmt.Errorf("stored feeds: %w", err)
		}
		var notes []note
		changed, dataChanged := false, false
		more = false
		for _, name := range feeds.Names() {
			f := feeds.Feeds[name]
			if f.Polls() {
				res, ok := fetched[name]
				// The answer is applied only to the feed it was fetched
				// for: one declared again since with another route or
				// path waits for its own fetch.
				if !ok || res.key != pollKey(name, f) {
					continue
				}
				var w fluid.FeedWrite
				var werr error
				if res.err != nil {
					w, werr = fluid.ApplyFeedFailure(data, name, f.Feed, res.err.Error(), res.at, opt)
				} else {
					w, werr = fluid.ApplyFeedMessage(data, name, f.Feed, res.body, res.at, opt)
				}
				f.Started, changed = true, true
				var n *note
				data, dataChanged, n = r.record(ctx, exp, name, &f, w, werr, data, dataChanged)
				if n != nil {
					notes = append(notes, *n)
				}
				feeds.Feeds[name] = f
				continue
			}
			latest, cursor, full, err := r.read(ctx, exp.TenantID, f)
			if err != nil {
				return false, fmt.Errorf("feed %s: %w", name, err)
			}
			more = more || full
			// A feed is started once its first read reached the end of
			// what its channel held, not at a read its bound cut short.
			if !f.Started && !full {
				f.Started, changed = true, true
			}
			if cursor != "" && cursor != f.Cursor {
				f.Cursor, changed = cursor, true
			}
			if latest == nil {
				feeds.Feeds[name] = f
				continue
			}
			changed = true
			w, werr := fluid.ApplyFeedMessage(data, name, f.Feed, latest.Payload, r.now(), opt)
			var n *note
			data, dataChanged, n = r.record(ctx, exp, name, &f, w, werr, data, dataChanged)
			if n != nil {
				notes = append(notes, *n)
			}
			feeds.Feeds[name] = f
		}
		if !changed {
			return more, nil
		}
		dataTo, err := encode(data)
		if err != nil {
			return false, err
		}
		feedsTo, err := encode(feeds)
		if err != nil {
			return false, err
		}
		dataFrom := exp.FluidData
		if !dataChanged {
			// Only cursors moved: the data stays as stored, byte for byte.
			dataTo = dataFrom
		}
		won, err := r.Store.WorkspaceExposureSetFeedWrite(ctx, exp.TenantID, exp.ID, dataFrom, dataTo, exp.FluidFeeds, feedsTo)
		if err != nil {
			return false, err
		}
		if won {
			for _, n := range notes {
				r.note(ctx, exp, n)
			}
			return more, nil
		}
		if attempt >= writeAttempts {
			return false, errors.New("the surface kept changing while its feeds were written")
		}
		if exp, err = r.Store.WorkspaceExposureGet(ctx, exp.TenantID, exp.ID); err != nil {
			return false, err
		}
		if !exp.Live() || exp.FluidFeeds == nil {
			return false, nil
		}
	}
}

type note struct{ feed, line string }

// record takes one attempt's write into the pass: the data it made, the
// feed's failures in a row, and the note when they reach
// FailuresBeforeNote. werr is ApplyFeed*'s own error, when not even the
// status could be written; the feed's source moves on regardless, or it
// would read the same message forever.
func (r *Runner) record(ctx context.Context, exp store.WorkspaceExposure, name string, f *fluid.StoredFeed, w fluid.FeedWrite, werr error, data fluid.Data, dataChanged bool) (fluid.Data, bool, *note) {
	switch {
	case werr != nil:
		r.log().WarnContext(ctx, "fluid feeds: a feed's status cannot be written", "exposure_id", exp.ID, "feed", name, "err", werr)
		f.Fails++
	case w.Err != nil:
		data, dataChanged = w.Data, true
		f.Fails++
	default:
		data, dataChanged = w.Data, true
		f.Fails, f.Noted = 0, false
	}
	if f.Fails < FailuresBeforeNote || f.Noted {
		return data, dataChanged, nil
	}
	f.Noted = true
	line := "the feed's status could not be written"
	if werr == nil && w.Err != nil {
		line = w.Status.Error
	}
	return data, dataChanged, &note{feed: name, line: line}
}

// fetchResult is one route feed's fetch: the answer or why there is none,
// when it was made, and the feed it was made for.
type fetchResult struct {
	key  string
	at   time.Time
	body []byte
	err  error
}

// pollKey names a polling feed by what it fetches, so a feed declared again
// under its name with another route, path, tool or arguments is fetched as
// a new one.
func pollKey(name string, f fluid.StoredFeed) string {
	key := name + "\x00" + f.Route + "\x00" + f.Path
	if m := f.MCP; m != nil {
		key += "\x00" + f.Source.Tool + "\x00" + f.Source.Agent + "\x00" + m.Server + "\x00" + m.Tool + "\x00" + string(m.Args)
	}
	if f.FromStore() {
		b, _ := json.Marshal([]any{f.Document, f.SQL, f.Source.Agent})
		key += "\x00" + string(b)
	}
	return key
}

// watched reports whether someone has the surface open: a page used it
// within the watch window.
func (r *Runner) watched(exp store.WorkspaceExposure, now time.Time) bool {
	return !exp.LastUsedAt.IsZero() && now.Sub(exp.LastUsedAt) <= orDefault(r.WatchWindow, DefaultWatchWindow)
}

// fetchDue fetches every polling feed (a route or an mcp feed) that is due
// (RFC HR §3.3, §3.5, D8): one never fetched since it was declared, watched
// or not, so the first view has data; and, while the surface is watched, one whose interval has passed.
// The requests run side by side, each bounded in time. due is when the next
// route feed is due, or when to look again whether the surface is watched;
// zero for a surface with no route feeds.
func (r *Runner) fetchDue(ctx context.Context, exp store.WorkspaceExposure, feeds fluid.StoredFeeds, polled map[string]time.Time) (map[string]fetchResult, time.Time) {
	now := r.now()
	watched := r.watched(exp, now)
	type job struct {
		name string
		f    fluid.StoredFeed
	}
	var jobs []job
	var due time.Time
	soonest := func(t time.Time) {
		if due.IsZero() || t.Before(due) {
			due = t
		}
	}
	for _, name := range feeds.Names() {
		f := feeds.Feeds[name]
		if !f.Polls() {
			continue
		}
		key := pollKey(name, f)
		last, seen := polled[key]
		if (!f.Started && !seen) || (watched && (!seen || now.Sub(last) >= f.Interval())) {
			jobs = append(jobs, job{name, f})
			polled[key] = now
			last = now
		}
		if watched {
			soonest(last.Add(f.Interval()))
		} else {
			soonest(now.Add(orDefault(r.WatchCheck, DefaultWatchCheck)))
		}
	}
	// Keys of feeds no longer declared are forgotten.
	keep := make(map[string]bool, len(feeds.Feeds))
	for name, f := range feeds.Feeds {
		keep[pollKey(name, f)] = true
	}
	for k := range polled {
		if !keep[k] {
			delete(polled, k)
		}
	}
	if len(jobs) == 0 {
		return nil, due
	}
	// A route feed's request runs on its own; an mcp feed's calls go one at
	// a time per server (§3.5, Load), so a surface never has two calls in
	// flight to one stdio child. A lane has one deadline for all its calls,
	// so a slow server cannot hold the pass past the surface's lease. A call
	// it leaves no time for is not made and not counted against its feed:
	// it is due again at once, and the next pass, which holds only the feeds
	// still due, makes it first.
	var lanes [][]job
	byServer := map[string]int{}
	for _, j := range jobs {
		if m := j.f.MCP; m != nil {
			if i, ok := byServer[m.Server]; ok {
				lanes[i] = append(lanes[i], j)
				continue
			}
			byServer[m.Server] = len(lanes)
		}
		lanes = append(lanes, []job{j})
	}
	out := make(map[string]fetchResult, len(jobs))
	var skipped []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, lane := range lanes {
		wg.Add(1)
		safego.Go(ctx, "fluidfeed.fetch", func() {
			defer wg.Done()
			lctx, cancel := context.WithTimeout(ctx, orDefault(r.FetchTimeout, DefaultFetchTimeout))
			defer cancel()
			for _, j := range lane {
				body, err := r.fetch(lctx, exp, j.f)
				mu.Lock()
				if errors.Is(err, errNoTime) {
					skipped = append(skipped, pollKey(j.name, j.f))
				} else {
					out[j.name] = fetchResult{key: pollKey(j.name, j.f), at: r.now(), body: body, err: err}
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(skipped) > 0 {
		for _, k := range skipped {
			delete(polled, k)
		}
		due = r.now()
	}
	return out, due
}

// errNoTime is a polling feed's request not made: its lane's time, or the
// surface's, ran out before its turn. It is never written as the feed's
// status.
var errNoTime = errors.New("no time was left for this feed's request")

// fetch sends one polling feed's request, a route's or an MCP tool's,
// holding one of the replica's places for requests in flight.
func (r *Runner) fetch(ctx context.Context, exp store.WorkspaceExposure, f fluid.StoredFeed) ([]byte, error) {
	switch {
	case f.MCP != nil && r.Call == nil:
		return nil, errors.New("this runtime calls no MCP tools for feeds")
	case f.FromStore() && r.Read == nil:
		return nil, errors.New("this runtime reads no documents or SQL Memory for feeds")
	case f.Route != "" && r.Fetch == nil:
		return nil, errors.New("this runtime fetches no route feeds")
	}
	if ctx.Err() != nil {
		return nil, errNoTime
	}
	ctx, cancel := context.WithTimeout(ctx, orDefault(r.FetchTimeout, DefaultFetchTimeout))
	defer cancel()
	calls := r.callSlots()
	select {
	case calls <- struct{}{}:
		defer func() { <-calls }()
	case <-ctx.Done():
		return nil, errors.New("too many feed requests are in flight on this server; tried again at the next interval")
	}
	if f.MCP != nil {
		return r.Call(ctx, exp, f)
	}
	if f.FromStore() {
		return r.Read(ctx, exp, f)
	}
	return r.Fetch(ctx, exp, f.Route, f.Path)
}

func (r *Runner) callSlots() chan struct{} {
	r.callsOnce.Do(func() {
		n := r.MaxCalls
		if n <= 0 {
			n = DefaultMaxCalls
		}
		r.calls = make(chan struct{}, n)
	})
	return r.calls
}

func (r *Runner) note(ctx context.Context, exp store.WorkspaceExposure, n note) {
	if r.Note == nil {
		return
	}
	if err := r.Note(ctx, exp, n.feed, n.line); err != nil {
		r.log().WarnContext(ctx, "fluid feeds: cannot tell the agent a feed is failing", "exposure_id", exp.ID, "feed", n.feed, "err", err)
	}
}

// read is what a feed's channel holds after its cursor: the newest message
// (nil for none) and the cursor after it. A feed never read before skips
// to the end, keeping the newest message only when it replays; one read
// before applies the newest of what came since (a burst coalesces, §3.4).
// full is true when the read stopped at its bound with more to come. A
// feed never read before whose read stopped there applies nothing yet and
// keeps its cursor one message short, so the pass that reaches the end
// still holds the newest message to replay.
func (r *Runner) read(ctx context.Context, tenantID string, f fluid.StoredFeed) (latest *store.ChannelMessage, cursor string, full bool, err error) {
	cursor = f.Cursor
	for page := 0; page < maxPages; page++ {
		msgs, err := r.Store.ChannelPeek(ctx, tenantID, f.Source.Channel, store.MemoryScope(f.Source.Scope), f.Source.ScopeID, cursor, pageSize)
		if err != nil {
			return nil, "", false, err
		}
		if len(msgs) == 0 {
			break
		}
		before := cursor
		if len(msgs) > 1 {
			p := msgs[len(msgs)-2]
			before = store.EncodeChannelCursor(p.VisibleAt, p.ID)
		}
		m := msgs[len(msgs)-1]
		latest = &m
		cursor = store.EncodeChannelCursor(m.VisibleAt, m.ID)
		if page == maxPages-1 && len(msgs) == pageSize {
			full = true
			if !f.Started {
				return nil, before, true, nil
			}
		}
		if len(msgs) < pageSize {
			break
		}
	}
	if !f.Started && !f.Replays() {
		latest = nil
	}
	return latest, cursor, full, nil
}

func bytesOf(s *string) []byte {
	if s == nil {
		return nil
	}
	return []byte(*s)
}

func encode(v any) (*string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	s := string(b)
	return &s, nil
}
