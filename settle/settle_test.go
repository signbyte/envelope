package settle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/go-quicktest/qt"
	"go.uber.org/zap"

	"github.com/signbyte/envelope/clients"
	"github.com/signbyte/envelope/store"
)

// documentNotFound is the document service saying that it has no such document.
func documentNotFound() error {
	return &clients.HTTPError{Service: "document", StatusCode: http.StatusNotFound, Body: `{"code":"err:document:notFound","status":404}`}
}

// perDocDocs answers a scripted retention per document and records the releases,
// each as the document and the holder that asked.
type perDocDocs struct {
	answers map[string]answer
	lifted  []string
	relErr  error
	holders []string
	unnamed []bool
	taken   []string
	holdErr error
}

type answer struct {
	until time.Time
	live  int
	err   error
}

func (d *perDocDocs) ReleaseFromSigning(_ context.Context, id, holder string, unnamed bool) error {
	d.lifted = append(d.lifted, id)
	d.holders = append(d.holders, holder)
	d.unnamed = append(d.unnamed, unnamed)

	return d.relErr
}

func (d *perDocDocs) HoldForSigning(_ context.Context, id, holder string, freeze bool) error {
	d.taken = append(d.taken, fmt.Sprintf("%s %s %t", id, holder, freeze))

	return d.holdErr
}

func (d *perDocDocs) ChainRetention(_ context.Context, id string) (time.Time, int, error) {
	a := d.answers[id]

	return a.until, a.live, a.err
}

// recorder captures what was pinned, or that nothing was.
type recorder struct {
	called bool
	id     string
	until  time.Time
	err    error
}

func (r *recorder) SetRetentionUntil(_ context.Context, id string, until time.Time) error {
	r.called, r.id, r.until = true, id, until

	return r.err
}

// The envelope must outlive the LONGEST-lived of its documents. Taking any other one
// would drop the tracking page while a document it tracks is still downloadable.
func TestTerminalPinsTheLatestHorizonAcrossDocuments(t *testing.T) {
	early := time.Now().UTC().Add(24 * time.Hour)
	late := time.Now().UTC().Add(240 * time.Hour)
	docs := &perDocDocs{answers: map[string]answer{
		"a": {until: early, live: 1},
		"b": {until: late, live: 1},
	}}
	rec := &recorder{}

	err := Terminal(context.Background(), docs, rec, zap.NewNop(), "env-1", []string{"a", "b"}, true)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsTrue(rec.until.Equal(late)))
	qt.Assert(t, qt.Equals(rec.id, "env-1"))
	qt.Assert(t, qt.DeepEquals(docs.lifted, []string{"a", "b"}))
}

// A chain holding nothing has no download left to outlive, so it puts no floor under
// the envelope — and an envelope with no live documents at all is settled at now,
// rather than waiting forever for a horizon that will never arrive.
func TestTerminalSettlesAtNowWhenNothingIsStored(t *testing.T) {
	docs := &perDocDocs{answers: map[string]answer{
		"a": {until: time.Now().UTC().Add(240 * time.Hour), live: 0},
	}}
	rec := &recorder{}

	before := time.Now().UTC()
	err := Terminal(context.Background(), docs, rec, zap.NewNop(), "env-1", []string{"a"}, true)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsTrue(rec.called))
	qt.Assert(t, qt.IsFalse(rec.until.Before(before)))
	qt.Assert(t, qt.IsFalse(rec.until.After(time.Now().UTC())))
}

// A chain the document service no longer knows is an answer, not a failure: nothing
// is readable, so nothing is owed. Treating it as a failure would strand the envelope
// on the repair list forever, retried every sweep for a document that is never
// coming back.
func TestTerminalTreatsAMissingChainAsNothingToOutlive(t *testing.T) {
	docs := &perDocDocs{answers: map[string]answer{
		"gone": {err: documentNotFound()},
	}}
	rec := &recorder{}

	err := Terminal(context.Background(), docs, rec, zap.NewNop(), "env-1", []string{"gone"}, true)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsTrue(rec.called))
}

// Any other failure to read is NOT an answer. Nothing is pinned, and the caller is
// told — because a horizon nobody read is how a tracking page disappears early.
func TestTerminalRefusesToPinAHorizonItCouldNotRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"transport", errors.New("connection refused")},
		{"server", &clients.HTTPError{Service: "document", StatusCode: http.StatusInternalServerError}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs := &perDocDocs{answers: map[string]answer{"a": {err: tc.err}}}
			rec := &recorder{}

			err := Terminal(context.Background(), docs, rec, zap.NewNop(), "env-1", []string{"a"}, true)
			qt.Assert(t, qt.IsNotNil(err))
			qt.Assert(t, qt.IsFalse(rec.called))
		})
	}
}

