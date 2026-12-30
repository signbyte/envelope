package routes

import (
	"context"
	"errors"
	"strings"
	"time"

	"azugo.io/azugo"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"

	"github.com/gmb-lib/go-authbyte/identitycode"
	pkerrors "github.com/gmb-lib/go-platform-kit/errors"

	"github.com/signbyte/envelope/clients"
	"github.com/signbyte/envelope/settle"
	"github.com/signbyte/envelope/store"
)

// createEnvelope — POST /api/v1/envelopes: create a draft envelope for the caller.
// Optional initial document references are validated on behalf of the user (and
// their content hash pinned) and optional slots are defined, exactly as the
// dedicated endpoints do.
func (r *router) createEnvelope(ctx *azugo.Context) {
	if !r.requireScope(ctx, "write") {
		return
	}

	var req createEnvelopeRequest
	if err := ctx.Body.JSON(&req); err != nil { // auto-validates
		ctx.Error(err)

		return
	}

	owner := ctx.User().ID()

	in := store.CreateEnvelopeInput{
		Owner:       owner,
		Title:       req.Title,
		OrderPolicy: req.OrderPolicy,
		Profile:     req.Profile,
		Expiry:      r.expiry(req.ExpiresAt),
	}
	if req.Origin != nil {
		in.Origin = store.Origin{Name: req.Origin.Name, ReturnURL: req.Origin.ReturnURL, Ref: req.Origin.Ref}
	}

	created, err := r.Store().CreateEnvelope(ctx, in)
	if err != nil {
		r.mapErr(ctx, err)

		return
	}

	// The envelope exists from here on. A create is all or nothing to its caller, who
	// is not told the id of one that fails, so the draft is cancelled.
	slotIDs, err := r.fillDraft(ctx, created.ID, owner, req)
	if err != nil {
		r.cancelFailedCreate(ctx, created.ID, owner)
		r.mapErr(ctx, err)

		return
	}

	r.Audit().Created(ctx, owner, created.ID, slotIdentities(req.Slots))

	ctx.StatusCode(fasthttp.StatusCreated)
	ctx.JSON(&createEnvelopeResponse{ID: created.ID, Status: created.Status, Version: created.Version, SlotIDs: slotIDs})
}

// fillDraft puts what a create request names onto the new draft: the document
// references (validated on behalf of the user), then the signer slots. It returns
// the slot ids, or the first refusal.
func (r *router) fillDraft(ctx *azugo.Context, id, owner string, req createEnvelopeRequest) ([]string, error) {
	for _, docID := range req.Documents {
		if err := r.attachOnBehalf(ctx, id, owner, docID); err != nil {
			return nil, err
		}
	}

	slotIDs := make([]string, 0, len(req.Slots))
	for _, s := range req.Slots {
		slotID, err := r.Store().AddSlot(ctx, slotInputToStore(id, owner, s))
		if err != nil {
			return nil, err
		}
		slotIDs = append(slotIDs, slotID)
	}

	return slotIDs, nil
}

// cancelTimeout bounds the cancelling of a draft whose create failed.
const cancelTimeout = 10 * time.Second

// cancelFailedCreate cancels the draft a failed create left. Nothing is published:
// nobody was told the envelope was created, so a cancelled event would tell of a
// signing that never was. Nothing is released for the documents already on it: this
// draft was never sent, so it holds none of them. A failure here is only logged,
// because the caller is owed the error that failed the create; the draft then stays
// until the retention sweep takes it.
func (r *router) cancelFailedCreate(ctx *azugo.Context, id, owner string) {
	// Not the request's own cancellation: the caller may be gone, which can be why
	// the create failed.
	cctx, stop := context.WithTimeout(context.WithoutCancel(ctx.Unpooled()), cancelTimeout)
	defer stop()

	_, docIDs, _, err := r.cancel(cctx, id, owner)
	if err != nil {
		ctx.Log().Error("could not cancel the draft of a failed create",
			zap.String("envelope", id), zap.Error(err))

		return
	}

	docs := r.Documents()
	if docs == nil {
		return
	}

	if err := settle.Horizon(cctx, docs, r.Store(), id, docIDs); err != nil {
		ctx.Log().Error("could not record how long the draft of a failed create must be kept — it will not be retired until the repair pass reaches it",
			zap.String("envelope", id), zap.Error(err))
	}
}

// errEnded is the refusal to cancel an envelope that ended some other way.
var errEnded = errors.New("a completed, declined or expired envelope is not cancelled")

// cancel moves the owner's envelope to cancelled (compare-and-set on the current
// version) and returns the documents it held, which the caller then settles. The
// version makes the status read here hold at the write: an envelope that ended in
// between has moved on, and the write is refused. One that is cancelled already is
// answered as it stands, with nothing written and no documents to settle.
func (r *router) cancel(ctx context.Context, id, owner string) (*store.Transition, []string, string, error) {
	// Cancel is an owner-only transition; its read stays owner-scoped (no caller serial).
	view, err := r.Store().GetEnvelope(ctx, id, owner, "")
	if err != nil {
		return nil, nil, "", err
	}

	switch view.Envelope.Status {
	case "cancelled":
		return &store.Transition{ID: id, Status: view.Envelope.Status, Version: view.Envelope.Version}, nil, view.Envelope.Status, nil
	case "completed", "declined", "expired":
		return nil, nil, "", errEnded
	}

	res, err := r.Store().ApplyTransition(ctx, id, owner, "cancelled", view.Envelope.Version)
	if err != nil {
		return nil, nil, "", err
	}

	docIDs := make([]string, 0, len(view.Documents))
	for _, d := range view.Documents {
		docIDs = append(docIDs, d.DocumentID)
	}

	return res, docIDs, view.Envelope.Status, nil
}

