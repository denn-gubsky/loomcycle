package sqlmem

import (
	"context"
	"sync"
)

// absent_reads.go — reads that leave a scope uncreated (RFC JM §2).
//
// Every entry point provisions the scope it is given, which on postgres is two
// schemas, two login roles and some forty tables. So asking for the documents of
// a user who has none created a home for them, and a deployment held one per user
// who ever opened a page.
//
// A read under ReadsCreateNothing of a doc plane that does not exist is answered
// from the stand-in instead: one doc plane per database that is provisioned like
// any other and holds no row, ever. The statement still runs, so its columns, its
// aggregates and its errors are exactly those of an empty scope, and no caller has
// to know the shape of an empty answer.
//
// The stand-in is shared by every tenant, so nothing may be written to it: under
// the same context a write to a plane that does not exist is refused
// (ErrPlaneAbsent), and the stand-in's key is not one a caller can name.
//
// SQL a caller wrote never runs there either: on postgres every session of the
// stand-in has the same login role, and a role sees its other sessions' statements
// (pg_stat_activity). QueryCapped and QueryCappedShadowed, which run such SQL, do
// not redirect; they create the scope, as sql_query does.

// standInKey addresses the stand-in. The run scope is what every durable-scope
// surface already leaves out: no registry row, no GC, no snapshot, no listing.
// Run ids are the runtime's own and never look like this one.
var standInKey = ScopeKey{Tenant: defaultTenantKey, Scope: runScope, ScopeID: "stand-in-for-absent-scopes", plane: planeDoc}

type absentReadsCtxKey struct{}

// absentReads is one read's view of which scopes exist. The answer "absent" is
// kept for the whole read, so a scope created meanwhile does not appear half way.
type absentReads struct {
	docTables []string
	mu        sync.Mutex
	absent    map[string]bool // by memoID
}

// ReadsCreateNothing marks ctx as belonging to a read: on the doc plane, a scope
// that does not exist reads as empty and stays uncreated. docTables are the
// consumer's tables: a scope from before the planes split holds them on its agent
// plane, and it exists.
func ReadsCreateNothing(ctx context.Context, docTables []string) context.Context {
	return context.WithValue(ctx, absentReadsCtxKey{}, &absentReads{docTables: docTables, absent: map[string]bool{}})
}

// ScopesMayBeCreated undoes ReadsCreateNothing, for a write made inside a read's
// context.
func ScopesMayBeCreated(ctx context.Context) context.Context {
	if absentReadsOf(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, absentReadsCtxKey{}, (*absentReads)(nil))
}

func absentReadsOf(ctx context.Context) *absentReads {
	r, _ := ctx.Value(absentReadsCtxKey{}).(*absentReads)
	return r
}

// StandIn returns the key a read of key goes to instead, and true, when ctx is
// marked by ReadsCreateNothing and key's doc plane does not exist. The caller
// provisions its tables there as it would on key. false: key is read as it is.
func (m *Manager) StandIn(ctx context.Context, key ScopeKey) (ScopeKey, bool, error) {
	if err := key.validate(); err != nil {
		return key, false, err
	}
	reads, k := absentReadsOf(ctx), m.onPlane(key)
	if reads == nil || !k.isDoc() || k.Scope == runScope || m.backend.planeInUse(k) {
		return key, false, nil
	}
	id := k.memoID()
	reads.mu.Lock()
	defer reads.mu.Unlock()
	absent, known := reads.absent[id]
	if !known {
		there, err := m.backend.scopeExists(ctx, k)
		if err != nil {
			return key, false, err
		}
		if !there {
			held, err := m.backend.agentTables(ctx, k.wholeScope(), reads.docTables)
			if err != nil {
				return key, false, err
			}
			there = len(held) > 0
		}
		if !there {
			if err := m.backend.refuseMissing(ctx, k); err != nil {
				return key, false, err
			}
		}
		absent = !there
		reads.absent[id] = absent
	}
	if absent {
		return standInKey, true, nil
	}
	return key, false, nil
}

// refuseAbsent refuses a write made by a read to a scope that does not exist.
func (m *Manager) refuseAbsent(ctx context.Context, key ScopeKey) error {
	_, absent, err := m.StandIn(ctx, key)
	if err == nil && absent {
		return ErrPlaneAbsent
	}
	return err
}
