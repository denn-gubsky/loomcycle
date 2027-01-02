package webhook

import (
	"context"
	"errors"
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
// that fails too often at a name is paused there, and what fails from it then
// gets 429 in place of 404.
//
// A right delivery still gets through, because the address may be one that many
// senders share. That takes a secret long enough to need no limit
// (authguard.DeliveryCheck.Checks); with a shorter one the address is checked for only so
// many failures. Only failures at the same webhook count for this, never those
// at a webhook of the same name in another tenant.
//
// A sender must not learn from the limit which names exist. So the answer goes
// by failures at the name in the URL alone; every refusal that is answered 404
// counts; a pause does not shorten a refusal's work; and nothing about the
// definition ends it.

// verdictRejectedPaused is a delivery refused unchecked: its address is paused
// at a webhook whose secret is too short to go on checking it.
const verdictRejectedPaused = "rejected_paused"

// verdictClientGone is a delivery whose sender did not wait for the answer.
const verdictClientGone = "client_gone"

var (
	// errPausedUnchecked is verify's answer for a delivery refused unchecked.
	errPausedUnchecked = errors.New("too many failed deliveries from this address")
	// errSenderGone: the sender left while it waited for its turn to be checked.
	errSenderGone = errors.New("the sender left before its delivery was checked")
)

// deliveryFrom is what a failure of r is counted by. ctx is withClient's. whKey
// is the webhook that r reached, "" for none.
func deliveryFrom(ctx context.Context, r *http.Request, whKey string) authguard.Delivery {
	name := "webhook/" + r.PathValue("name")
	if team := r.PathValue("team"); team != "" {
		name = "team/" + team + "/" + r.PathValue("name")
	}
	from := authguard.Delivery{Name: name, Webhook: whKey}
	if ip := authz.SourceIPFrom(ctx); ip != nil {
		from.Source = ip.String()
	}
	return from
}

// refuseUnread counts and answers a delivery that readDelivery did not keep: to
// a name that takes none, or with a body over the limit. It presented no secret
// that was looked at, so it counts at the name only.
func (rec *Receiver) refuseUnread(ctx context.Context, w http.ResponseWriter, span trace.Span, whKey, verdict string, from authguard.Delivery) {
	from.Webhook = ""
	var paused time.Duration
	if check := rec.failures.Begin(ctx, from); check != nil {
		paused = check.Paused
		check.Failed()
	}
	rec.finish(span, whKey, "", verdict, "")
	writeRefused(w, paused)
}

// writeRefused answers a delivery that did not verify: as an unknown name, or
// 429 from an address that was paused before it. Retry-After is rounded up: a
// sender that waits for it finds the pause over.
func writeRefused(w http.ResponseWriter, paused time.Duration) {
	if paused > 0 {
		writeRetryAfter(w, paused+time.Second-1)
		return
	}
	writeUnknownWebhook(w)
}

// noteFailure warns of a failure the operator should hear of.
func (rec *Receiver) noteFailure(f authguard.Failure, from authguard.Delivery) {
	if !f.Notable() {
		return
	}
	rec.logger.Warn("webhook: many deliveries fail verification; an address that keeps failing is paused. Check the secret on both sides",
		"webhook", from.Webhook, "source", from.Source, "failures", f.Total, "window", authguard.FailureWindow.String(), "paused", f.Paused)
}

// sawWrongBearer tells the server's search for guessing spread over many
// addresses. Only of a bearer: an HMAC differs with every body, so a sender
// with one wrong secret would look like one that tries many. Only of a failure
// that was counted (authguard.Failure.Counted). Accepted
// deliveries are not reported, since a sender is no user who signed in.
func (rec *Receiver) sawWrongBearer(a config.WebhookAuth, headerGet func(string) string, from authguard.Delivery) {
	if rec.saw == nil || !strings.EqualFold(strings.TrimSpace(a.Kind), "bearer") {
		return
	}
	got, prefix := presentedBearer(a, headerGet)
	rec.saw(authguard.Sighting{Surface: authguard.SurfaceWebhook, Target: authguard.WebhookTarget(from.Webhook),
		Source: from.Source, Credential: strings.TrimPrefix(got, prefix), Result: authguard.Wrong})
}
