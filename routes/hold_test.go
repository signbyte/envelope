package routes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"azugo.io/azugo"
	"github.com/gmb-lib/go-authbyte/authclient"
	"github.com/go-quicktest/qt"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	api "github.com/signbyte/envelope"
	"github.com/signbyte/envelope/clients"
	"github.com/signbyte/envelope/store"
)

// holdingDocs stands in for the document service's hold on a chain: one holder per
// document with the time it took the hold, and a download freeze that the holder's
// release lifts. A freeze that names no holder is lifted only by a release that says
// unnamed.
type holdingDocs struct {
	mu     sync.Mutex
	holder map[string]string
	heldAt map[string]string
	frozen map[string]bool
	grants int
	holds  int
	// releases lists the signing-release calls as they arrived: document and body.
	releases     []string
	failReleases bool
	// heldAgain has a holder take its document again right after somebody was told of
	// its hold.
	heldAgain bool
}

func newHoldingDocs() *holdingDocs {
	return &holdingDocs{holder: map[string]string{}, heldAt: map[string]string{}, frozen: map[string]bool{}}
}

func (d *holdingDocs) DoServiceOnBehalf(_ context.Context, _, _, _, _, _, fullURL string, _ http.Header, _ []byte) (*authclient.BackgroundResponse, error) {
	return &authclient.BackgroundResponse{StatusCode: http.StatusOK, Body: docMeta(path.Base(fullURL), "svc:test-client", "hash-1")}, nil
}

func (d *holdingDocs) DoService(_ context.Context, _, _, _, fullURL string, _ http.Header, body []byte) (*authclient.BackgroundResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	var in struct {
		Holder  string `json:"holder"`
		Freeze  bool   `json:"freeze"`
		Unnamed bool   `json:"unnamed"`
		HeldAt  string `json:"heldAt"`
	}
	id := path.Base(path.Dir(fullURL))

	switch path.Base(fullURL) {
	case "signing-hold":
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, err
		}
		d.holds++
		if h := d.holder[id]; h != in.Holder && (h != "" || d.frozen[id]) {
			named := ""
			if h != "" {
				named = `,"holder":"` + h + `"`
				if at := d.heldAt[id]; at != "" {
					named += `,"heldAt":"` + at + `"`
				}
				if d.heldAgain {
					d.heldAt[id] = time.Now().UTC().Add(time.Second).Format(time.RFC3339)
				}
			}

			return &authclient.BackgroundResponse{
				StatusCode: http.StatusConflict,
				Body:       []byte(`{"code":"err:document:inAnotherSigning","title":"held","status":409` + named + `}`),
			}, nil
		}
		if d.holder[id] != in.Holder {
			d.heldAt[id] = time.Now().UTC().Format(time.RFC3339)
		}
		d.holder[id] = in.Holder
		d.frozen[id] = d.frozen[id] || in.Freeze
	case "signing-release":
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, err
		}
		d.releases = append(d.releases, id+" "+string(body))
		if d.failReleases {
			return &authclient.BackgroundResponse{StatusCode: http.StatusInternalServerError}, nil
		}
		sameHold := in.HeldAt == "" || in.HeldAt == d.heldAt[id]
		if h := d.holder[id]; sameHold && ((h != "" && h == in.Holder) || (h == "" && in.Unnamed)) {
			delete(d.holder, id)
			delete(d.heldAt, id)
			d.frozen[id] = false
		}
	case "retention":
		return &authclient.BackgroundResponse{StatusCode: http.StatusOK, Body: []byte(`{"retentionUntil":"2031-01-01T00:00:00Z","liveRows":1}`)}, nil
	case "acl":
		d.grants++
	}

	return &authclient.BackgroundResponse{StatusCode: http.StatusOK}, nil
}

func (d *holdingDocs) held(id string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.holder[id], d.frozen[id]
}

// act posts one transition and returns the status and the raw answer.
func act(t *testing.T, tc *azugo.TestClient, envelopeID, what string) (int, string) {
	t.Helper()
	resp, err := tc.Post("/api/v1/envelopes/"+envelopeID+"/"+what, nil, tc.WithHeader("X-Test-Scopes", "envelopes:transition"))
	qt.Assert(t, qt.IsNil(err))
	defer fasthttp.ReleaseResponse(resp)
	body, err := resp.BodyUncompressed()
	qt.Assert(t, qt.IsNil(err))

	return resp.StatusCode(), string(body)
}

