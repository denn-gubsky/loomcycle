package http

// document_describe.go — POST /v1/_document/describe_images (RFC BU phase 4b).
//
// Generates a vision description for image chunks that have none, persists it next
// to the asset, and re-embeds the chunk so the description reaches the index.
//
// WHY AN OPERATOR ACTION RATHER THAN A WRITE-PATH HOOK. RFC BU requires description
// generation to be asynchronous and best-effort, and the reason is concrete: a 24.9
// GB local vision model returning `unexpected EOF` on cold load is a failure this
// project has already hit. If set_asset awaited a description, that failure would
// reject an author's upload. So set_asset stores bytes and stops; an image with no
// description is unsearchable-by-description but never lost, and phase 4a means it
// is still searchable by its caption in the meantime.
//
// WHY NOT AN IN-PROCESS QUEUE + WORKER. It would be more machinery than the job
// needs, and this codebase already has the right precedent twice over: the phase-2
// embedding backfill and the memory consolidator are both explicit passes rather
// than daemons. An operator (or a Schedule pointed at this route) decides when to
// spend vision calls, which is the same reason the backfill is not a boot migration
// — thousands of model calls nobody approved is a surprise bill.
//
// TIER, NOT A PINNED MODEL. The vision model is resolved through the tier policy
// (default `middle`), so an operator changes it in one place instead of having a
// model name baked into the runtime. A resolved model that cannot see is refused
// BEFORE any call, mirroring the RFC AT pre-call vision gate.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lanegate"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// describeImagesDefaultTier is where the vision model is looked up. `middle` is the
// RFC's choice: describing a picture in two sentences does not need the top tier,
// and a local model at middle keeps the pass free.
const describeImagesDefaultTier = "middle"

// describeMaxTokens bounds the description.
//
// It is a CEILING, not a target: a model stops when it has answered, so a generous
// value costs nothing on a normal call. It is generous because of a failure measured
// on the reference deployment — a thinking-capable vision model (qwen3.6) emits its
// reasoning trace FIRST, and at 300 tokens the trace consumed the entire budget:
// done_reason=length, eval_count=300, and ZERO characters of description. With
// thinking off the same request answers in 84 tokens, so 300 looked ample and was
// not.
//
// A budget rather than forcing `effort: low` (which the Ollama driver maps to
// think:false) DELIBERATELY: that flag errors on a model which cannot reason, so
// forcing it would break a non-thinking vision model such as llava to accommodate a
// thinking one. A ceiling is model-agnostic.
const describeMaxTokens = 1500

// describeCallTimeout bounds ONE vision call, not the sweep. A cold local vision
// model can take tens of seconds on its first request, so it is generous. The
// sweep's own bound is `limit`, which is what an operator tunes to keep a single
// invocation short.
const describeCallTimeout = 5 * time.Minute

const describeSampleCap = 20

// errNoVisionResolver is the SERVICE-level absence (no resolver at all) as opposed
// to a misconfigured tier. They get different statuses on purpose: 503 says "this
// deployment cannot do this", 400 says "this tier can't, try another" — and only the
// first is worth retrying unchanged.
var errNoVisionResolver = errors.New("no resolver configured; image description needs tier resolution")