// Every release is asked for under the envelope's own id, so the document service
// can leave another signing's hold alone.
func TestTerminalReleasesUnderTheEnvelopesOwnID(t *testing.T) {
	docs := &perDocDocs{answers: map[string]answer{"a": {live: 1}, "b": {live: 1}}}

	err := Terminal(context.Background(), docs, &recorder{}, zap.NewNop(), "env-1", []string{"a", "b"}, true)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(docs.holders, []string{"env-1", "env-1"}))
	qt.Check(t, qt.DeepEquals(docs.unnamed, []bool{true, true}))
}

// The horizon of a draft that was never sent is recorded and nothing is released.
func TestHorizonReleasesNothing(t *testing.T) {
	until := time.Now().UTC().Add(240 * time.Hour)
	docs := &perDocDocs{answers: map[string]answer{"a": {until: until, live: 1}}}
	rec := &recorder{}

	err := Horizon(context.Background(), docs, rec, "env-1", []string{"a"})
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsTrue(rec.until.Equal(until)))
	qt.Check(t, qt.HasLen(docs.lifted, 0))
}

// A retention that cannot be read stops the horizon, not the release: every document
// of the envelope is still opened.
func TestTerminalReleasesEveryDocumentWhenARetentionCannotBeRead(t *testing.T) {
	docs := &perDocDocs{answers: map[string]answer{"a": {err: errors.New("connection refused")}, "b": {live: 1}}}
	rec := &recorder{}

	err := Terminal(context.Background(), docs, rec, zap.NewNop(), "env-1", []string{"a", "b"}, true)
	qt.Assert(t, qt.IsNotNil(err))
	qt.Check(t, qt.DeepEquals(docs.lifted, []string{"a", "b"}))
	qt.Check(t, qt.IsFalse(rec.called))
}

// A hold that was not released keeps its document from every other signing, so the
// envelope gets no horizon and stays on the repair list. The other documents are
// still released.
func TestTerminalPinsNoHorizonWhileAHoldIsNotReleased(t *testing.T) {
	docs := &perDocDocs{
		answers: map[string]answer{"a": {live: 1}, "b": {live: 1}},
		relErr:  errors.New("document service refused the release"),
	}
	rec := &recorder{}

	err := Terminal(context.Background(), docs, rec, zap.NewNop(), "env-1", []string{"a", "b"}, true)
	qt.Assert(t, qt.IsNotNil(err))
	qt.Check(t, qt.DeepEquals(docs.lifted, []string{"a", "b"}))
	qt.Check(t, qt.IsFalse(rec.called))
}

// A document the service no longer knows has no hold left, so it does not keep the
// envelope on the repair list.
func TestTerminalCountsAMissingDocumentAsReleased(t *testing.T) {
	missing := documentNotFound()
	docs := &perDocDocs{answers: map[string]answer{"gone": {err: missing}}, relErr: missing}
	rec := &recorder{}

	err := Terminal(context.Background(), docs, rec, zap.NewNop(), "env-1", []string{"gone"}, true)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsTrue(rec.called))
}

// fixedState answers one envelope state, or that there is no such envelope.
type fixedState struct{ state *store.EnvelopeState }

func (s fixedState) EnvelopeState(context.Context, string) (*store.EnvelopeState, error) {
	if s.state == nil {
		return nil, store.ErrNotFound
	}

	return s.state, nil
}

// An envelope that was sent between the release and this look gets its holds back,
// without the download freeze on a further signing round. Any other gets nothing.
func TestTakeBackHoldsAgainOnlyForAnOpenEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state *store.EnvelopeState
		open  bool
		taken []string
	}{
		{"a first round", &store.EnvelopeState{Status: "sent"}, true, []string{"a env-1 true"}},
		{"a further round", &store.EnvelopeState{Status: "in_progress", HasSignedSlot: true}, true, []string{"a env-1 false"}},
		{"a draft", &store.EnvelopeState{Status: "draft"}, false, nil},
		{"finished", &store.EnvelopeState{Status: "cancelled"}, false, nil},
		{"gone", nil, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs := &perDocDocs{}

			open, err := TakeBack(context.Background(), docs, fixedState{tc.state}, zap.NewNop(), "env-1", []string{"a"})
			qt.Assert(t, qt.IsNil(err))
			qt.Check(t, qt.Equals(open, tc.open))
			qt.Check(t, qt.DeepEquals(docs.taken, tc.taken))
		})
	}
}

// A 404 that does not say the document is gone, as from a service without the route,
// is a failure: no horizon is recorded, so the release is tried again.
func TestTerminalTakesABare404AsAFailure(t *testing.T) {
	bare := &clients.HTTPError{Service: "document", StatusCode: http.StatusNotFound}
	docs := &perDocDocs{answers: map[string]answer{"a": {live: 1}}, relErr: bare}
	rec := &recorder{}

	err := Terminal(context.Background(), docs, rec, zap.NewNop(), "env-1", []string{"a"}, true)
	qt.Check(t, qt.IsNotNil(err))
	qt.Check(t, qt.IsFalse(rec.called))
}