// listEnvelopes — GET /api/v1/envelopes?limit=&cursor=: the caller's envelopes,
// keyset-paged on the id. With ?documentId= it becomes a targeted lookup instead:
// the envelopes covering that one document which the caller may see — the owner
// always, a serial-matched participant on a non-draft envelope — newest first,
// unpaged (the set is naturally small). Lets a document-centric view resolve
// "which envelope carries this document?" for owners and participants alike.
func (r *router) listEnvelopes(ctx *azugo.Context) {
	if !r.requireScope(ctx, "read") {
		return
	}

	limit := 0
	if l, err := ctx.Query.IntOptional("limit"); err == nil && l != nil {
		limit = *l
	}

	if d := ctx.Query.StringOptional("documentId"); d != nil && *d != "" {
		envs, err := r.Store().FindEnvelopesForDocument(ctx, ctx.User().ID(), callerSerial(ctx), *d, limit)
		if err != nil {
			r.mapErr(ctx, err)

			return
		}
		ctx.JSON(&listResponse{Envelopes: toSummaries(envs)})

		return
	}

	cursor := ""
	if c := ctx.Query.StringOptional("cursor"); c != nil {
		cursor = *c
	}

	envs, err := r.Store().ListEnvelopes(ctx, ctx.User().ID(), cursor, limit)
	if err != nil {
		r.mapErr(ctx, err)

		return
	}

	resp := &listResponse{Envelopes: toSummaries(envs)}
	if len(envs) > 0 {
		resp.NextCursor = envs[len(envs)-1].ID
	}
	ctx.JSON(resp)
}

// listSigningTasks — GET /api/v1/signing-tasks?limit=&cursor=: the caller's signer
// inbox — non-draft envelopes where the caller is an invited signer (a slot's
// identity_ref matches the caller's authenticated eIDAS serial) whose signature is still
// outstanding. Keyed on the caller's identity, not ownership, so a co-signer (a different
// person from the owner) discovers the envelopes invited to them; envelopes the caller
// owns are excluded (they list under GET /envelopes). A caller without an authenticated
// serial simply has an empty inbox.
func (r *router) listSigningTasks(ctx *azugo.Context) {
	if !r.requireScope(ctx, "read") {
		return
	}

	serial := callerSerial(ctx)
	if serial == "" {
		ctx.JSON(&signingTasksResponse{Tasks: []signingTaskView{}})

		return
	}

	limit := 0
	if l, err := ctx.Query.IntOptional("limit"); err == nil && l != nil {
		limit = *l
	}
	cursor := ""
	if c := ctx.Query.StringOptional("cursor"); c != nil {
		cursor = *c
	}

	tasks, err := r.Store().ListSigningTasks(ctx, serial, ctx.User().ID(), cursor, limit)
	if err != nil {
		r.mapErr(ctx, err)

		return
	}

	resp := &signingTasksResponse{Tasks: toSigningTasks(tasks)}
	if len(tasks) > 0 {
		resp.NextCursor = tasks[len(tasks)-1].Envelope.ID
	}
	ctx.JSON(resp)
}

// getEnvelope — GET /api/v1/envelopes/{id}: the envelope plus its slots and
// document references, owner-filtered (404 on a miss — no resource enumeration).
func (r *router) getEnvelope(ctx *azugo.Context) {
	if !r.requireScope(ctx, "read") {
		return
	}

	view, err := r.Store().GetEnvelope(ctx, ctx.Params.String("id"), ctx.User().ID(), callerSerial(ctx))
	if err != nil {
		r.mapErr(ctx, err)

		return
	}

	ctx.JSON(toEnvelopeView(view))
}

// attachDocument — POST /api/v1/envelopes/{id}/documents: attach a document
// reference to a draft envelope. The reference is validated on behalf of the user
// (it exists and is owned by the user) and its content hash is pinned.
func (r *router) attachDocument(ctx *azugo.Context) {
	if !r.requireScope(ctx, "write") {
		return
	}

	var req attachDocumentRequest
	if err := ctx.Body.JSON(&req); err != nil { // auto-validates
		ctx.Error(err)

		return
	}

	if err := r.attachOnBehalf(ctx, ctx.Params.String("id"), ctx.User().ID(), req.DocumentID); err != nil {
		r.mapErr(ctx, err)

		return
	}

	ctx.StatusCode(fasthttp.StatusCreated)
	ctx.JSON(map[string]string{"envelopeId": ctx.Params.String("id"), "documentId": req.DocumentID})
}

