package routes

import (
	"context"
	"encoding/json"
	"testing"

	api "github.com/signbyte/envelope"
	"github.com/signbyte/envelope/clients"

	"azugo.io/azugo"
	"github.com/go-quicktest/qt"
	"github.com/valyala/fasthttp"
)

// call makes one request with the given scope and answers its status and body.
func call(t *testing.T, tc *azugo.TestClient, method, path, scope, body string) (int, []byte) {
	t.Helper()

	opts := []azugo.TestClientOption{
		tc.WithHeader("X-Test-Scopes", scope),
		tc.WithHeader("Authorization", authToken),
	}

	var resp *fasthttp.Response
	var err error
	switch method {
	case fasthttp.MethodGet:
		resp, err = tc.Get(path, opts...)
	case fasthttp.MethodDelete:
		resp, err = tc.Delete(path, opts...)
	default:
		resp, err = tc.Post(path, []byte(body), opts...)
	}
	qt.Assert(t, qt.IsNil(err))
	defer fasthttp.ReleaseResponse(resp)

	return resp.StatusCode(), append([]byte(nil), resp.Body()...)
}

func TestSlotFinishingOverRoutes(t *testing.T) {
	app := appWithDocs(t, stubDoer{body: docMeta("doc-1", "svc:test-client", "hash-1")})
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	env := createEnvelope(t, tc, `{"title":"one","documents":["doc-1"],"slots":[{"orderIndex":1}]}`)
	base := "/api/v1/envelopes/" + env.ID
	finishing := base + "/slots/" + env.SlotIDs[0] + "/finishing"
	const transition = "envelopes:transition"

	status, _ := call(t, tc, fasthttp.MethodPost, base+"/send", transition, "")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))

	// Neither route without the scope.
	status, _ = call(t, tc, fasthttp.MethodPost, finishing, "envelopes:write", `{"jobId":"job-1"}`)
	qt.Check(t, qt.Equals(status, fasthttp.StatusForbidden))
	status, _ = call(t, tc, fasthttp.MethodDelete, finishing+"?jobId=job-1", "envelopes:write", "")
	qt.Check(t, qt.Equals(status, fasthttp.StatusForbidden))

	status, body := call(t, tc, fasthttp.MethodPost, finishing, transition, `{"jobId":"job-1","ttlSeconds":300}`)
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))
	var granted map[string]any
	qt.Assert(t, qt.IsNil(json.Unmarshal(body, &granted)))
	qt.Check(t, qt.Equals(granted["granted"], any(true)))
	qt.Check(t, qt.Not(qt.IsNil(granted["until"])))

	// The owner's cancel and a decline are refused and can be repeated.
	for _, path := range []string{base + "/cancel", base + "/slots/" + env.SlotIDs[0] + "/decline"} {
		status, body = call(t, tc, fasthttp.MethodPost, path, transition, "")
		qt.Check(t, qt.Equals(status, fasthttp.StatusConflict), qt.Commentf("%s", path))
		qt.Check(t, qt.StringContains(string(body), `"err:envelope:finishing"`))
		qt.Check(t, qt.StringContains(string(body), `A signature is being added. Try again in a moment.`))
	}
	status, body = call(t, tc, fasthttp.MethodGet, base, "envelopes:read", "")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))
	qt.Check(t, qt.StringContains(string(body), `"status":"sent"`))
	qt.Check(t, qt.Not(qt.StringContains(string(body), "finishing")))

	// A claim names its job.
	status, _ = call(t, tc, fasthttp.MethodPost, finishing, transition, `{}`)
	qt.Check(t, qt.Equals(status, fasthttp.StatusUnprocessableEntity))
	status, _ = call(t, tc, fasthttp.MethodDelete, finishing, transition, "")
	qt.Check(t, qt.Equals(status, fasthttp.StatusBadRequest))

	status, _ = call(t, tc, fasthttp.MethodDelete, finishing+"?jobId=job-1", transition, "")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusNoContent))
	status, _ = call(t, tc, fasthttp.MethodPost, base+"/cancel", transition, "")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))

	status, body = call(t, tc, fasthttp.MethodPost, finishing, transition, `{"jobId":"job-1"}`)
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))
	var refused map[string]any
	qt.Assert(t, qt.IsNil(json.Unmarshal(body, &refused)))
	qt.Check(t, qt.DeepEquals(refused, map[string]any{"granted": false, "reason": "cancelled"}))

	status, body = call(t, tc, fasthttp.MethodPost, base+"/slots/no-such-slot/finishing", transition, `{"jobId":"job-1"}`)
	qt.Check(t, qt.Equals(status, fasthttp.StatusNotFound))
	qt.Check(t, qt.StringContains(string(body), `"err:envelope:notFound"`))
}