func draftOf(t *testing.T, tc *azugo.TestClient, documents string) string {
	t.Helper()

	return createEnvelope(t, tc, `{"documents":[`+documents+`],"slots":[{"orderIndex":1,"identityRef":"`+testIDCodeLV(1)+`"}]}`).ID
}

func envelopeStatus(t *testing.T, tc *azugo.TestClient, id string) string {
	t.Helper()
	resp, err := tc.Get("/api/v1/envelopes/"+id, tc.WithHeader("X-Test-Scopes", "envelopes:read"))
	qt.Assert(t, qt.IsNil(err))
	defer fasthttp.ReleaseResponse(resp)
	var view envelopeView
	qt.Assert(t, qt.IsNil(json.Unmarshal(resp.Body(), &view)))

	return view.Envelope.Status
}

func assertRefusedAsElsewhere(t *testing.T, status int, body, other string) {
	t.Helper()
	qt.Check(t, qt.Equals(status, fasthttp.StatusConflict))
	qt.Check(t, qt.StringContains(body, `"err:document:inAnotherSigning"`))
	qt.Check(t, qt.StringContains(body, "This document is already out for signing"))
	qt.Check(t, qt.IsFalse(strings.Contains(body, other)), qt.Commentf("%s", body))
	qt.Check(t, qt.IsFalse(strings.Contains(body, "holder")), qt.Commentf("%s", body))
	qt.Check(t, qt.IsFalse(strings.Contains(body, "heldAt")), qt.Commentf("%s", body))
}

// A document that is out cannot go out a second time, the refusal names no other
// envelope and gives nobody access, and once the first ends the second goes.
func TestASecondSigningOfADocumentIsRefused(t *testing.T) {
	docs := newHoldingDocs()
	app := appWithDocs(t, docs)
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	first := draftOf(t, tc, `"doc-1"`)
	second := draftOf(t, tc, `"doc-1"`)

	status, body := act(t, tc, first, "send")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
	grants := docs.grants

	status, body = act(t, tc, second, "send")
	assertRefusedAsElsewhere(t, status, body, first)
	qt.Check(t, qt.Equals(envelopeStatus(t, tc, second), "draft"))
	qt.Check(t, qt.Equals(docs.grants, grants))

	status, _ = act(t, tc, first, "cancel")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))
	status, body = act(t, tc, second, "send")
	qt.Check(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
}

// Cancelling a draft of a document that is out in another envelope leaves that
// envelope's hold and freeze where they are.
func TestEndingADraftDoesNotUnlockAnotherSigning(t *testing.T) {
	docs := newHoldingDocs()
	app := appWithDocs(t, docs)
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	out := draftOf(t, tc, `"doc-1"`)
	draft := draftOf(t, tc, `"doc-1"`)
	status, body := act(t, tc, out, "send")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))

	status, _ = act(t, tc, draft, "cancel")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))

	holder, frozen := docs.held("doc-1")
	qt.Check(t, qt.Equals(holder, out))
	qt.Check(t, qt.IsTrue(frozen))
}

// One refused document gives back the holds the send had taken, and the answer is
// the refusal also when giving back fails.
func TestARefusedDocumentReleasesTheOthers(t *testing.T) {
	for name, failReleases := range map[string]bool{"released": false, "the release fails": true} {
		t.Run(name, func(t *testing.T) {
			docs := newHoldingDocs()
			app := appWithDocs(t, docs)
			app.Start(t)
			defer app.Stop()
			tc := app.TestClient()

			first := draftOf(t, tc, `"doc-2"`)
			both := draftOf(t, tc, `"doc-1","doc-2"`)
			status, body := act(t, tc, first, "send")
			qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
			docs.failReleases = failReleases

			status, body = act(t, tc, both, "send")
			assertRefusedAsElsewhere(t, status, body, first)
			qt.Check(t, qt.Equals(envelopeStatus(t, tc, both), "draft"))

			holder, frozen := docs.held("doc-1")
			if failReleases {
				qt.Check(t, qt.Equals(holder, both))
			} else {
				qt.Check(t, qt.Equals(holder, ""))
				qt.Check(t, qt.IsFalse(frozen))
			}
			holder, frozen = docs.held("doc-2")
			qt.Check(t, qt.Equals(holder, first))
			qt.Check(t, qt.IsTrue(frozen))
		})
	}
}