// addSlot — POST /api/v1/envelopes/{id}/slots: define a signer slot on a draft
// envelope.
func (r *router) addSlot(ctx *azugo.Context) {
	if !r.requireScope(ctx, "write") {
		return
	}

	var req addSlotRequest
	if err := ctx.Body.JSON(&req); err != nil { // auto-validates
		ctx.Error(err)

		return
	}

	id, err := r.Store().AddSlot(ctx, slotInputToStore(ctx.Params.String("id"), ctx.User().ID(), req.slotInput))
	if err != nil {
		r.mapErr(ctx, err)

		return
	}

	ctx.StatusCode(fasthttp.StatusCreated)
	ctx.JSON(&slotIDResponse{ID: id})
}

// sendEnvelope — POST /api/v1/envelopes/{id}/send: move a draft envelope to sent.
// The preconditions (at least one document and at least one slot) are decided here
// in the service; the data layer applies the transition atomically with an
// optimistic-concurrency compare-and-set on the version.
func (r *router) sendEnvelope(ctx *azugo.Context) {
	if !r.requireScope(ctx, "transition") {
		return
	}

	id := ctx.Params.String("id")
	owner := ctx.User().ID()

	// Send is an owner-only transition; its read stays owner-scoped (no caller serial).
	view, err := r.Store().GetEnvelope(ctx, id, owner, "")
	if err != nil {
		r.mapErr(ctx, err)

		return
	}
	if view.Envelope.Status != "draft" {
		ctx.Error(pkerrors.NewProblem("err:envelope:invalidState",
			pkerrors.WithStatus(fasthttp.StatusConflict),
			pkerrors.WithDetail("only a draft envelope can be sent")))

		return
	}
	if len(view.Documents) == 0 || len(view.Slots) == 0 {
		ctx.Error(pkerrors.NewProblem("err:envelope:incomplete",
			pkerrors.WithStatus(fasthttp.StatusUnprocessableEntity),
			pkerrors.WithDetail("an envelope needs at least one document and one slot before it can be sent")))

		return
	}

	docs := r.Documents()
	if docs == nil {
		r.mapErr(ctx, errNotReady)

		return
	}

	// Hold every document's chain for this signing BEFORE anything else, and
	// fail-closed: a document that is out in another envelope refuses the send, and
	// nobody is given access to it. The hold also freezes the chain's signed result
	// for the signing window (it opens at the workflow's terminal transition).
	//
	// EXCEPT for the freeze on a further-signature round. An envelope that already
	// carries a signed slot has been through a round: its container holds complete
	// signatures and is already downloadable, so freezing it again would take a
	// released result back from the people who had it — punishing them for someone
	// else adding a signature. The predicate is exact rather than convenient: the
	// freeze exists to stop a HALF-signed result being downloaded, it is applied once
	// per send rather than re-evaluated per signature, and a first round has no signed
	// slot, so nothing about the half-signed case is weakened. What an N+1th signature
	// cannot do is invalidate the N that are already there.
	started := now()
	held, err := r.holdDocuments(ctx, docs, id, view, !hasSignedSlot(view))

	// Grant each invited participant standing access (read + co-sign) to each
	// attached document's chain BEFORE the transition, so a sent envelope always
	// has its ACL populated and a co-signer can read + sign the shared document.
	// The envelope is the sharing authority — a documents:grant service call.
	if err == nil {
		err = r.grantParticipantAccess(ctx, view)
	}

	// A send that took this long may have lost its first hold to another envelope as left
	// over (see draftHoldTTL), so it does not go out.
	if err == nil && now().Sub(started) > sendLimit {
		err = errSendTooSlow
	}

	var res *store.Transition
	if err == nil {
		res, err = r.Store().ApplyTransition(ctx, id, owner, "sent", view.Envelope.Version)
	}
	if err != nil {
		r.releaseUnlessOpen(ctx, docs, id, held)
		r.mapErr(ctx, err)

		return
	}

	// Another request that failed to send this same envelope gives its holds back under
	// the same name, and may have done so before the transition. The holds are asked for
	// once more now that the envelope is out: nothing changes where they still stand.
	cctx, stop := context.WithTimeout(context.WithoutCancel(ctx.Unpooled()), cancelTimeout)
	defer stop()
	if _, err := settle.TakeBack(cctx, docs, r.Store(), ctx.Log(), id, held); err != nil {
		ctx.Log().Error("a sent envelope may not hold all of its documents",
			zap.String("envelope", id), zap.Error(err))
	}

	r.Audit().Sent(ctx, owner, id, viewSlotIdentities(view))

	ctx.JSON(&transitionResponse{ID: res.ID, Status: res.Status, Version: res.Version})
}

// cancelEnvelope — POST /api/v1/envelopes/{id}/cancel: move an envelope to
// cancelled (compare-and-set on the current version).
func (r *router) cancelEnvelope(ctx *azugo.Context) {
	if !r.requireScope(ctx, "transition") {
		return
	}

	id := ctx.Params.String("id")
	owner := ctx.User().ID()

	res, docIDs, was, err := r.cancel(ctx, id, owner)
	if err != nil {
		r.mapErr(ctx, err)

		return
	}
	if was == "cancelled" {
		// Cancelled before: a caller whose first answer was lost gets the same one.
		ctx.JSON(&transitionResponse{ID: res.ID, Status: res.Status, Version: res.Version})

		return
	}

	// Terminal — release the envelope's hold on its chains. A freeze that names no
	// holder is this envelope's to lift only if it was out when it was cancelled: a
	// draft never was, and such a freeze on its document is another signing's.
	r.settleTerminal(ctx, id, docIDs, settle.Open(was))

	r.Audit().Cancelled(ctx, owner, id)

	ctx.JSON(&transitionResponse{ID: res.ID, Status: res.Status, Version: res.Version})
}

