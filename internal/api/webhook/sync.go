package webhook

import (
	"context"
	"errors"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// syncDeliveryTimeout bounds the sync a delivery starts: it runs after the
// answer, detached, and must not hold a goroutine past a remote that does not
// answer.
const syncDeliveryTimeout = 2 * time.Minute

// deliverSync is the RFC IC P4 `delivery: sync`: a verified delivery syncs the
// bound document or folder the definition names, instead of starting a run.
//
// The target, the tenant and the author the sync acts as are the
// definition's; nothing in the body reaches them (payload_mapping is refused
// on this delivery when the def is written). The sync runs after the answer,
// detached like an async spawn, because a git clone outlasts a sender's
// patience; the answer is 202 accepted, and how the sync went is in the
// binding's state, its audit line and the log. A redelivery inside the
// replay window is acked without a second sync; one after it syncs again,
// which writes nothing when nothing changed.
func (rec *Receiver) deliverSync(ctx context.Context, w http.ResponseWriter, span trace.Span, name, whKey, did string, dk deliveryKeys, held *heldKeys, wd config.Webhook, static bool) {
	if rec.docSync == nil || wd.DocumentSync == nil {
		rec.releaseHeld(ctx, name, held)
		rec.finish(span, whKey, did, "rejected_no_runner", "")
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable", "")
		return
	}
	if err := syncDeliveryAuthor(wd, static); err != nil {
		rec.releaseHeld(ctx, name, held)
		rec.finish(span, whKey, did, verdictRejectedTeamStart, "")
		rec.logger.Warn("webhook: sync delivery refused", "webhook", name, "err", err)
		writeError(w, http.StatusForbidden, "invalid_run", "")
		return
	}
	t := wd.DocumentSync
	in := runner.DocumentSyncInput{
		TenantID: wd.TenantID, Scope: t.Scope,
		DocumentID: t.DocumentID, UnderPath: t.UnderPath, Direction: t.Direction,
		ACLOwner: wd.ACLOwner, AllowedDirections: wd.DocumentSync.AuthorGrant,
	}
	rec.dedup.recordAccepted(dk)
	rec.finish(span, whKey, did, verdictAccepted, "")
	writeJSON(w, http.StatusAccepted, map[string]string{
		"webhook_name": name,
		"delivery_id":  did,
		"delivery":     "sync",
	})
	runCtx := deliveryRunCtx(ctx)
	safego.Go(runCtx, "webhook.document_sync", func() {
		sctx, cancel := context.WithTimeout(runCtx, syncDeliveryTimeout)
		defer cancel()
		out, err := rec.docSync.SyncDocument(sctx, in)
		switch {
		case err != nil:
			rec.logger.Warn("webhook: sync delivery did not sync", "webhook", name, "tenant", wd.TenantID, "err", err)
		case !out.OK:
			rec.logger.Warn("webhook: sync delivery refused or failed", "webhook", name, "tenant", wd.TenantID, "result", out.Message)
		default:
			rec.logger.Info("webhook: sync delivery synced", "webhook", name, "tenant", wd.TenantID)
		}
	})
}

// syncDeliveryAuthor refuses a runtime-written sync webhook that records no
// author: with none, the sync would act as the binding's subject, which only
// the operator's yaml may ask for (security review of P4, finding 1).
func syncDeliveryAuthor(wd config.Webhook, static bool) error {
	if wd.ACLOwner == nil && !static {
		return errors.New("a runtime-written sync webhook records no author to act as")
	}
	return nil
}
