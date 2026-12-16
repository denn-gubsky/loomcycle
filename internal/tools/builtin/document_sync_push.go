package builtin

// document_sync_push.go — RFC IC P4 (3.7): a local change to a document bound
// with auto, in direction push or both, syncs it.
//
// THE CHANGE SOURCE is the change feed (CDC, LOOMCYCLE_MEMORY_CHANGES_ENABLED):
// every chunk-body write and every op that changes a chunk without one is filed
// under its document (document_change_feed.go). The pusher tails it the way a
// change subscription does (internal/changesub): a persisted cursor in the
// change-subscription cursor table under a name config cannot declare, advanced
// on one replica per tick (the caller's advisory lock).
//
// DEBOUNCE without state. A change is consumed only once it is `quiet` old, and
// the cursor stops at the first change younger than that, so the next tick reads
// it again. A document that still has a young change is left for the tick that
// consumes that change, unless its oldest consumed change is maxDelay old: a
// document under constant editing is still pushed now and then.
//
// NO LOOP. A sync in both directions writes this side, which files changes under
// the document like any edit. Before each sync the document's text is hashed and
// compared with the hash the binding recorded and the one this pusher saw after
// its own last sync of it; equal means nothing here changed since, so nothing
// is synced. A replica that takes over without that memory syncs at most once
// more, and that sync writes nothing (RFC IC 7, Loops).
//
// BOUNDED and FAILING OPEN. Each tick reads at most maxBatches pages of the
// feed, looks bindings up in at most maxScopes scopes and syncs at most maxSyncs
// documents, each under syncTimeout. A failed sync is logged and not retried: the
// next manual or scheduled sync carries the change. The cursor is saved before
// the syncs run, so a crash never repeats a tick's syncs.

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// DocumentSyncPushCursor is the change-subscription cursor the pusher keeps. A
// config change subscription cannot take a name with the "loomcycle:" prefix.
const DocumentSyncPushCursor = config.ReservedChangeCursorPrefix + "document_sync_push"

// Pusher limits. Constants, not knobs: auto on a binding is the operator's
// switch, and these only bound one replica's tick.
const (
	syncPushQuiet       = 10 * time.Second
	syncPushMaxDelay    = 5 * time.Minute
	syncPushBatch       = 500
	syncPushMaxBatches  = 10
	syncPushMaxScopes   = 200
	syncPushMaxSyncs    = 20
	syncPushSyncTimeout = 2 * time.Minute
	// DocumentSyncPushInterval is how often the caller ticks the pusher.
	DocumentSyncPushInterval = 5 * time.Second
)

// DocumentSyncPusher syncs auto bindings whose document changed locally.
type DocumentSyncPusher struct {
	d      *Document
	logger *slog.Logger
	now    func() time.Time

	mu sync.Mutex
	// after is, for a binding in both directions, the hash of a document's
	// text right after this pusher synced it, with the binding's local_hash
	// that sync recorded.
	after map[syncPushDoc]syncPushAfter
	// deferred is when this pusher first left a document for still being
	// edited; maxDelay counts from it, since each tick only sees the changes
	// that turned quiet since the last.
	deferred map[syncPushDoc]time.Time
	// synced, when set, runs right after a sync succeeds and before the pusher
	// takes its post-sync hash: a test's window for an edit made mid-sync.
	synced func()
}

// NewDocumentSyncPusher builds a pusher over d. logger may be nil.
func NewDocumentSyncPusher(d *Document, logger *slog.Logger) *DocumentSyncPusher {
	if logger == nil {
		logger = slog.Default()
	}
	return &DocumentSyncPusher{d: d, logger: logger, now: time.Now, after: map[syncPushDoc]syncPushAfter{}, deferred: map[syncPushDoc]time.Time{}}
}

// syncPushDoc names a document across scopes: the feed's tenant, scope and
// Memory scope id ("" for the tenant scope, the user for a user scope).
type syncPushDoc struct {
	tenant, scope, scopeID, doc string
}