// reopenEnvelope — POST /api/v1/envelopes/{id}/reopen: take a COMPLETED envelope back
// to draft so a further signature is added to the workflow that already covers the
// container, rather than a second envelope being minted over the same chain (the
// envelope is the chain's workflow home once it exists).
//
// Completed only. Declined, cancelled and expired are closed for a reason that is not
// "another signature is coming", and reopening one would rewrite that record.
//
// The slots stay as they are: the signed ones ARE the record of the previous round,
// and the new slot is added beside them. Owner-only, like every other transition, and
// version-CAS so a concurrent act cannot be lost.
//
// It deliberately does NOT open signing. Chain access is granted at SEND, over the
// whole (documents x slots) set — add_slot grants nothing — so a round that reached
// signing without passing through send again would leave a slot whose signer has no
// access to the document. Reopen hands back a draft; the caller adds its slot and
// sends, and that send is what grants.
func (r *router) reopenEnvelope(ctx *azugo.Context) {
	if !r.requireScope(ctx, "transition") {
		return
	}

	id := ctx.Params.String("id")
	owner := ctx.User().ID()

	// Owner-scoped read (no caller serial): reopening is the owner's act.
	view, err := r.Store().GetEnvelope(ctx, id, owner, "")
	if err != nil {
		r.mapErr(ctx, err)

		return
	}
	if view.Envelope.Status != "completed" {
		ctx.Error(pkerrors.NewProblem("err:envelope:invalidState",
			pkerrors.WithStatus(fasthttp.StatusConflict),
			pkerrors.WithDetail("only a completed envelope can be reopened for a further signature")))

		return
	}

	res, err := r.Store().ApplyTransition(ctx, id, owner, "draft", view.Envelope.Version)
	if err != nil {
		r.mapErr(ctx, err)

		return
	}

	r.Audit().Reopened(ctx, owner, id)

	ctx.JSON(&transitionResponse{ID: res.ID, Status: res.Status, Version: res.Version})
}

// hasSignedSlot reports whether any slot on the envelope has already been signed —
// i.e. whether this envelope has been through a signing round. Used to tell a first
// send from a further-signature send.
func hasSignedSlot(view *store.EnvelopeView) bool {
	for _, s := range view.Slots {
		if s.Status == "signed" {
			return true
		}
	}

	return false
}

// slotEligible — GET /api/v1/envelopes/{id}/slots/{slot}/eligible: the order-policy
// precondition the backend-for-frontend checks before triggering a slot's signing.
func (r *router) slotEligible(ctx *azugo.Context) {
	if !r.requireScope(ctx, "read") {
		return
	}

	eligible, err := r.Store().SlotEligible(ctx, ctx.Params.String("id"), ctx.Params.String("slot"), ctx.User().ID(), callerSerial(ctx))
	if err != nil {
		r.mapErr(ctx, err)

		return
	}

	ctx.JSON(&eligibleResponse{Eligible: eligible})
}

// setSlotJob — POST /api/v1/envelopes/{id}/slots/{slot}/job: record the signing
// job id on a slot when signing starts, advancing the envelope on first signing.
// The confirmed file names are kept with it and are not logged.
func (r *router) setSlotJob(ctx *azugo.Context) {
	if !r.requireScope(ctx, "transition") {
		return
	}

	var req setSlotJobRequest
	if err := ctx.Body.JSON(&req); err != nil { // auto-validates
		ctx.Error(err)

		return
	}

	if err := r.Store().SetSlotJob(ctx, ctx.Params.String("id"), ctx.Params.String("slot"), ctx.User().ID(), callerSerial(ctx), req.JobID, req.ConfirmedFiles); err != nil {
		r.mapErr(ctx, err)

		return
	}

	ctx.JSON(map[string]string{"id": ctx.Params.String("slot"), "jobId": req.JobID})
}

// slotSigned — POST /api/v1/envelopes/{id}/slots/{slot}/signed: the Signing
// Orchestrator reports a slot finalized. Not owner-scoped — the signing service,
// not the owner, calls it, gated by the transition scope. Idempotent: a replayed
// callback is a no-op success. Advances the envelope and rolls it up to completed
// once every slot is signed.
func (r *router) slotSigned(ctx *azugo.Context) {
	if !r.requireScope(ctx, "transition") {
		return
	}

	var req slotSignedRequest
	if err := ctx.Body.JSON(&req); err != nil { // auto-validates
		ctx.Error(err)

		return
	}

	res, err := r.Store().MarkSlotSigned(ctx, ctx.Params.String("id"), ctx.Params.String("slot"), req.SignatureID, req.SignedDocRef, req.JobID)
	if err != nil {
		r.mapErr(ctx, err)

		return
	}

	// The last signature rolls the envelope to completed — terminal, so release
	// the hold: the signed result opens to the parties.
	if res.EnvelopeStatus == "completed" {
		r.settleTerminal(ctx, ctx.Params.String("id"), res.DocIDs, true)
	}

	r.Audit().SlotSigned(ctx, ctx.User().ID(), ctx.Params.String("id"), ctx.Params.String("slot"), req.SignatureID, res.EnvelopeStatus)

	ctx.JSON(&signedResponse{ID: res.ID, Status: res.Status, Idempotent: res.Idempotent, EnvelopeStatus: res.EnvelopeStatus})
}