// A download freeze that names no holder refuses the send and is left in place.
func TestAFreezeWithNoHolderIsNotReleasedByARefusedSend(t *testing.T) {
	docs := newHoldingDocs()
	docs.frozen["doc-1"] = true
	app := appWithDocs(t, docs)
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	status, _ := act(t, tc, draftOf(t, tc, `"doc-1"`), "send")
	qt.Check(t, qt.Equals(status, fasthttp.StatusConflict))

	_, frozen := docs.held("doc-1")
	qt.Check(t, qt.IsTrue(frozen))
}

// conflictingStore fails the send's transition. With sentElsewhere it applies it
// first, which is what another request sending the same envelope looks like.
type conflictingStore struct {
	store.Store

	sentElsewhere bool
}

func (s *conflictingStore) ApplyTransition(ctx context.Context, id, owner, to string, version int) (*store.Transition, error) {
	if s.sentElsewhere {
		if _, err := s.Store.ApplyTransition(ctx, id, owner, to, version); err != nil {
			return nil, err
		}

		return nil, store.ErrConflict
	}

	return nil, errors.New("store unavailable")
}

// When the transition fails the envelope is read again: an open one keeps its hold,
// one that did not go out gives it back.
func TestAFailedTransitionKeepsTheHoldOnlyOfAnOpenEnvelope(t *testing.T) {
	for name, sentElsewhere := range map[string]bool{"sent by another request": true, "not sent": false} {
		t.Run(name, func(t *testing.T) {
			docs := newHoldingDocs()
			app := api.TestApp(t)
			app.SetStore(&conflictingStore{Store: app.Store(), sentElsewhere: sentElsewhere})
			qt.Assert(t, qt.IsNil(Init(app)))
			app.SetDocuments(clients.NewDocuments(docs, "http://document", "svc:document"))
			server := azugo.NewTestApp(app.App)
			server.Start(t)
			defer server.Stop()
			tc := server.TestClient()

			id := draftOf(t, tc, `"doc-1"`)
			status, body := act(t, tc, id, "send")
			qt.Check(t, qt.Not(qt.Equals(status, fasthttp.StatusOK)), qt.Commentf("%s", body))

			holder, frozen := docs.held("doc-1")
			if sentElsewhere {
				qt.Check(t, qt.Equals(holder, id))
				qt.Check(t, qt.IsTrue(frozen))
			} else {
				qt.Check(t, qt.Equals(holder, ""))
				qt.Check(t, qt.IsFalse(frozen))
			}
		})
	}
}

// releasedAs is a release of doc-1 by holder, as it goes out.
func releasedAs(holder string, unnamed bool) string {
	return `doc-1 {"holder":"` + holder + `","unnamed":` + strconv.FormatBool(unnamed) + `}`
}

// draftWithSlot is a draft over doc-1 with one slot, and that slot's id.
func draftWithSlot(t *testing.T, tc *azugo.TestClient) (id, slot string) {
	t.Helper()
	env := createEnvelope(t, tc, `{"documents":["doc-1"],"slots":[{"orderIndex":1,"identityRef":"`+testIDCodeLV(1)+`"}]}`)

	return env.ID, env.SlotIDs[0]
}

// A release says whether the envelope was really out, which decides whether a freeze
// that names no holder may go with it.
func TestOnlyAnEnvelopeThatWasOutLiftsANamelessFreeze(t *testing.T) {
	for _, tc := range []struct {
		name    string
		steps   []string
		unnamed bool
	}{
		{"cancelled while out", []string{"send", "cancel"}, true},
		{"cancelled as a draft", []string{"cancel"}, false},
		{"completed", []string{"send", "signed"}, true},
		{"declined while out", []string{"send", "decline"}, true},
		{"declined as a draft", []string{"decline"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs := newHoldingDocs()
			app := appWithDocs(t, docs)
			app.Start(t)
			defer app.Stop()
			client := app.TestClient()

			id, slot := draftWithSlot(t, client)
			for _, step := range tc.steps {
				switch step {
				case "signed":
					signCallback(t, client, id, slot, `{"signatureId":"sig-1"}`)
				case "decline":
					status, body := act(t, client, id, "slots/"+slot+"/decline")
					qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
				default:
					status, body := act(t, client, id, step)
					qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
				}
			}

			qt.Check(t, qt.DeepEquals(docs.releases, []string{releasedAs(id, tc.unnamed)}))
		})
	}
}