// syncPushAfter is the text a both-ways sync of this pusher left, valid only
// while the binding still holds the local_hash that sync recorded: a later sync
// by hand or by another replica moves it on, and a revert to this text is then
// a change again.
type syncPushAfter struct {
	hash, bindingHash string
}

type syncPushScope struct {
	tenant, scope, scopeID string
}

// syncPushCandidate is a changed document and its oldest consumed change.
type syncPushCandidate struct {
	syncPushDoc
	first time.Time
}

// RunOnce reads the feed past the cursor and syncs what it finds due.
func (p *DocumentSyncPusher) RunOnce(ctx context.Context) {
	if p == nil || p.d == nil || p.d.Store == nil || p.d.SqlMem == nil {
		return
	}
	due, err := p.collect(ctx)
	if err != nil {
		p.logger.WarnContext(ctx, "document sync push: reading the change feed failed (next tick retries)", "err", err)
		return
	}
	for _, c := range due {
		if ctx.Err() != nil {
			return
		}
		p.syncOne(ctx, c)
	}
}

// collect consumes the quiet prefix of the feed past the cursor, saves the
// cursor, and returns the documents to sync, oldest first.
func (p *DocumentSyncPusher) collect(ctx context.Context) ([]syncPushCandidate, error) {
	cursor, err := p.d.Store.GetChangeSubscriptionCursor(ctx, DocumentSyncPushCursor)
	if err != nil {
		return nil, fmt.Errorf("read cursor: %w", err)
	}
	now := p.now()
	cutoff := now.Add(-syncPushQuiet)
	consumed := cursor
	bound := map[syncPushScope]map[string]bool{} // scope → its auto push documents
	cands := map[syncPushDoc]*syncPushCandidate{}
	var order []syncPushDoc
	young := map[syncPushDoc]bool{}
	overflow := 0 // scopes past maxScopes whose changes were consumed unsynced
	stopped, capped := false, false
	after := cursor
	for range syncPushMaxBatches {
		changes, err := p.d.Store.GetMemoryChangesSinceAllTenants(ctx, after, syncPushBatch)
		if err != nil {
			return nil, err
		}
		for _, ch := range changes {
			after = ch.Seq
			k, relevant := syncPushKey(ch)
			if !stopped && ch.At.After(cutoff) {
				stopped = true // the cursor rests before the first young change
			}
			if stopped {
				if relevant {
					young[k] = true
				}
				continue
			}
			if relevant {
				if _, seen := cands[k]; !seen {
					if !p.isAutoPush(ctx, bound, k, &overflow) {
						consumed = ch.Seq
						continue
					}
					if len(order) == syncPushMaxSyncs {
						capped = true // this change and the rest wait for the next tick
						break
					}
					cands[k] = &syncPushCandidate{syncPushDoc: k, first: ch.At}
					order = append(order, k)
				}
			}
			consumed = ch.Seq
		}
		if len(changes) < syncPushBatch || stopped || capped {
			break
		}
	}
	if overflow > 0 {
		// Work left: those changes are consumed without a sync.
		p.logger.InfoContext(ctx, "document sync push: scope limit for one tick reached, changes left to a manual or scheduled sync",
			"scopes_skipped", overflow, "max_scopes", syncPushMaxScopes)
	}
	if consumed != cursor {
		if err := p.d.Store.SetChangeSubscriptionCursor(ctx, DocumentSyncPushCursor, consumed); err != nil {
			return nil, fmt.Errorf("save cursor: %w", err)
		}
	}
	due := make([]syncPushCandidate, 0, len(order))
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range order {
		c := cands[k]
		since, wasDeferred := p.deferred[k]
		if !wasDeferred || c.first.Before(since) {
			since = c.first
		}
		if young[k] && now.Sub(since) < syncPushMaxDelay {
			p.deferred[k] = since // still being edited: its young change brings it back
			p.logger.DebugContext(ctx, "document sync push: deferred, still being edited", "tenant", k.tenant, "scope", k.scope, "document_id", k.doc)
			continue
		}
		delete(p.deferred, k)
		due = append(due, *c)
	}
	return due, nil
}