// declineSlot — POST /api/v1/envelopes/{id}/slots/{slot}/decline: a signer
// declines, driving the envelope to declined.
func (r *router) declineSlot(ctx *azugo.Context) {
	if !r.requireScope(ctx, "transition") {
		return
	}

	// Where the envelope stood before the decline: it says afterwards whether the
	// envelope was ever out. Unknown reads as never, which leaves more held.
	before, beforeErr := r.Store().EnvelopeState(ctx, ctx.Params.String("id"))

	res, err := r.Store().DeclineSlot(ctx, ctx.Params.String("id"), ctx.Params.String("slot"), ctx.User().ID(), callerSerial(ctx))
	if err != nil {
		r.mapErr(ctx, err)

		return
	}

	// A decline drives the envelope terminal — release the hold.
	if settle.Finished(res.EnvelopeStatus) {
		wasOut := beforeErr == nil &&
			(settle.Open(before.Status) || before.Status == "completed" || before.Status == "expired")
		r.settleTerminal(ctx, ctx.Params.String("id"), res.DocIDs, wasOut)
	}

	r.Audit().Declined(ctx, ctx.User().ID(), ctx.Params.String("id"), ctx.Params.String("slot"))

	ctx.JSON(map[string]string{"id": ctx.Params.String("slot"), "status": "declined"})
}

// captureSignerName — POST /api/v1/envelopes/{id}/slots/{slot}/name: record the caller's
// display name on their own slot (write-once). The name is supplied by the portal from the
// caller's authenticated session; the store enforces that a caller may only name their own
// slot (owner, or a participant matched by serial). Idempotent — already-named or
// not-entitled is a success no-op.
func (r *router) captureSignerName(ctx *azugo.Context) {
	if !r.requireScope(ctx, "transition") {
		return
	}

	var req captureSignerNameRequest
	if err := ctx.Body.JSON(&req); err != nil { // auto-validates
		ctx.Error(err)

		return
	}

	if err := r.Store().CaptureSignerName(ctx, ctx.Params.String("id"), ctx.Params.String("slot"), ctx.User().ID(), callerSerial(ctx), req.Name); err != nil {
		r.mapErr(ctx, err)

		return
	}

	ctx.JSON(map[string]string{"id": ctx.Params.String("slot")})
}

// claimFinishing — POST /api/v1/envelopes/{id}/slots/{slot}/finishing: the
// signing service says it is about to store this slot's signature. Not
// owner-scoped, like the signed callback. Granted, the envelope is not cancelled,
// declined, expired or returned to draft until the signature is reported, the
// claim is given back or it ends by itself; refused, the answer says why and the
// signature must not be stored.
func (r *router) claimFinishing(ctx *azugo.Context) {
	if !r.requireScope(ctx, "transition") {
		return
	}

	var req claimFinishingRequest
	if err := ctx.Body.JSON(&req); err != nil { // auto-validates
		ctx.Error(err)

		return
	}

	res, err := r.Store().ClaimSlotFinishing(ctx, ctx.Params.String("id"), ctx.Params.String("slot"), req.JobID, req.TTLSeconds)
	if err != nil {
		r.mapErr(ctx, err)

		return
	}

	out := &finishingResponse{Granted: res.Granted, Reason: res.Reason}
	if res.Granted {
		out.Until = res.Until.UTC().Format(time.RFC3339)
	}
	ctx.JSON(out)
}

// releaseFinishing — DELETE /api/v1/envelopes/{id}/slots/{slot}/finishing?jobId=:
// the signature was not stored after all. Another job's claim is left as it is.
func (r *router) releaseFinishing(ctx *azugo.Context) {
	if !r.requireScope(ctx, "transition") {
		return
	}

	jobID, err := ctx.Query.String("jobId")
	if err != nil {
		ctx.Error(err)

		return
	}

	if err := r.Store().ReleaseSlotFinishing(ctx, ctx.Params.String("id"), ctx.Params.String("slot"), jobID); err != nil {
		r.mapErr(ctx, err)

		return
	}

	ctx.StatusCode(fasthttp.StatusNoContent)
}

// attachOnBehalf validates a document reference on behalf of the user (it exists
// and is owned by the user), pins its content hash, and attaches it. It fails
// closed: without the document client configured the operation reports not-ready,
// and without a subject token the on-behalf call cannot reach a user document.
func (r *router) attachOnBehalf(ctx *azugo.Context, envelopeID, owner, documentID string) error {
	docs := r.Documents()
	if docs == nil {
		return errNotReady
	}

	meta, err := docs.Validate(ctx, documentID, clients.OnBehalf{Sub: owner, Token: subjectToken(ctx)})
	if err != nil {
		return err
	}
	// Defense in depth: the document service already owner-filters, but confirm the
	// returned owner matches the caller and the hash is present before pinning.
	if meta.Owner != "" && meta.Owner != owner {
		return store.ErrNotFound
	}
	if meta.ContentHash == "" {
		return errMissingHash
	}

	return r.Store().AttachDocument(ctx, envelopeID, owner, documentID, meta.ContentHash)
}