// A document frozen by a signing that began before holds had names stays frozen when
// the draft it refused is cancelled.
func TestCancellingARefusedDraftKeepsAFreezeWithNoHolder(t *testing.T) {
	docs := newHoldingDocs()
	docs.frozen["doc-1"] = true
	app := appWithDocs(t, docs)
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	refused := draftOf(t, tc, `"doc-1"`)
	status, _ := act(t, tc, refused, "send")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusConflict))
	qt.Check(t, qt.Equals(docs.holds, 1))
	status, _ = act(t, tc, refused, "cancel")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))

	_, frozen := docs.held("doc-1")
	qt.Check(t, qt.IsTrue(frozen))
	status, _ = act(t, tc, draftOf(t, tc, `"doc-1"`), "send")
	qt.Check(t, qt.Equals(status, fasthttp.StatusConflict))
}

// The envelope that has the hold says whether it is still signing. One that is not is
// released in its own name, said once in the log, and the hold is asked for again.
func TestAHoldIsJudgedByTheEnvelopeThatHasIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		// holder lists what the holding envelope went through; nil means there is no
		// such envelope.
		holder []string
		heldAt string // "" keeps the time of the hold, "none" leaves it out
		age    time.Duration
		freed  bool
	}{
		{name: "sent", holder: []string{}, age: time.Hour},
		{name: "in progress", holder: []string{"job"}, age: time.Hour},
		{name: "a young draft", holder: []string{"draft"}, age: 9 * time.Minute},
		{name: "an old draft", holder: []string{"draft"}, age: 11 * time.Minute, freed: true},
		{name: "a draft, time not said", holder: []string{"draft"}, heldAt: "none", age: time.Hour},
		{name: "a draft, time unreadable", holder: []string{"draft"}, heldAt: "yesterday", age: time.Hour},
		{name: "cancelled", holder: []string{"cancel"}, freed: true},
		{name: "no such envelope", freed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs := newHoldingDocs()
			app := appWithDocs(t, docs)
			app.Start(t)
			defer app.Stop()
			logCore, logged := observer.New(zap.WarnLevel)
			qt.Assert(t, qt.IsNil(app.ReplaceLogger(zap.New(logCore))))
			client := app.TestClient()

			holder := "01J00000000000000000000000"
			if tc.holder != nil {
				var slot string
				holder, slot = draftWithSlot(t, client)
				if len(tc.holder) == 0 || tc.holder[0] != "draft" {
					for _, step := range append([]string{"send"}, tc.holder...) {
						if step == "job" {
							resp, err := client.Post("/api/v1/envelopes/"+holder+"/slots/"+slot+"/job", []byte(`{"jobId":"job-1"}`),
								client.WithHeader("X-Test-Scopes", "envelopes:transition"))
							qt.Assert(t, qt.IsNil(err))
							qt.Assert(t, qt.Equals(resp.StatusCode(), fasthttp.StatusOK))
							fasthttp.ReleaseResponse(resp)

							continue
						}
						status, body := act(t, client, holder, step)
						qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
					}
				}
			}
			// The hold as it is left on the document, whatever the steps did with it.
			docs.holder["doc-1"], docs.frozen["doc-1"] = holder, true
			switch tc.heldAt {
			case "none":
				delete(docs.heldAt, "doc-1")
			case "":
				docs.heldAt["doc-1"] = time.Now().UTC().Format(time.RFC3339)
			default:
				docs.heldAt["doc-1"] = tc.heldAt
			}
			leftAt := docs.heldAt["doc-1"]
			docs.holds, docs.releases = 0, nil
			now = func() time.Time { return time.Now().Add(tc.age) }
			t.Cleanup(func() { now = time.Now })

			id := draftOf(t, client, `"doc-1"`)
			status, body := act(t, client, id, "send")

			warnings := logged.FilterMessage("releasing a hold that another envelope left behind").All()
			if !tc.freed {
				assertRefusedAsElsewhere(t, status, body, holder)
				qt.Check(t, qt.Equals(docs.holds, 1))
				qt.Check(t, qt.HasLen(docs.releases, 0))
				qt.Check(t, qt.HasLen(warnings, 0))

				return
			}
			qt.Check(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
			// Refused, taken, and asked for once more after the send.
			qt.Check(t, qt.Equals(docs.holds, 3))
			qt.Check(t, qt.DeepEquals(docs.releases, []string{
				`doc-1 {"heldAt":"` + leftAt + `","holder":"` + holder + `","unnamed":false}`,
			}))
			now2, _ := docs.held("doc-1")
			qt.Check(t, qt.Equals(now2, id))
			qt.Assert(t, qt.HasLen(warnings, 1))
			qt.Check(t, qt.Equals(warnings[0].ContextMap()["envelope"], any(id)))
			qt.Check(t, qt.Equals(warnings[0].ContextMap()["holder"], any(holder)))
		})
	}
}

