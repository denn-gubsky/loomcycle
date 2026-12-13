package erasure

import "context"

// Outbound webhook deliveries (RFC HX P3) keep the run's user and the body an
// agent wrote on that user's behalf, and they outlive the run. They are the
// operational record of the subject's runs, like its interrupts, so they go
// in tier 2 beside them: every state (queued, delivered, failed, dead) is the
// subject's, and deleting a queued one means it is never sent.

const outboundDeliveryPlane = "outbound_webhook_deliveries"

// retainedOutboundSent says what deleting the rows cannot reach.
const retainedOutboundSent = "a delivery already sent left its body with the webhook's receiver, " +
	"outside this deployment, and is not touched. A worker attempting one of the subject's queued " +
	"deliveries at the moment of the erasure may still send it once: deleting the row stops every " +
	"later attempt, not one already on the wire."

// eraseOutboundDeliveries counts the subject's deliveries in the tenant on a
// dry run, and otherwise deletes them. Execute's step.
func (s *Service) eraseOutboundDeliveries(ctx context.Context, tenant, subject string, dryRun bool, res *Result, fail func(string, error)) {
	var (
		n   int
		err error
	)
	if dryRun {
		n, err = s.Store.OutboundDeliveryCountForUser(ctx, tenant, subject)
	} else {
		n, err = s.Store.OutboundDeliveryDeleteForUser(ctx, tenant, subject)
	}
	if err != nil {
		fail(outboundDeliveryPlane, err)
		return
	}
	res.Deleted[outboundDeliveryPlane] = n
	if n > 0 {
		res.Retained[outboundDeliveryPlane+"_sent"] = retainedOutboundSent
	}
}