// grantParticipantAccess grants every invited slot serial standing access (read +
// co-sign) to each attached document's chain, so co-signers can read + co-sign the
// shared document once the envelope is sent. Idempotent (a re-send re-grants); the
// owner's own slot is harmless (they already hold the creator entry). Fails closed
// when the document collaborator is unconfigured.
func (r *router) grantParticipantAccess(ctx *azugo.Context, view *store.EnvelopeView) error {
	docs := r.Documents()
	if docs == nil {
		return errNotReady
	}
	for _, d := range view.Documents {
		for _, s := range view.Slots {
			if s.IdentityRef == "" {
				continue
			}
			if err := docs.GrantChainACL(ctx, d.DocumentID, s.IdentityRef); err != nil {
				return err
			}
		}
	}

	return nil
}

// settleTerminal closes an envelope out against its documents: it releases its
// hold on each chain, which lifts the download freeze, and records how long those
// documents remain downloadable so the retention sweep knows how long this envelope
// must stay.
//
// Best-effort BY DESIGN: the transition is already committed. A failed settle leaves
// the chain held (never silently open) and the envelope unjudgeable by
// the sweep, which then waits rather than guessing — and the background repair picks
// it up on a later pass, so nothing is stranded permanently.
//
// The work itself lives in the settle package, because the envelope can also reach a
// terminal state with no request behind it at all — its own deadline passing — and
// what a workflow owes its documents at the end must not depend on which of the two
// got there first. unnamed is as in settle.Release.
func (r *router) settleTerminal(ctx *azugo.Context, envelopeID string, docIDs []string, unnamed bool) {
	docs := r.Documents()
	if docs == nil {
		return
	}

	if err := settle.Terminal(ctx, docs, r.Store(), ctx.Log(), envelopeID, docIDs, unnamed); err != nil {
		ctx.Log().Error("could not settle the envelope against its documents — it will not be retired until the repair pass does",
			zap.String("envelope", envelopeID), zap.Error(err))
	}
}

// draftHoldTTL is how long the hold of an envelope that still reads as a draft is
// taken to belong to a send under way: a send takes the hold first and marks the
// envelope sent after. A send is over in seconds, so ten minutes leaves a slow one
// its hold and still lets a document that was left held be sent the same day.
const draftHoldTTL = 10 * time.Minute

// sendLimit is how long a send may take from its first hold to going out. Half of
// draftHoldTTL, so that a hold another envelope may take over never belongs to a send
// that can still go out.
const sendLimit = draftHoldTTL / 2

// errSendTooSlow stops a send that took longer than sendLimit.
var errSendTooSlow = errors.New("envelope: the send took too long")

// now is the clock the age of a hold is measured with.
var now = time.Now

// holdDocuments takes the hold on every document of the envelope, under the
// envelope's id. It returns the documents to give back should the send not happen,
// also when it fails: those it holds, and those it got no clear answer about, which
// may be held. A refused document is not among them, nor one that is not there.
func (r *router) holdDocuments(ctx *azugo.Context, docs *clients.Documents, envelopeID string, view *store.EnvelopeView, freeze bool) ([]string, error) {
	held := make([]string, 0, len(view.Documents))
	for _, d := range view.Documents {
		mayBeHeld, err := r.holdDocument(ctx, docs, envelopeID, d.DocumentID, freeze)
		if mayBeHeld {
			held = append(held, d.DocumentID)
		}
		if err != nil {
			return held, err
		}
	}

	return held, nil
}

// holdDocument takes the hold on one document. When another envelope has it, and
// that envelope is no longer signing, the hold was left behind: it is released in
// that envelope's name and asked for once more, and the second answer stands.
//
// mayBeHeld reports whether this envelope holds the document now, or might.
func (r *router) holdDocument(ctx *azugo.Context, docs *clients.Documents, envelopeID, documentID string, freeze bool) (mayBeHeld bool, err error) {
	err = docs.HoldForSigning(ctx, documentID, envelopeID, freeze)

	var other *clients.InAnotherSigning
	if !errors.As(err, &other) {
		return err == nil || !clients.IsGone(err), err
	}
	if other.Holder == "" {
		return false, err
	}

	leftOver, stateErr := r.leftOver(ctx, other)
	if stateErr != nil {
		return false, stateErr
	}
	if !leftOver {
		return false, err
	}

	ctx.Log().Warn("releasing a hold that another envelope left behind",
		zap.String("envelope", envelopeID), zap.String("holder", other.Holder))
	if err := docs.ReleaseLeftOver(ctx, documentID, other); err != nil {
		return false, err
	}

	err = docs.HoldForSigning(ctx, documentID, envelopeID, freeze)
	if errors.As(err, &other) {
		return false, err
	}

	return err == nil || !clients.IsGone(err), err
}