// syncPushKey is the document a change is about, when it is a change to a
// document's text in a scope a trigger serves.
func syncPushKey(ch store.MemoryChange) (syncPushDoc, bool) {
	if ch.DocumentID == "" || (ch.Type != store.DocumentChangeUpdated && ch.Type != store.DocumentChangeDeleted) {
		return syncPushDoc{}, false
	}
	switch ch.Scope {
	case store.MemoryScopeTenant:
		return syncPushDoc{tenant: ch.TenantID, scope: string(ch.Scope), doc: ch.DocumentID}, true
	case store.MemoryScopeUser:
		if ch.ScopeID == "" {
			return syncPushDoc{}, false
		}
		return syncPushDoc{tenant: ch.TenantID, scope: string(ch.Scope), scopeID: ch.ScopeID, doc: ch.DocumentID}, true
	}
	return syncPushDoc{}, false
}

// isAutoPush reports whether k's document has an auto binding that pushes,
// reading each scope's list once per tick. A scope past maxScopes, or one that
// cannot be read, counts as holding none: its changes are consumed, and its
// documents wait for a manual or scheduled sync.
func (p *DocumentSyncPusher) isAutoPush(ctx context.Context, cache map[syncPushScope]map[string]bool, k syncPushDoc, overflow *int) bool {
	sk := syncPushScope{tenant: k.tenant, scope: k.scope, scopeID: k.scopeID}
	docs, ok := cache[sk]
	if !ok {
		if len(cache) >= syncPushMaxScopes {
			cache[sk] = nil // counted once; the cap is already passed
			*overflow++
			return false
		}
		docs = p.autoPushDocuments(ctx, sk)
		cache[sk] = docs
	}
	return docs[k.doc]
}

func (p *DocumentSyncPusher) autoPushDocuments(ctx context.Context, sk syncPushScope) map[string]bool {
	key, ok := docScopeKeyFor(sk.tenant, store.MemoryScope(sk.scope), sk.scopeID)
	if !ok {
		return nil
	}
	res, err := p.d.sqlRead(noWrites(ctx), key, `SELECT document_id FROM document_sync_bindings
		WHERE auto <> 0 AND direction IN (?, ?) AND state NOT IN (?, ?)`,
		[]any{syncDirectionPush, syncDirectionBoth, syncStateRemoteGone, syncStateNeedsReauth})
	if err != nil {
		if !schemaMissing(err) {
			p.logger.WarnContext(ctx, "document sync push: reading a scope's bindings failed", "tenant", sk.tenant, "scope", sk.scope, "err", err)
		}
		return nil
	}
	out := make(map[string]bool, len(res.Rows))
	for _, r := range res.Rows {
		out[asStr(r[0])] = true
	}
	return out
}

