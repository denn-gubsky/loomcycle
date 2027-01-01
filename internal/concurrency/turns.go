package concurrency

import "slices"

// turns is the order a queue serves its (tenant, user) buckets in: tenants take
// turns, and on a tenant's turn its users do. A flat round over users gave a
// tenant as many turns as it had users waiting, so one with 500 of them got a
// hundred times the slots of one with 5. With one tenant it is that flat round.
//
// It holds only non-empty buckets; B is a bucket pointer. Callers guard it with
// their queue's lock.
type turns[B comparable] struct {
	byTenant map[string]*tenantTurns[B]
	ring     []*tenantTurns[B] // in the order they will be served
}

// tenantTurns is one tenant's buckets, in the order they will be served.
type tenantTurns[B comparable] struct {
	tenant string
	ring   []B
}

// add puts a bucket that just became non-empty at the back of its tenant's
// round, and a tenant that had none at the back of the tenants': it waits one
// full round, the same as one that was just served.
func (t *turns[B]) add(tenant string, b B) {
	tt := t.byTenant[tenant]
	if tt == nil {
		if t.byTenant == nil {
			t.byTenant = map[string]*tenantTurns[B]{}
		}
		tt = &tenantTurns[B]{tenant: tenant}
		t.byTenant[tenant] = tt
		t.ring = append(t.ring, tt)
	}
	tt.ring = append(tt.ring, b)
}

// drop takes out a bucket emptied by a cancel. Everything else keeps its place:
// a cancel must not cost the others their turn.
func (t *turns[B]) drop(tenant string, b B) {
	tt := t.byTenant[tenant]
	if tt == nil {
		return
	}
	if i := slices.Index(tt.ring, b); i >= 0 {
		tt.ring = slices.Delete(tt.ring, i, i+1)
	}
	if len(tt.ring) == 0 {
		delete(t.byTenant, tenant)
		if i := slices.Index(t.ring, tt); i >= 0 {
			t.ring = slices.Delete(t.ring, i, i+1)
		}
	}
}

// served records that bucket j of tenant i had its turn: both go to the back of
// their round, or leave it when empty says the bucket holds no more.
func (t *turns[B]) served(i, j int, empty bool) {
	tt := t.ring[i]
	b := tt.ring[j]
	tt.ring = slices.Delete(tt.ring, j, j+1)
	if !empty {
		tt.ring = append(tt.ring, b)
	}
	t.ring = slices.Delete(t.ring, i, i+1)
	if len(tt.ring) == 0 {
		delete(t.byTenant, tt.tenant)
	} else {
		t.ring = append(t.ring, tt)
	}
}

// ahead counts the waiters served before the one that has idx turns of its own
// bucket b ahead of it. size is how many wait in a bucket.
func (t *turns[B]) ahead(tenant string, b B, idx int, size func(B) int) int {
	tt := t.byTenant[tenant]
	if tt == nil {
		return 0
	}
	// Each level is the same count: whoever has its turn before ours is served
	// once more than we are by then, whoever has it after us as often.
	before := func(ours int, sizes []int, at int) int {
		n := ours
		for i, s := range sizes {
			switch {
			case i < at:
				n += min(s, ours+1)
			case i > at:
				n += min(s, ours)
			}
		}
		return n
	}
	sizes := func(tt *tenantTurns[B]) (each []int, total int) {
		for _, x := range tt.ring {
			each = append(each, size(x))
			total += size(x)
		}
		return each, total
	}
	each, _ := sizes(tt)
	inTenant := before(idx, each, slices.Index(tt.ring, b))
	totals := make([]int, len(t.ring))
	for i, x := range t.ring {
		_, totals[i] = sizes(x)
	}
	return before(inTenant, totals, slices.Index(t.ring, tt))
}