// leftOver judges a hold by the state of the envelope that has it. An envelope that
// is out keeps it. A draft keeps it while the hold is young, or of unknown age,
// because a send may be under way. Any other, and one that no longer exists, has no
// signing left to protect.
func (r *router) leftOver(ctx context.Context, hold *clients.InAnotherSigning) (bool, error) {
	state, err := r.Store().EnvelopeState(ctx, hold.Holder)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return true, nil
	case err != nil:
		return false, err
	case settle.Open(state.Status):
		return false, nil
	case state.Status == "draft":
		return !hold.HeldAt.IsZero() && now().Sub(hold.HeldAt) >= draftHoldTTL, nil
	default:
		return true, nil
	}
}

// releaseUnlessOpen gives back the holds a send took when the send did not happen.
// Another request may have sent the same envelope meanwhile, under the same holder
// id, so the envelope is looked at first: an open one keeps its holds. When that
// cannot be told the holds stay too, because held is the safe side. It is looked at
// again after the release, and an envelope that was sent in between gets its holds
// back. Failures are only logged: the caller is owed the error that stopped the send.
func (r *router) releaseUnlessOpen(ctx *azugo.Context, docs *clients.Documents, id string, held []string) {
	if len(held) == 0 {
		return
	}

	// Not the request's own cancellation: the caller may be gone.
	cctx, stop := context.WithTimeout(context.WithoutCancel(ctx.Unpooled()), cancelTimeout)
	defer stop()

	state, err := r.Store().EnvelopeState(cctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// Gone, so nothing will ever release these but this.
	case err != nil:
		ctx.Log().Error("could not read the envelope after a send that failed — its documents stay held",
			zap.String("envelope", id), zap.Error(err))

		return
	case settle.Open(state.Status):
		return
	}

	// Release logs each document it could not give back. A freeze that names no
	// holder stays: this envelope was never out.
	_ = settle.Release(cctx, docs, ctx.Log(), id, held, false)

	if _, err := settle.TakeBack(cctx, docs, r.Store(), ctx.Log(), id, held); err != nil {
		ctx.Log().Error("could not look at the envelope again after releasing its documents",
			zap.String("envelope", id), zap.Error(err))
	}
}

// slotIdentities returns the non-empty identity references named on the given slot
// inputs — the people whose personal data the create processes (for the GDPR access
// record).
func slotIdentities(slots []slotInput) []string {
	out := make([]string, 0, len(slots))
	for _, s := range slots {
		if s.IdentityRef != "" {
			out = append(out, s.IdentityRef)
		}
	}

	return out
}

// viewSlotIdentities returns the non-empty identity references on a stored
// envelope's slots (for the GDPR access record on send).
func viewSlotIdentities(view *store.EnvelopeView) []string {
	out := make([]string, 0, len(view.Slots))
	for _, s := range view.Slots {
		if s.IdentityRef != "" {
			out = append(out, s.IdentityRef)
		}
	}

	return out
}

// slotInputToStore maps a slot DTO onto the store input.
func slotInputToStore(envelopeID, owner string, s slotInput) store.AddSlotInput {
	return store.AddSlotInput{
		EnvelopeID:  envelopeID,
		Owner:       owner,
		OrderIndex:  s.OrderIndex,
		IdentityRef: s.IdentityRef,
		Role:        s.Role,
		Flow:        s.Flow,
		RequiredLoA: s.RequiredLoA,
		ReturnURL:   s.ReturnURL,
	}
}

var (
	// errNotReady marks the document collaborator as unconfigured (attach fails closed).
	errNotReady = errors.New("document collaborator is not configured")
	// errMissingHash marks a document reference whose content hash could not be read.
	errMissingHash = errors.New("document content hash unavailable")
)

// expiry resolves the deadline to store on a new envelope: what the caller asked
// for, or the service's configured default counted from now. A configured default of
// zero leaves the envelope open-ended, and an open-ended envelope simply never
// expires on its own.
func (r *router) expiry(requested string) string {
	if requested != "" {
		return requested
	}

	d := r.Config().DefaultExpiry
	if d <= 0 {
		return ""
	}

	return time.Now().UTC().Add(d).Format(time.RFC3339)
}

// requireScope enforces an envelopes:<level> scope. Inbound callers present
// service tokens; the matching grants are registered with those callers.
func (r *router) requireScope(ctx *azugo.Context, level string) bool {
	if ctx.User().HasScopeLevel("envelopes", level) {
		return true
	}

	ctx.Error(pkerrors.NewProblem("err:envelope:forbidden",
		pkerrors.WithDetail("missing envelopes:"+level+" scope")))

	return false
}