type describeImagesResponse struct {
	Scope    string `json:"scope"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Tier     string `json:"tier"`
	DryRun   bool   `json:"dry_run"`

	// Candidates is how many undescribed assets this call SAW, bounded by limit.
	Candidates int `json:"candidates"`
	Described  int `json:"described,omitempty"`
	Failed     int `json:"failed,omitempty"`
	// Empty counts images the model looked at and produced nothing usable for. They
	// are marked examined so a re-run does not keep paying for them.
	Empty int `json:"empty,omitempty"`
	// Unreadable counts images the vision model refused as input, both as stored
	// and re-encoded (or that could not be decoded to re-encode). They are marked
	// examined, with no description, so they stop heading every later pass.
	Unreadable       int      `json:"unreadable,omitempty"`
	UnreadableChunks []string `json:"unreadable_chunks,omitempty"`
	FirstUnreadable  string   `json:"first_unreadable,omitempty"`

	Samples      []describeSample `json:"samples,omitempty"`
	FailedChunks []string         `json:"failed_chunks,omitempty"`
	FirstFailure string           `json:"first_failure,omitempty"`
	Notes        []string         `json:"notes"`
}

type describeSample struct {
	ChunkID     string `json:"chunk_id"`
	MediaType   string `json:"media_type"`
	Size        int    `json:"size"`
	Caption     string `json:"caption,omitempty"`
	Description string `json:"description,omitempty"`
}

// handleDescribeImages serves POST
// /v1/_document/describe_images?scope=&scope_id=&tenant=&tier=&limit=&dry_run=
//
// scope_id/tenant are resolved through substrateBrowseCtxFn, the same authorization
// path the Path/Document browse routes use: an admin may target any tenant, a
// substrate:tenant operator only its own, and neither may be supplied by a model.
func (s *Server) handleDescribeImages(w http.ResponseWriter, r *http.Request) {
	r = sweepRequest(r)
	if s.store == nil || s.sqlMem == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "sqlmem_unavailable",
			"image descriptions require SQL Memory (it is off on this server; a Postgres store needs LOOMCYCLE_SQLMEM_PG_DSN)")
		return
	}
	// RFC AX (fail-closed), for the same reason the LLM gateway refuses here: this
	// route calls provider.Call DIRECTLY and does not wire the RFC AR credential
	// override, so a restricted principal has no way to bring its own key and would
	// spend the operator's. Both run-path enforcement layers are on the agent-run
	// path, not this one, so refuse at the choke point. Gate-off ⇒ always false ⇒
	// byte-identical for every existing token.
	if s.operatorKeyRestrictedForCtx(r.Context()) {
		writeJSONError(w, http.StatusForbidden, "operator_key_restricted", operatorKeyRestrictedMsg)
		return
	}

	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = "user"
	}
	if scope != "agent" && scope != "user" && scope != "tenant" {
		writeJSONError(w, http.StatusBadRequest, "invalid_scope",
			"scope must be one of: agent, user, tenant")
		return
	}
	// dry_run defaults TRUE, matching every other sweep here: a bare `curl -X POST`
	// must not spend a vision call per image.
	dryRun := dryRunParam(r.URL.Query().Get("dry_run"))
	// A real pass writes descriptions with the operator's vision model.
	ctx, ok := s.browseCtx(w, r, scope, !dryRun)
	if !ok {
		return
	}
	limit := 25
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	tier := r.URL.Query().Get("tier")
	if tier == "" {
		tier = describeImagesDefaultTier
	}

	doc := &builtin.Document{Store: s.store, SqlMem: s.sqlMem, Embedder: s.embedder}

	assets, err := doc.ListUndescribedAssets(ctx, scope, limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}

	resp := describeImagesResponse{
		Scope: scope, Tier: tier, DryRun: dryRun, Candidates: len(assets),
	}
	resp.Notes = []string{
		"candidates is bounded by limit — a non-zero count after a live run means MORE " +
			"remain; re-invoke until it reaches 0. Every described asset leaves the " +
			"candidate set, so re-invoking resumes rather than restarts.",
	}
	if s.embedder == nil {
		resp.Notes = append(resp.Notes,
			"NO EMBEDDER is configured, so a generated description is persisted but NOT "+
				"indexed — it will not make the image searchable until an embedder exists "+
				"and /v1/_memory/backfill_embeddings runs.")
	}

	// Resolve the vision model even for a dry run: an operator planning a sweep needs
	// to learn it would be refused BEFORE they set dry_run=false.
	providerID, prov, model, err := s.resolveVisionModel(ctx, tier)
	if err != nil {
		// resolveErrorToStatus maps an unresolvable TIER to 503 (retryable) and
		// anything else to 400; a resolved-but-blind model is the 400 case, since the
		// caller can fix it with ?tier=. No resolver at all is service-level.
		status := resolveErrorToStatus(err)
		if errors.Is(err, errNoVisionResolver) {
			status = http.StatusServiceUnavailable
		}
		writeJSONError(w, status, "vision_model_unavailable", err.Error())
		return
	}
	resp.Provider, resp.Model = providerID, model

	if dryRun {
		for i, a := range assets {
			if i == describeSampleCap {
				break
			}
			resp.Samples = append(resp.Samples, describeSample{
				ChunkID: a.ChunkID, MediaType: a.MediaType, Size: a.Size, Caption: a.Caption,
			})
		}
		resp.Notes = append(resp.Notes,
			"DRY RUN — no vision calls were made and nothing was written. Re-send with dry_run=false.")
		writeJSON(w, http.StatusOK, resp)
		return
	}

	fail := func(chunkID string, err error) {
		resp.Failed++
		if len(resp.FailedChunks) < describeSampleCap {
			resp.FailedChunks = append(resp.FailedChunks, chunkID)
		}
		// One failure message, not one per image: a systematic fault (model down)
		// would otherwise return the same sentence dozens of times, and the FIRST
		// one is the diagnostic.
		if resp.FirstFailure == "" && err != nil {
			resp.FirstFailure = err.Error()
		}
	}

	reenc := s.imageReencoder
	unreadable := func(chunkID string, err error) {
		resp.Unreadable++
		if len(resp.UnreadableChunks) < describeSampleCap {
			resp.UnreadableChunks = append(resp.UnreadableChunks, chunkID)
		}
		if resp.FirstUnreadable == "" {
			resp.FirstUnreadable = err.Error()
		}
	}

	for _, a := range assets {
		mediaType, raw, ok, err := doc.ReadAsset(ctx, scope, a.ChunkID)
		if err != nil || !ok || len(raw) == 0 {
			if err == nil {
				err = errors.New("asset bytes missing")
			}
			fail(a.ChunkID, err)
			continue
		}
		if mediaType == "" {
			mediaType = a.MediaType
		}
		desc, err := s.describeOneImage(ctx, providerID, prov, model, mediaType, raw, a.Caption)
		if err != nil && imageRefused(err) {
			// The model refused THIS image as input. Its own decoder can reject a
			// file Go reads fine, and a plain re-encode of the same picture is then
			// accepted, so retry once with that before giving up on it.
			sent, sentType, rerr := reenc.ReencodeImage(ctx, raw)
			if rerr == nil {
				desc, err = s.describeOneImage(ctx, providerID, prov, model, sentType, sent, a.Caption)
				if err == nil {
					mediaType, raw = sentType, sent
				}
			} else {
				err = fmt.Errorf("%w (re-encoding it failed too: %v)", err, rerr)
			}
			if err != nil && (rerr != nil || imageRefused(err)) {
				// Refused twice, or unreadable here as well: marked examined with no
				// description. Left unmarked, it would stay first in chunk order and
				// every later pass would spend its batch on images that never succeed.
				// It stays searchable by its caption.
				if serr := doc.SetAssetDescription(ctx, scope, a.ChunkID, ""); serr != nil {
					fail(a.ChunkID, serr)
					continue
				}
				unreadable(a.ChunkID, err)
				continue
			}
		}
		if err != nil {
			// NOT marked examined: a transport or model failure is transient, and
			// stamping described_at would silently retire the image from every future
			// pass. Only a model that ANSWERED gets to close the question.
			fail(a.ChunkID, err)
			continue
		}
		if err := doc.SetAssetDescription(ctx, scope, a.ChunkID, desc); err != nil {
			fail(a.ChunkID, err)
			continue
		}
		if desc == "" {
			resp.Empty++
		} else {
			resp.Described++
		}
		if len(resp.Samples) < describeSampleCap {
			resp.Samples = append(resp.Samples, describeSample{
				ChunkID: a.ChunkID, MediaType: mediaType, Size: len(raw),
				Caption: a.Caption, Description: desc,
			})
		}
	}
	if resp.Failed > 0 {
		resp.Notes = append(resp.Notes,
			"some images failed (see failed_chunks, capped; first_failure is the diagnostic). "+
				"They were NOT marked examined, so a re-invocation retries exactly those — a "+
				"transient model failure never silently retires an image.")
	}
	if resp.Unreadable > 0 {
		resp.Notes = append(resp.Notes,
			"some images were refused by the vision model as input, both as stored and "+
				"re-encoded (see unreadable_chunks, capped; first_unreadable is the reason). "+
				"They are marked examined with no description so later passes move past "+
				"them, and stay searchable by caption.")
	}
	if resp.Empty > 0 {
		resp.Notes = append(resp.Notes,
			"some images were examined but produced no usable description; they are marked "+
				"examined so a re-run does not keep paying for them, and stay searchable by caption.")
	}
	writeJSON(w, http.StatusOK, resp)
}

// imageRefusedRe matches the status prefix every driver writes ("ollama-local 400:",
// "anthropic 400:") for the two codes that mean the request itself was rejected.
var imageRefusedRe = regexp.MustCompile(`^[a-z][a-z0-9_-]* (400|422):`)

// imageRefused reports whether a describe call failed because the provider rejected
// the request it was sent, as opposed to an outage, a timeout or a key refusal. The
// model is known to take images (resolveVisionModel checks), and every request in a
// pass is the same apart from the image, so a 400/422 here is about the image.
func imageRefused(err error) bool {
	return providers.ClassifyError(err) == providers.ErrorClassPermanent &&
		!providers.IsKeyRefusal(err) && imageRefusedRe.MatchString(err.Error())
}

// resolveVisionModel picks the provider+model for the pass and refuses one that
// cannot see.
//
// The refusal is BEFORE any call, mirroring the RFC AT gate: a text-only model
// handed an image returns an opaque provider 400, and a sweep that turned that into
// "failed" per image would read as a network problem rather than a misconfigured
// tier.
func (s *Server) resolveVisionModel(ctx context.Context, tier string) (string, providers.Provider, string, error) {
	if s.resolver == nil {
		return "", nil, "", errNoVisionResolver
	}
	rid := tools.RunIdentity(ctx) // the off-run identity the call's key is looked up under
	models, err := s.tenantModels(ctx, rid.TenantID)
	if err != nil {
		return "", nil, "", err
	}
	if err := brokenRoute(models, config.AgentDef{Tier: tier}, ""); err != nil {
		return "", nil, "", err
	}
	req := resolve.AgentRequest{Name: "document_describe_images", Tier: tier, Library: libraryOf(models)}
	if models.Layered() {
		// The lists brokenRoute judged are the default user tier's before the
		// library's, so those are the lists to walk.
		req.UserTier = userTierOverlay(models, "")
	}
	req.KeyOwners = s.keyOwners(&runKeys{ctx: ctx, tenantID: rid.TenantID, userID: rid.UserID}, req)
	dec, err := s.resolveInference(ctx, req)
	if err != nil {
		return "", nil, "", err
	}
	prov, err := s.providerIn(models, rid.TenantID, dec.Provider)
	if err != nil {
		return "", nil, "", err
	}
	if !prov.Capabilities().SupportsVision {
		return "", nil, "", fmt.Errorf(
			"tier %q resolves to %s/%s, which cannot accept images — point the tier at a "+
				"vision-capable model, or pass ?tier= one that is",
			tier, dec.Provider, dec.Model)
	}
	return dec.Provider, prov, dec.Model, nil
}

// describeOneImage makes the single vision call.
//
// Returns ("", nil) when the model answered with nothing usable — a DIFFERENT
// outcome from an error, and the caller relies on the distinction: an answered-empty
// image is marked examined, a failed one is left for the next pass.
func (s *Server) describeOneImage(ctx context.Context, providerID string, prov providers.Provider,
	model, mediaType string, raw []byte, caption string) (string, error) {

	// The call below takes a slot in the provider's call lane like any other.
	// What is particular to this route is the BOUND: it is a request anyone with
	// the scope can send and it takes no run slot, so nothing else limits how
	// many of them can wait on a capped provider. Past provider_queue_depth
	// waiting, the call is refused (provider_concurrency_exhausted) instead.
	ctx = lanegate.WithQueueBound(ctx, s.cfg().Concurrency.ProviderQueueDepthOrDefault())

	// The caption is given to the model so it can add what the author did NOT say.
	// Without it a describe pass tends to restate the caption, which adds tokens to
	// the embedding without adding any new way to find the image.
	instruction := "Describe this image for a search index in one to three sentences. " +
		"State concretely what it shows: the kind of thing it is, any visible text, and " +
		"the objects or UI elements present. Do not speculate about intent, and do not " +
		"preface your answer."
	if caption != "" {
		instruction += " The author's caption is " + strconv.Quote(caption) +
			" — do not restate it; add what it leaves out."
	}

	req := providers.Request{
		Model:     model,
		MaxTokens: describeMaxTokens,
		Messages: []providers.Message{{
			Role: "user",
			Content: []providers.ContentBlock{
				// Data is raw base64 with NO data: prefix — each driver serializes it
				// into its own wire form (RFC AT).
				{Type: "image", MediaType: mediaType, Data: base64.StdEncoding.EncodeToString(raw)},
				{Type: "text", Text: instruction},
			},
		}},
	}

	callCtx, cancel := context.WithTimeout(ctx, describeCallTimeout)
	defer cancel()

	timer := providers.StartCallTimer(nil)
	ch, err := prov.Call(callCtx, req)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	var callErr error
	var usage *providers.Usage
	stopReason := ""
	// Drain to completion even after an error: abandoning the channel leaves the
	// driver's goroutine blocked on a send.
	for ev := range ch {
		timer.Observe(ev)
		switch ev.Type {
		case providers.EventText:
			b.WriteString(ev.Text)
		case providers.EventDone:
			if ev.StopReason != "" {
				stopReason = ev.StopReason
			}
			usage = ev.Usage
		case providers.EventError:
			if callErr == nil {
				callErr = errors.New(ev.Error)
			}
		}
	}
	// Charged to the tenant and user whose document it is, and the vision
	// model's speed fed to the throughput estimate.
	if usage != nil {
		u := *usage
		if u.Provider == "" {
			u.Provider = providerID
		}
		if u.Model == "" {
			u.Model = model
		}
		timer.Stamp(&u)
		s.BackgroundCallObserver(store.UsagePurposeImageDescription)(ctx, &u)
	}
	if callErr != nil {
		return "", callErr
	}
	out := strings.TrimSpace(b.String())
	// EMPTY BECAUSE TRUNCATED IS A FAILURE, NOT AN EMPTY ANSWER, and the distinction
	// decides whether the image is ever looked at again: an empty answer is stamped
	// examined and never retried. A run that hit the token ceiling produced nothing
	// because it ran out of room — on a thinking model the reasoning trace comes
	// first and can consume the whole budget — which is a configuration problem the
	// operator can fix, so it must stay retryable. Recording it as "the model had
	// nothing to say" is how a code bug becomes a permanent fact about the data.
	if out == "" && stopReason == "max_tokens" {
		return "", fmt.Errorf("the model hit the %d-token ceiling before producing any "+
			"description (on a thinking model the reasoning trace is emitted first and can "+
			"consume the whole budget); not marked examined, so it will be retried",
			describeMaxTokens)
	}
	return out, nil
}