// A left-over hold that its holder has taken again by the time it is released is not
// left over any more: it stays, and the other envelope is refused.
func TestAHoldTakenAgainMeanwhileIsNotTakenOver(t *testing.T) {
	docs := newHoldingDocs()
	docs.heldAgain = true
	app := appWithDocs(t, docs)
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	holder := draftOf(t, tc, `"doc-1"`)
	docs.holder["doc-1"], docs.frozen["doc-1"] = holder, true
	docs.heldAt["doc-1"] = time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)

	status, body := act(t, tc, draftOf(t, tc, `"doc-1"`), "send")
	assertRefusedAsElsewhere(t, status, body, holder)
	still, frozen := docs.held("doc-1")
	qt.Check(t, qt.Equals(still, holder))
	qt.Check(t, qt.IsTrue(frozen))
}

// A failed send of the same envelope can give the hold back just before this one goes
// out, still reading a draft. The sent envelope holds its document all the same.
func TestASentEnvelopeHoldsWhatAnotherSendGaveBack(t *testing.T) {
	docs := givenBackDocs{newHoldingDocs()}
	app := appWithDocs(t, docs)
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	id, _ := draftWithSlot(t, tc)
	status, body := act(t, tc, id, "send")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
	holder, frozen := docs.held("doc-1")
	qt.Check(t, qt.Equals(holder, id))
	qt.Check(t, qt.IsTrue(frozen))
}

// givenBackDocs loses a hold with the first grant after it, as when another request
// releases it.
type givenBackDocs struct{ *holdingDocs }

func (d givenBackDocs) DoService(ctx context.Context, a, b, c, fullURL string, h http.Header, body []byte) (*authclient.BackgroundResponse, error) {
	if path.Base(fullURL) == "acl" {
		d.mu.Lock()
		if d.grants == 0 {
			delete(d.holder, "doc-1")
			delete(d.heldAt, "doc-1")
			d.frozen["doc-1"] = false
		}
		d.mu.Unlock()
	}

	return d.holdingDocs.DoService(ctx, a, b, c, fullURL, h, body)
}