// mapErr maps a store/collaborator error onto the right HTTP status. A miss is 404
// (owner-filtered — absent-or-not-owned is indistinguishable, no enumeration leak);
// a stale-version transition is 409; a domain validation failure is 422.
func (r *router) mapErr(ctx *azugo.Context, err error) {
	var (
		httpErr   *clients.HTTPError
		elsewhere *clients.InAnotherSigning
	)
	switch {
	case errors.Is(err, store.ErrNotFound):
		ctx.Error(pkerrors.NewProblem("err:envelope:notFound",
			pkerrors.WithDetail("envelope or slot not found")))
	case errors.Is(err, store.ErrConflict):
		ctx.Error(pkerrors.NewProblem("err:envelope:conflict",
			pkerrors.WithDetail("the envelope changed concurrently; reload and retry")))
	case errors.Is(err, errEnded):
		ctx.Error(pkerrors.NewProblem("err:envelope:invalidState",
			pkerrors.WithStatus(fasthttp.StatusConflict),
			pkerrors.WithDetail(errEnded.Error())))
	case errors.Is(err, store.ErrFinishing):
		ctx.Error(pkerrors.NewProblem("err:envelope:finishing",
			pkerrors.WithStatus(fasthttp.StatusConflict),
			pkerrors.WithTitle("A signature is being added. Try again in a moment."),
			pkerrors.WithDetail("a signature is being added to this envelope; it can be closed when that has ended")))
	case errors.Is(err, store.ErrDuplicate):
		ctx.Error(pkerrors.NewProblem("err:envelope:duplicate",
			pkerrors.WithDetail(err.Error())))
	case errors.Is(err, store.ErrSlotLimit):
		// The edition's signer count, not a transient condition: 422, and the detail
		// says what the product does rather than hinting at a setting to change.
		ctx.Error(pkerrors.NewProblem("err:envelope:slotLimit",
			pkerrors.WithStatus(fasthttp.StatusUnprocessableEntity),
			pkerrors.WithDetail("this envelope already has its signers; signing here is between two parties")))
	case errors.Is(err, store.ErrInvalid):
		// A domain validation failure is 422 (the "invalid" reason maps to 400 by
		// default, so pin the status).
		ctx.Error(pkerrors.NewProblem("err:envelope:invalid",
			pkerrors.WithStatus(fasthttp.StatusUnprocessableEntity),
			pkerrors.WithDetail(err.Error())))
	case errors.Is(err, errNotReady):
		ctx.Error(pkerrors.NewProblem("err:envelope:notConfigured",
			pkerrors.WithStatus(fasthttp.StatusServiceUnavailable),
			pkerrors.WithDetail("document validation is not configured")))
	case errors.Is(err, errMissingHash):
		ctx.Error(pkerrors.NewProblem("err:envelope:missingHash",
			pkerrors.WithStatus(fasthttp.StatusBadGateway),
			pkerrors.WithDetail("could not read the document content hash")))
	case errors.As(err, &elsewhere):
		// A document that is out in another signing: our own sentence, so that nothing
		// about the other signing is passed on.
		ctx.Error(pkerrors.NewProblem(clients.CodeInAnotherSigning,
			pkerrors.WithStatus(fasthttp.StatusConflict),
			pkerrors.WithTitle("This document is already out for signing"),
			pkerrors.WithDetail("a document of this envelope is out for signing elsewhere; it can be sent when that signing has ended")))
	case errors.Is(err, errSendTooSlow):
		ctx.Error(pkerrors.NewProblem("err:upstream:unavailable",
			pkerrors.WithStatus(fasthttp.StatusServiceUnavailable),
			pkerrors.WithDetail("the document service answered too slowly; the envelope was not sent and can be sent again")))
	case errors.As(err, &httpErr):
		// A document the user does not own returns not-found at the document
		// service; surface it as not-found here so an unauthorized reference is
		// indistinguishable from an absent one — a deliberate produce, not a relay.
		if clients.IsGone(err) {
			ctx.Error(pkerrors.NewProblem("err:document:notFound",
				pkerrors.WithDetail("document not found")))

			return
		}
		// Any other downstream failure: relay the terminal problem (preserving its
		// code, source, and trace id) rather than collapsing it to a bare gateway error.
		outer := httpErr.StatusCode
		// A 404 without that code is not an answer about a document: it is a failure.
		if outer >= fasthttp.StatusInternalServerError || outer == fasthttp.StatusNotFound {
			outer = fasthttp.StatusBadGateway
		}
		down, _ := pkerrors.ParseProblem([]byte(httpErr.Body))
		ctx.Error(pkerrors.Relay(down, r.AppName, outer))
	default:
		// No downstream response — an internal failure; log the cause off the wire.
		ctx.Log().Error("envelope operation failed", zap.Error(err))
		ctx.Error(pkerrors.NewProblem("err:envelope:internal"))
	}
}

// callerSerial returns the caller's authenticated eIDAS identity code (the
// serial_number claim) in the one spelling this platform compares, or "" when the
// token carries none. It is the key that matches a caller to an invited signer
// slot — a trusted token claim, never a spoofable header — so a co-signer, not
// only the owner, can read the envelope and act on their slot.
//
// The claim is already canonical when it comes from this platform's own identity
// service. It is reduced again here because this is the matching side of an
// invitation written by a different system: if the two ever spell one person two
// ways, the person who cannot claim their slot has no way to tell anyone why.
// Reducing a value that is already reduced changes nothing.
func callerSerial(ctx *azugo.Context) string {
	claim := ctx.User().ClaimValue("serial_number")
	if claim == "" {
		return ""
	}

	return identitycode.Key(claim)
}

// subjectToken returns the raw inbound access token (without its auth scheme) so
// it can be exchanged for a delegated token on the document calls made for the
// user. Inbound tokens are DPoP-bound, so the scheme is "DPoP"; "Bearer" is
// tolerated.
func subjectToken(ctx *azugo.Context) string {
	h := ctx.Header.Get("Authorization")
	if i := strings.IndexByte(h, ' '); i >= 0 {
		return strings.TrimSpace(h[i+1:])
	}

	return strings.TrimSpace(h)
}
