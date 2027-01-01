package sqlshared

import (
	"cmp"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ChannelHookCandidate is a message a hook worker may claim.
type ChannelHookCandidate struct {
	Key        store.ChannelMessageKey
	HookTenant string
}

// PickChannelHookWork chooses up to limit messages for a claim within share,
// and returns them by id. read returns up to limit claimable messages, oldest
// first, of every tenant but those in tenants and every channel but those in
// channels; it leases nothing, so it may return a message already picked.
func PickChannelHookWork(limit int, share store.ChannelHookShare, read func(limit int, tenants []string, channels []store.ChannelHookChannel) ([]ChannelHookCandidate, error)) ([]ChannelHookCandidate, error) {
	tenants, channels := heldCounts(share.Tenants), heldCounts(share.Channels)
	// First one message for each tenant that holds none, then up to the bound.
	// Without the first pass, tenants with old backlogs would take back every
	// slot they free, and a newcomer would wait for the backlogs to end.
	bounds := []int{0}
	if share.PerTenant > 0 {
		bounds = []int{1, share.PerTenant}
	}
	picked := map[store.ChannelMessageKey]bool{}
	var out []ChannelHookCandidate
	for _, perTenant := range bounds {
		for len(out) < limit {
			// limit, not what is left of it: at most len(out) of these are
			// picked already.
			cands, err := read(limit, atBound(tenants, perTenant), atBound(channels, share.PerChannel))
			if err != nil {
				return nil, err
			}
			passedOver := false
			for _, c := range cands {
				ch := store.ChannelHookChannel{HookTenant: c.HookTenant, Channel: c.Key.Channel}
				switch {
				case len(out) == limit || picked[c.Key]:
					continue
				case full(tenants[c.Key.TenantID], perTenant) || full(channels[ch], share.PerChannel):
					passedOver = true
					continue
				}
				picked[c.Key] = true
				tenants[c.Key.TenantID]++
				channels[ch]++
				out = append(out, c)
			}
			// Read again only when a tenant or a channel that reached its bound
			// here may have hidden another's messages. Each such read took a
			// message of it and the next leaves it out, so they end.
			if !passedOver || len(cands) < limit {
				break
			}
		}
	}
	slices.SortFunc(out, func(a, b ChannelHookCandidate) int { return cmp.Compare(a.Key.ID, b.Key.ID) })
	return out, nil
}

func full(n, bound int) bool { return bound > 0 && n >= bound }

func heldCounts[K comparable](m map[K]int) map[K]int {
	out := make(map[K]int, len(m))
	for k, n := range m {
		out[k] = n
	}
	return out
}

// atBound returns the keys at their bound. Never nil: Postgres reads a nil
// slice as a NULL array, which excludes every row.
func atBound[K comparable](held map[K]int, bound int) []K {
	out := []K{}
	for k, n := range held {
		if full(n, bound) {
			out = append(out, k)
		}
	}
	return out
}