// A send that takes so long that its hold could be taken over does not go out.
func TestASendThatTakesTooLongDoesNotGoOut(t *testing.T) {
	docs := newHoldingDocs()
	app := appWithDocs(t, docs)
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	id := draftOf(t, tc, `"doc-1"`)
	calls := 0
	now = func() time.Time {
		calls++

		return time.Now().Add(time.Duration(calls) * (sendLimit + time.Second))
	}
	t.Cleanup(func() { now = time.Now })

	status, body := act(t, tc, id, "send")
	qt.Check(t, qt.Equals(status, fasthttp.StatusServiceUnavailable), qt.Commentf("%s", body))
	holder, _ := docs.held("doc-1")
	qt.Check(t, qt.Equals(holder, ""))

	now = time.Now
	status, body = act(t, tc, id, "send")
	qt.Check(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
}

// stickyDocs refuses every hold in the name of an envelope that does not exist.
type stickyDocs struct{ *holdingDocs }

func (d stickyDocs) DoService(ctx context.Context, a, b, c, fullURL string, h http.Header, body []byte) (*authclient.BackgroundResponse, error) {
	if path.Base(fullURL) != "signing-hold" {
		return d.holdingDocs.DoService(ctx, a, b, c, fullURL, h, body)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.holds++

	return &authclient.BackgroundResponse{
		StatusCode: http.StatusConflict,
		Body:       []byte(`{"code":"err:document:inAnotherSigning","holder":"gone-envelope","heldAt":"2020-01-01T00:00:00Z"}`),
	}, nil
}

func TestAHoldIsAskedForOnlyOnceMore(t *testing.T) {
	docs := stickyDocs{newHoldingDocs()}
	app := appWithDocs(t, docs)
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	status, body := act(t, tc, draftOf(t, tc, `"doc-1"`), "send")
	assertRefusedAsElsewhere(t, status, body, "gone-envelope")
	qt.Check(t, qt.Equals(docs.holds, 2))
}

// lostAnswerDocs takes a hold and loses the answer.
type lostAnswerDocs struct {
	*holdingDocs

	lose atomic.Bool
}

func (d *lostAnswerDocs) DoService(ctx context.Context, a, b, c, fullURL string, h http.Header, body []byte) (*authclient.BackgroundResponse, error) {
	resp, err := d.holdingDocs.DoService(ctx, a, b, c, fullURL, h, body)
	if path.Base(fullURL) == "signing-hold" && d.lose.CompareAndSwap(true, false) {
		return nil, errors.New("timeout")
	}

	return resp, err
}

// A hold with no clear answer may have been taken, so it is given back with the rest.
func TestAHoldWhoseAnswerWasLostIsGivenBack(t *testing.T) {
	docs := &lostAnswerDocs{holdingDocs: newHoldingDocs()}
	docs.lose.Store(true)
	app := appWithDocs(t, docs)
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	id := draftOf(t, tc, `"doc-1"`)
	status, body := act(t, tc, id, "send")
	qt.Check(t, qt.Not(qt.Equals(status, fasthttp.StatusOK)), qt.Commentf("%s", body))
	qt.Check(t, qt.Equals(envelopeStatus(t, tc, id), "draft"))

	holder, frozen := docs.held("doc-1")
	qt.Check(t, qt.Equals(holder, ""))
	qt.Check(t, qt.IsFalse(frozen))
	qt.Check(t, qt.DeepEquals(docs.releases, []string{releasedAs(id, false)}))
}

// raceDocs fails the next access grant, and runs beforeRelease inside the next
// release, before it takes effect.
type raceDocs struct {
	*holdingDocs

	failGrant     atomic.Bool
	beforeRelease atomic.Pointer[func()]
}

func (d *raceDocs) DoService(ctx context.Context, a, b, c, fullURL string, h http.Header, body []byte) (*authclient.BackgroundResponse, error) {
	switch path.Base(fullURL) {
	case "acl":
		if d.failGrant.CompareAndSwap(true, false) {
			return &authclient.BackgroundResponse{StatusCode: http.StatusServiceUnavailable}, nil
		}
	case "signing-release":
		if run := d.beforeRelease.Swap(nil); run != nil {
			(*run)()
		}
	}

	return d.holdingDocs.DoService(ctx, a, b, c, fullURL, h, body)
}

// A send that fails gives its holds back; another request may send the same envelope
// between the look at it and the release, and then gets its hold again.
func TestAnEnvelopeSentDuringTheReleaseGetsItsHoldBack(t *testing.T) {
	docs := &raceDocs{holdingDocs: newHoldingDocs()}
	app := appWithDocs(t, docs)
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	id := draftOf(t, tc, `"doc-1"`)
	second := func() {
		status, body := act(t, app.TestClient(), id, "send")
		qt.Check(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
	}
	docs.beforeRelease.Store(&second)
	docs.failGrant.Store(true)

	status, body := act(t, tc, id, "send")
	qt.Check(t, qt.Not(qt.Equals(status, fasthttp.StatusOK)), qt.Commentf("%s", body))
	qt.Check(t, qt.Equals(envelopeStatus(t, tc, id), "sent"))

	holder, frozen := docs.held("doc-1")
	qt.Check(t, qt.Equals(holder, id))
	qt.Check(t, qt.IsTrue(frozen))
}