// syncOne syncs one changed document unless its text is what the last sync
// left.
func (p *DocumentSyncPusher) syncOne(ctx context.Context, c syncPushCandidate) {
	ctx, cancel := context.WithTimeout(ctx, syncPushSyncTimeout)
	defer cancel()
	skip := func(reason string) {
		p.logger.DebugContext(ctx, "document sync push: skipped", "tenant", c.tenant, "scope", c.scope, "document_id", c.doc, "reason", reason)
	}
	key, ok := docScopeKeyFor(c.tenant, store.MemoryScope(c.scope), c.scopeID)
	if !ok {
		skip("scope cannot be keyed")
		return
	}
	mscope := store.MemoryScope(c.scope)
	b, bound, err := p.d.triggerBinding(ctx, key, SyncTarget{DocumentID: c.doc})
	if err != nil {
		p.logger.WarnContext(ctx, "document sync push: reading the binding failed (the next manual or scheduled sync carries the change)",
			"tenant", c.tenant, "scope", c.scope, "document_id", c.doc, "err", err)
		return
	}
	if !bound || !b.Auto || b.Direction == syncDirectionPull {
		skip("unbound, or no longer auto push, since the feed was read")
		return
	}
	// A peer push writes only the peer, so it cannot loop; a git, Skybits or
	// Google Docs binding keeps a hash of what it last saw here.
	gitKind := b.Kind == config.DocumentSourceKindGit || config.IsMCPDocumentSourceKind(b.Kind)
	if gitKind {
		h, ok := p.localHash(ctx, c.tenant, key, mscope, c.doc)
		switch {
		case ok && h == b.LocalHash:
			skip("text unchanged since the binding's last sync")
			return
		case ok && h == p.lastAfter(c.syncPushDoc, b.LocalHash):
			skip("text unchanged since this pusher's last sync")
			return
		}
	}
	res, err := p.d.SyncFromTrigger(ctx, SyncTarget{TenantID: c.tenant, Scope: c.scope, ScopeID: c.scopeID, DocumentID: c.doc})
	switch {
	case err != nil:
		p.logger.WarnContext(ctx, "document sync push: not synced", "tenant", c.tenant, "scope", c.scope, "document_id", c.doc, "err", err)
		return
	case res.IsError:
		// The answer names documents and states, never a token or a body.
		p.logger.WarnContext(ctx, "document sync push: sync refused or failed (the next manual or scheduled sync carries the change)",
			"tenant", c.tenant, "scope", c.scope, "document_id", c.doc, "result", truncateForLog(res.Text))
		return
	}
	p.logger.InfoContext(ctx, "document sync push: synced", "tenant", c.tenant, "scope", c.scope, "document_id", c.doc, "direction", b.Direction)
	if p.synced != nil {
		p.synced()
	}
	// Only a sync that also pulls writes here, so only it needs the text it
	// left remembered. A push writes nothing here, and the local_hash it records
	// is the text it read: remembering a hash taken now would cover an edit
	// made since that read, and that edit would never be pushed. (A both-ways
	// sync keeps that window; its pull's own writes must not loop.)
	if !gitKind || b.Direction != syncDirectionBoth {
		return
	}
	h, ok := p.localHash(ctx, c.tenant, key, mscope, c.doc)
	nb, bound, err := p.d.triggerBinding(ctx, key, SyncTarget{DocumentID: c.doc})
	if !ok || err != nil || !bound {
		return
	}
	p.mu.Lock()
	p.after[c.syncPushDoc] = syncPushAfter{hash: h, bindingHash: nb.LocalHash}
	p.mu.Unlock()
}

// lastAfter is the text this pusher's last sync of k left, while the binding
// still holds the local_hash that sync recorded; "" otherwise.
func (p *DocumentSyncPusher) lastAfter(k syncPushDoc, bindingHash string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.after[k]
	if !ok || a.bindingHash != bindingHash {
		return ""
	}
	return a.hash
}

// localHash is the hash a git sync records for the document's text.
//
// Chunk bodies are keyed on the run identity's tenant (readBody), and the
// pusher ticks on the server's background ctx, which has none: without the
// feed's tenant stamped here every body read as empty, so every edit hashed
// the same as the text this pusher saw after its first sync, and was skipped
// until a restart cleared that memory.
//
// The hash is taken with no access-control set, so every embed expands, while
// a sync hashes under its subject's set. For a document embedding text its
// subject cannot read the two differ, and each change to it costs one sync that
// writes nothing: harmless, so they are not aligned.
func (p *DocumentSyncPusher) localHash(ctx context.Context, tenant string, key sqlmem.ScopeKey, mscope store.MemoryScope, docID string) (string, bool) {
	ctx = tools.WithRunIdentity(noWrites(ctx), tools.RunIdentityValue{TenantID: tenant})
	local, err := p.d.gitLocalSnapshot(ctx, key, mscope, docID, p.d.bindingImagesNoProvision(ctx, key, docID))
	if err != nil {
		p.logger.DebugContext(ctx, "document sync push: hashing the document failed",
			"tenant", tenant, "scope", string(mscope), "document_id", docID, "err", err)
		return "", false
	}
	return sha256Hex(local.text), true
}

// truncateForLog bounds a result quoted in a log line.
func truncateForLog(s string) string {
	const max = 300
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
