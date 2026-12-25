// Package settle holds what a workflow owes its documents at the moment it ends,
// in one place so that every path which ends a workflow does the same thing.
//
// Two obligations fall due together at a terminal transition, and they are due
// whether a person ended the envelope or the envelope ended itself:
//
//   - the hold the envelope took on its documents when it was sent is released, so the
//     signed result becomes readable by the people entitled to it and the documents
//     can go out in another signing;
//   - the instant the documents stop being downloadable is read and pinned on the
//     envelope, so retention knows how long the tracking page must outlive them.
//
// It is read HERE, at the transition, because this is the last moment it can move:
// document retention rolls forward on every signing act, and no signing happens on a
// terminal envelope. A value read any earlier is a lower bound, and acting on one
// would drop the tracking page while its document was still readable.
package settle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/signbyte/envelope/clients"
	"github.com/signbyte/envelope/store"
)

// Documents is the part of the document service this needs: the hold it releases (and
// takes back) and the retention it reads. All ride the service's own identity, so none
// needs a user — which is what lets a background task settle an envelope nobody asked
// about.
type Documents interface {
	HoldForSigning(ctx context.Context, documentID, holder string, freeze bool) error
	ReleaseFromSigning(ctx context.Context, documentID, holder string, unnamed bool) error
	ChainRetention(ctx context.Context, documentID string) (time.Time, int, error)
}

// Horizons is the part of the store that records how long an envelope is kept.
type Horizons interface {
	SetRetentionUntil(ctx context.Context, id string, until time.Time) error
}

// States is the part of the store that says where an envelope stands now.
type States interface {
	EnvelopeState(ctx context.Context, id string) (*store.EnvelopeState, error)
}

// Open reports whether an envelope of this status is out for signing.
func Open(status string) bool {
	return status == "sent" || status == "in_progress"
}

// Finished reports whether an envelope of this status has ended.
func Finished(status string) bool {
	switch status {
	case "completed", "declined", "cancelled", "expired":
		return true
	default:
		return false
	}
}

// Terminal settles one envelope against its documents: it releases them and then
// records the horizon. Both fail loud: a hold that was not released keeps its
// document from being read, and a wrong horizon is worse than none. Either way the
// envelope is left without a horizon, so it is not retired, is listed for repair,
// and a later pass tries again. unnamed is as in Release.
func Terminal(ctx context.Context, docs Documents, horizons Horizons, log *zap.Logger, envelopeID string, docIDs []string, unnamed bool) error {
	if err := Release(ctx, docs, log, envelopeID, docIDs, unnamed); err != nil {
		return err
	}

	return Horizon(ctx, docs, horizons, envelopeID, docIDs)
}

// Release gives up the envelope's hold on every one of the documents, under the
// envelope's own id, so a hold that belongs to another signing is left alone.
//
// unnamed also lifts a download freeze that names no holder, which is how a signing
// that began before holds had names is let go. Only an envelope that was really out
// may say so: for any other, such a freeze is some other signing's.
func Release(ctx context.Context, docs Documents, log *zap.Logger, envelopeID string, docIDs []string, unnamed bool) error {
	if log == nil {
		log = zap.NewNop()
	}

	var failed error
	for _, id := range docIDs {
		// A document the service no longer knows has no hold left to release.
		if err := docs.ReleaseFromSigning(ctx, id, envelopeID, unnamed); err != nil && !clients.IsGone(err) {
			log.Error("the hold on a document was not released",
				zap.String("envelope", envelopeID), zap.String("document", id), zap.Error(err))
			failed = err
		}
	}
	if failed != nil {
		return fmt.Errorf("release the hold on the documents: %w", failed)
	}

	return nil
}

// TakeBack looks at the envelope again after its documents were released. A request
// may have sent it in between, under the same holder id, and the release then took
// that send's hold: an open envelope gets it back, without the freeze on a further
// signing round. It reports whether the envelope is open; the error is that the
// envelope could not be read, so nothing is known.
func TakeBack(ctx context.Context, docs Documents, states States, log *zap.Logger, envelopeID string, docIDs []string) (bool, error) {
	if log == nil {
		log = zap.NewNop()
	}

	state, err := states.EnvelopeState(ctx, envelopeID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !Open(state.Status) {
		return false, nil
	}

	for _, id := range docIDs {
		if err := docs.HoldForSigning(ctx, id, envelopeID, !state.HasSignedSlot); err != nil {
			log.Error("could not take back the hold of an envelope that is out",
				zap.String("envelope", envelopeID), zap.String("document", id), zap.Error(err))
		}
	}

	return true, nil
}

// Horizon records how long the envelope must be kept and releases nothing. It is for
// the draft of a failed create, which was never sent and so holds nothing.
func Horizon(ctx context.Context, docs Documents, horizons Horizons, envelopeID string, docIDs []string) error {
	var horizon time.Time
	for _, id := range docIDs {
		until, live, err := docs.ChainRetention(ctx, id)
		if err != nil {
			// A document the service no longer knows puts no floor under the
			// envelope: nothing is readable, so there is nothing for the tracking
			// page to outlive. Treated as an answer rather than a failure, or a
			// chain deleted out from under an envelope would strand it forever.
			if !clients.IsGone(err) {
				return err
			}

			continue
		}
		// A chain with nothing stored has no download left to outlive either, so it
		// puts no floor under the envelope; the horizon is the latest across the rest.
		if live > 0 && until.After(horizon) {
			horizon = until
		}
	}

	// An envelope carrying no live documents at all still needs a horizon, or it
	// would wait forever. Now is the honest answer: nothing is readable from this
	// moment on.
	if horizon.IsZero() {
		horizon = time.Now().UTC()
	}

	return horizons.SetRetentionUntil(ctx, envelopeID, horizon)
}
