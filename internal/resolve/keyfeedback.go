package resolve

import (
	"strings"
	"time"
)

// Runtime feedback by whose key a call was made with.
//
// A 429 is about the account behind a key, and most other failures are only
// known to be true for the caller that met them. The matrix holds what the
// operator's key met, together with what a probe learned (reachable, listed),
// which holds for everyone. What a tenant's own key met is kept here, under
// that key's owner, so a tenant that exhausts its account cools the model for
// itself and for no one else, and is not kept off a model by the operator's
// rate limit.
//
// An owner is an opaque string the server builds from the credential the run
// resolves to; "" is the operator's key.

// ownKeyStallTTL bounds a stall met on an owner's own key. The operator's is
// cleared by the next successful probe, and so is this one, but a provider the
// operator holds no key for is never probed. It is the default probe interval.
const ownKeyStallTTL = 15 * time.Minute

// ownProviderOwner marks the owner of a provider a tenant brought itself (RFC
// IU). The matrix knows nothing of such a provider, and an operator's provider
// of the same id has nothing to do with it.
const ownProviderOwner = "own-provider\x00"

// OwnProviderOwner is the owner to give a tenant's own provider in
// AgentRequest.KeyOwners.
func OwnProviderOwner(tenant string) string { return ownProviderOwner + tenant }

func isOwnProvider(owner string) bool { return strings.HasPrefix(owner, ownProviderOwner) }

type keyFeedbackKey struct{ owner, provider, model string }

type keyFeedback struct {
	stalledUntil     time.Time
	rateLimitedUntil time.Time
	lastError        string
}

func (f keyFeedback) stalled(now time.Time) bool     { return now.Before(f.stalledUntil) }
func (f keyFeedback) rateLimited(now time.Time) bool { return now.Before(f.rateLimitedUntil) }
func (f keyFeedback) live(now time.Time) bool        { return f.stalled(now) || f.rateLimited(now) }

// MarkStalledFor is MarkStalled for a call made with owner's key.
func (r *Resolver) MarkStalledFor(owner, provider, model, reason string) {
	if owner == "" {
		r.MarkStalled(provider, model, reason)
		return
	}
	r.updateKeyFeedback(owner, provider, model, func(f *keyFeedback, now time.Time) {
		f.stalledUntil, f.lastError = now.Add(ownKeyStallTTL), reason
	})
}

// MarkRateLimitedFor is MarkRateLimited for a call made with owner's key.
func (r *Resolver) MarkRateLimitedFor(owner, provider, model string, retryAfter time.Duration) {
	if owner == "" {
		r.MarkRateLimited(provider, model, retryAfter)
		return
	}
	if retryAfter <= 0 {
		retryAfter = defaultRateLimitCooldown
	}
	r.updateKeyFeedback(owner, provider, model, func(f *keyFeedback, now time.Time) {
		f.rateLimitedUntil = now.Add(retryAfter)
	})
}

// ClearStallFor is ClearStall for a call made with owner's key. Like it, it
// leaves a rate-limit cooldown to run out.
func (r *Resolver) ClearStallFor(owner, provider, model string) {
	if owner == "" {
		r.ClearStall(provider, model)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	k := keyFeedbackKey{owner, provider, model}
	f, ok := r.keyFeedback[k]
	if !ok {
		return
	}
	f.stalledUntil, f.lastError = time.Time{}, ""
	r.putKeyFeedbackLocked(k, f, time.Now())
}

// updateKeyFeedback applies set to one entry and drops the entries that have
// run out, so the map holds only pairs that failed within the last TTL.
func (r *Resolver) updateKeyFeedback(owner, provider, model string, set func(*keyFeedback, time.Time)) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, f := range r.keyFeedback {
		if !f.live(now) {
			delete(r.keyFeedback, k)
		}
	}
	k := keyFeedbackKey{owner, provider, model}
	f := r.keyFeedback[k]
	set(&f, now)
	r.putKeyFeedbackLocked(k, f, now)
}

func (r *Resolver) putKeyFeedbackLocked(k keyFeedbackKey, f keyFeedback, now time.Time) {
	if !f.live(now) {
		delete(r.keyFeedback, k)
		return
	}
	if r.keyFeedback == nil {
		r.keyFeedback = map[keyFeedbackKey]keyFeedback{}
	}
	r.keyFeedback[k] = f
}