// cancelWorld is an app whose lifecycle events are captured, with its store at hand, and
// one envelope of one signer that has been sent.
func cancelWorld(t *testing.T) (tc *azugo.TestClient, a *api.App, events *captureAudit, env createEnvelopeResponse) {
	t.Helper()
	events, rec := newCaptureAudit(t)
	a = api.TestApp(t)
	qt.Assert(t, qt.IsNil(Init(a)))
	a.SetDocuments(clients.NewDocuments(stubDoer{body: docMeta("doc-1", "svc:test-client", "hash-1")}, "http://document", "svc:document"))
	a.SetAudit(rec)
	app := azugo.NewTestApp(a.App)
	app.Start(t)
	t.Cleanup(app.Stop)
	tc = app.TestClient()

	env = createEnvelope(t, tc, `{"title":"one","documents":["doc-1"],"slots":[{"orderIndex":1}]}`)
	status, _ := call(t, tc, fasthttp.MethodPost, "/api/v1/envelopes/"+env.ID+"/send", "envelopes:transition", "")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))

	return tc, a, events, env
}

// stateOf is the envelope's status and version as its owner reads them.
func stateOf(t *testing.T, tc *azugo.TestClient, id string) transitionResponse {
	t.Helper()
	status, body := call(t, tc, fasthttp.MethodGet, "/api/v1/envelopes/"+id, "envelopes:read", "")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))
	var out struct {
		Envelope transitionResponse `json:"envelope"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal(body, &out)))

	return out.Envelope
}

func cancelledEvents(events *captureAudit) int {
	n := 0
	for _, e := range events.eventTypes() {
		if e == "envelope.cancelled" {
			n++
		}
	}

	return n
}

// The owner does what the refusal says and tries again in a moment. By then the last
// signature has landed: a completed envelope is not cancelled, and nor is one that was
// declined or has run out of time.
func TestAFinishedEnvelopeIsNotCancelled(t *testing.T) {
	const transition = "envelopes:transition"

	for name, finish := range map[string]func(*testing.T, *azugo.TestClient, *api.App, createEnvelopeResponse){
		"completed": func(t *testing.T, tc *azugo.TestClient, _ *api.App, env createEnvelopeResponse) {
			base := "/api/v1/envelopes/" + env.ID
			slot := base + "/slots/" + env.SlotIDs[0]
			status, _ := call(t, tc, fasthttp.MethodPost, slot+"/finishing", transition, `{"jobId":"job-1"}`)
			qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))
			status, _ = call(t, tc, fasthttp.MethodPost, base+"/cancel", transition, "")
			qt.Assert(t, qt.Equals(status, fasthttp.StatusConflict))
			status, body := call(t, tc, fasthttp.MethodPost, slot+"/signed", transition, `{"signatureId":"sig-1","signedDocRef":"d","jobId":"job-1"}`)
			qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
		},
		"declined": func(t *testing.T, tc *azugo.TestClient, _ *api.App, env createEnvelopeResponse) {
			status, body := call(t, tc, fasthttp.MethodPost, "/api/v1/envelopes/"+env.ID+"/slots/"+env.SlotIDs[0]+"/decline", transition, "")
			qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
		},
		"expired": func(t *testing.T, tc *azugo.TestClient, a *api.App, env createEnvelopeResponse) {
			_, err := a.Store().ApplyTransition(context.Background(), env.ID, "svc:test-client", "expired", stateOf(t, tc, env.ID).Version)
			qt.Assert(t, qt.IsNil(err))
		},
	} {
		t.Run(name, func(t *testing.T) {
			tc, a, events, env := cancelWorld(t)
			finish(t, tc, a, env)
			before := stateOf(t, tc, env.ID)
			qt.Assert(t, qt.Equals(before.Status, name))

			status, body := call(t, tc, fasthttp.MethodPost, "/api/v1/envelopes/"+env.ID+"/cancel", transition, "")

			qt.Check(t, qt.Equals(status, fasthttp.StatusConflict), qt.Commentf("%s", body))
			qt.Check(t, qt.StringContains(string(body), `"err:envelope:invalidState"`))
			qt.Check(t, qt.DeepEquals(stateOf(t, tc, env.ID), before))
			qt.Check(t, qt.Equals(cancelledEvents(events), 0))
		})
	}
}

// A caller whose first answer was lost cancels again: the same answer, and nothing is
// written or told a second time.
func TestACancelledEnvelopeAnswersARepeatedCancel(t *testing.T) {
	tc, _, events, env := cancelWorld(t)
	path := "/api/v1/envelopes/" + env.ID + "/cancel"

	status, first := call(t, tc, fasthttp.MethodPost, path, "envelopes:transition", "")
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK))
	status, second := call(t, tc, fasthttp.MethodPost, path, "envelopes:transition", "")

	qt.Check(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", second))
	qt.Check(t, qt.Equals(string(second), string(first)))
	qt.Check(t, qt.Equals(cancelledEvents(events), 1))
}
