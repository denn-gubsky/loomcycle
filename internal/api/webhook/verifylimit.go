package webhook

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// The limit on deliveries that fail verification (authguard.Deliveries). The
// definition's own rate_limit counts only deliveries that passed it. An address
// that fails too often at a webhook gets 429 there, before its body is read and
// before a secret is resolved or compared.
//
// Every refusal an unauthenticated sender gets as 404 counts, and a name that
// takes no deliveries has the same limit as one that does, so that a 429 on a
// name does not say that it exists.

// verdictRejectedPaused is a delivery refused unverified: its address failed too
// often at the webhook.
const verdictRejectedPaused = "rejected_paused"

// pausedError is verify's refusal to check a delivery from a paused address.
type pausedError struct{ left time.Duration }

func (e *pausedError) Error() string {
	return fmt.Sprintf("too many failed deliveries from this address; paused for %s", e.left)
}

// liveDelivery is what a failure at a webhook that takes deliveries is counted
// by. whKey, not the requested URL: every tenant prefix that falls through to a
// shared webhook reaches the same secret. With defID a new version starts at
// zero, so a repaired definition works at once. A webhook without
// authentication has no failures to limit.
func liveDelivery(ctx context.Context, whKey, defID string, a config.WebhookAuth) authguard.Delivery {
	if strings.EqualFold(strings.TrimSpace(a.Kind), "none") {
		return authguard.Delivery{}
	}
	return authguard.Delivery{Webhook: whKey + "\x00" + defID, Live: true, Source: clientAddr(ctx)}
}

// clientAddr is the client address withClient put in ctx, "" when there is none.
func clientAddr(ctx context.Context) string {
	if ip := authz.SourceIPFrom(ctx); ip != nil {
		return ip.String()
	}
	return ""
}

// refuseAbsent answers a delivery to a name that takes none: unknown, or whKey's
// inert definition. ctx is withClient's.
func (rec *Receiver) refuseAbsent(ctx context.Context, w http.ResponseWriter, r *http.Request, span trace.Span, whKey, verdict string) {
	from := authguard.Delivery{Webhook: r.URL.Path, Source: clientAddr(ctx)}
	if rec.refusePaused(w, span, whKey, rec.failures.Paused(from)) {
		return
	}
	rec.readDelivery(w, r, 0) // read as a live webhook's would be
	rec.refuseUnverified(ctx, w, span, whKey, verdict, from)
}

// refuseUnverified counts a delivery that could not be verified at all, and
// answers it as an unknown name.
func (rec *Receiver) refuseUnverified(ctx context.Context, w http.ResponseWriter, span trace.Span, whKey, verdict string, from authguard.Delivery) {
	check, left := rec.failures.Begin(ctx, from)
	if check == nil {
		rec.refusePaused(w, span, whKey, left)
		return
	}
	rec.noteFailure(check.Failed(), from)
	rec.finish(span, whKey, "", verdict, "")
	writeUnknownWebhook(w)
}

// refusePaused answers 429 when left, how long the address stays paused, is not
// 0, and reports whether it did.
func (rec *Receiver) refusePaused(w http.ResponseWriter, span trace.Span, whKey string, left time.Duration) bool {
	if left <= 0 {
		return false
	}
	rec.finish(span, whKey, "", verdictRejectedPaused, "")
	writePaused(w, left)
	return true
}

// writePaused is the rate limit's own answer. Retry-After is rounded up: a
// sender that waits for it finds the pause over.
func writePaused(w http.ResponseWriter, left time.Duration) {
	writeRetryAfter(w, left+time.Second-1)
}

// noteFailure warns of a failure the operator should hear of. A made-up name is
// not worth a line, and would let anyone write to the log at will.
func (rec *Receiver) noteFailure(f authguard.Failure, from authguard.Delivery) {
	if !from.Live || !f.Notable() {
		return
	}
	rec.logger.Warn("webhook: many deliveries fail verification; an address that keeps failing gets 429 without being checked. Check the secret on both sides",
		"webhook", webhookOf(from), "source", from.Source, "failures", f.Total, "window", authguard.FailureWindow.String(), "paused_for", f.Paused.String())
}

// sawWrongBearer tells the server's search for guessing spread over many
// addresses. Only of a bearer: an HMAC differs with every body, so a sender
// with one wrong secret would look like one that tries many. Accepted
// deliveries are not reported, since a sender is no user who signed in.
func (rec *Receiver) sawWrongBearer(a config.WebhookAuth, headerGet func(string) string, from authguard.Delivery) {
	if rec.saw == nil || !strings.EqualFold(strings.TrimSpace(a.Kind), "bearer") {
		return
	}
	got, prefix := presentedBearer(a, headerGet)
	rec.saw(authguard.Sighting{Surface: authguard.SurfaceWebhook, Target: authguard.WebhookTarget(webhookOf(from)),
		Source: from.Source, Credential: strings.TrimPrefix(got, prefix), Result: authguard.Wrong})
}

// webhookOf is the webhook's key (webhookKey, teamWebhookKey), which holds its
// tenant, without the version.
func webhookOf(from authguard.Delivery) string {
	key, _, _ := strings.Cut(from.Webhook, "\x00")
	return key
}