// clearProbedKeyStallsLocked drops the owners' stalls of a model a probe has
// just listed, as SetReachable drops the operator's: the model is back.
func (r *Resolver) clearProbedKeyStallsLocked(provider string, listed map[string]bool) {
	now := time.Now()
	for k, f := range r.keyFeedback {
		if k.provider == provider && listed[k.model] {
			f.stalledUntil, f.lastError = time.Time{}, ""
			r.putKeyFeedbackLocked(k, f, now)
		}
	}
}

// HasFeedback reports whether any call to provider, on any key, is held
// against one of its models now. While it is false whose key a run uses makes
// no difference to its resolution, so the server looks owners up (a credential
// store read) only for a provider this answers true for.
func (r *Resolver) HasFeedback(provider string) bool {
	now := time.Now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	for k, f := range r.keyFeedback {
		if k.provider == provider && f.live(now) {
			return true
		}
	}
	if avail, ok := r.matrix[provider]; ok {
		for _, st := range avail.Models {
			if st.Stalled || (st.RateLimited && now.Before(st.RateLimitedUntil)) {
				return true
			}
		}
	}
	return false
}

// SetOwnKeyOnly records a provider the operator holds no key for but a run with
// its own key can call. It is excluded for everyone else. Nothing probes it, so
// its models are not known: a concrete model is tried, and a model pattern has
// no catalogue to match and is passed over.
func (r *Resolver) SetOwnKeyOnly(provider, reason string) { r.setExcluded(provider, reason, true) }

// OwnKeyOnly reports whether only a run with its own key can call provider.
func (r *Resolver) OwnKeyOnly(provider string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	avail, ok := r.matrix[provider]
	return ok && avail.OwnKeyOnly
}

// SetKeyRefused records that a provider answered the probe and refused the
// operator's key. It is unreachable for every run on that key; a run with its
// own key still tries it. The prior model list is kept, as on any failed probe.
func (r *Resolver) SetKeyRefused(provider, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setReachableLocked(provider, false, nil, reason)
	r.matrix[provider].KeyRefused = true
}

// OwnKeyDecides reports whether provider can be called only with a run's own
// key: the operator holds none, or the one it holds is refused.
func (r *Resolver) OwnKeyDecides(provider string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	avail, ok := r.matrix[provider]
	return ok && avail.ownKeyDecides()
}

func (a *Availability) ownKeyDecides() bool { return a.OwnKeyOnly || a.KeyRefused }

// usableLocked reports whether a listed model is neither stalled nor cooling
// for owner's key. Caller holds r.mu.
func (r *Resolver) usableLocked(owner, provider, model string, st ModelStatus, now time.Time) bool {
	if owner != "" {
		return !r.keyFeedback[keyFeedbackKey{owner, provider, model}].live(now)
	}
	return !st.Stalled && !(st.RateLimited && now.Before(st.RateLimitedUntil))
}

// SnapshotFor is Snapshot as the holder of owners sees it: a provider with an
// owner (provider → owner) carries that owner's stalls and cooldowns in place
// of the operator's.
func (r *Resolver) SnapshotFor(owners map[string]string) map[string]Availability {
	out := r.Snapshot()
	now := time.Now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	for provider, owner := range owners {
		if owner == "" {
			continue
		}
		if isOwnProvider(owner) {
			out[provider] = Availability{OwnKeyOnly: true}
		}
		if a := out[provider]; a.ownKeyDecides() {
			// Usable to this caller. What is known of it is the caller's own
			// calls and, with the operator's key refused, the last list.
			a.Excluded, a.Reachable, a.LastError = false, true, ""
			if a.OwnKeyOnly {
				a.Models = map[string]ModelStatus{}
			}
			for model := range a.Models {
				a.Models[model] = ModelStatus{Listed: true}
			}
			for k := range r.keyFeedback {
				if k.owner == owner && k.provider == provider {
					a.Models[k.model] = ModelStatus{Listed: true}
				}
			}
			out[provider] = a
		}
		for model, st := range out[provider].Models {
			f := r.keyFeedback[keyFeedbackKey{owner, provider, model}]
			own := ModelStatus{Listed: st.Listed, Stalled: f.stalled(now), LastError: f.lastError}
			if f.rateLimited(now) {
				own.RateLimited, own.RateLimitedUntil = true, f.rateLimitedUntil
			}
			out[provider].Models[model] = own
		}
	}
	return out
}
