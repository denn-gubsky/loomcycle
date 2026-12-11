package tools

import "slices"

// WebhookGrant is the outbound webhooks a run may call through the Webhook
// tool (RFC HX D7): exact names, no patterns.
//
// Zero grants nothing. A run's grant is its agent definition's `webhooks:`
// list; a spawned child's is that list narrowed to its parent's
// (NarrowWebhookGrant), so no sub-agent calls a webhook its parent may not.
type WebhookGrant struct {
	Names []string
}

// Allows reports whether name is granted.
func (g WebhookGrant) Allows(name string) bool {
	return name != "" && slices.Contains(g.Names, name)
}

// NarrowWebhookGrant is a spawned child's grant: the names its own definition
// lists that its parent's run also holds, in the child's order. A parent that
// holds none passes none on, whatever the child's definition lists.
func NarrowWebhookGrant(parent, own WebhookGrant) WebhookGrant {
	var out []string
	for _, n := range own.Names {
		if parent.Allows(n) && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return WebhookGrant{Names: out}
}
