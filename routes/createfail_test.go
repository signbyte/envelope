package routes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"

	api "github.com/signbyte/envelope"
	"github.com/signbyte/envelope/audit"
	"github.com/signbyte/envelope/clients"
	"github.com/signbyte/envelope/store"

	"azugo.io/azugo"
	"github.com/gmb-lib/go-authbyte/authclient"
	"github.com/go-quicktest/qt"
	"github.com/valyala/fasthttp"
)

// ownedDoer stands in for a document service holding one document of the caller's,
// doc-1: any other id is not found, as somebody else's document is. It keeps the
// calls made with the service's own identity.
type ownedDoer struct {
	mu    sync.Mutex
	calls []string
}

func (d *ownedDoer) DoServiceOnBehalf(_ context.Context, _, _, _, _, _, fullURL string, _ http.Header, _ []byte) (*authclient.BackgroundResponse, error) {
	if path.Base(fullURL) != "doc-1" {
		return &authclient.BackgroundResponse{StatusCode: http.StatusNotFound, Body: []byte(`{"code":"err:document:notFound","status":404}`)}, nil
	}

	return &authclient.BackgroundResponse{StatusCode: http.StatusOK, Body: docMeta("doc-1", "svc:test-client", "hash-1")}, nil
}

func (d *ownedDoer) DoService(_ context.Context, _, _, method, fullURL string, _ http.Header, body []byte) (*authclient.BackgroundResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, strings.TrimPrefix(fullURL, "http://document")+" "+string(body))

	if method == http.MethodGet {
		return &authclient.BackgroundResponse{StatusCode: http.StatusOK, Body: []byte(`{"retentionUntil":"2031-01-01T00:00:00Z","liveRows":1}`)}, nil
	}

	return &authclient.BackgroundResponse{StatusCode: http.StatusOK}, nil
}

func (d *ownedDoer) made(call string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	return slices.Contains(d.calls, call)
}

// refusingStore cannot apply a transition. It notes that one was asked for, under a
// context with a deadline of its own.
type refusingStore struct {
	store.Store

	bounded bool
}

func (s *refusingStore) ApplyTransition(ctx context.Context, _, _, _ string, _ int) (*store.Transition, error) {
	_, s.bounded = ctx.Deadline()

	return nil, errors.New("store unavailable")
}

func failingCreateApp(t testing.TB, doer clients.Doer, rec *audit.Recorder, wrap func(store.Store) store.Store) *azugo.TestApp {
	app := api.TestApp(t)
	if wrap != nil {
		app.SetStore(wrap(app.Store()))
	}
	qt.Assert(t, qt.IsNil(Init(app)))
	app.SetDocuments(clients.NewDocuments(doer, "http://document", "svc:document"))
	app.SetAudit(rec)

	return azugo.NewTestApp(app.App)
}

// refusedCreate posts a create that is expected to fail and returns the status and body.
func refusedCreate(t *testing.T, tc *azugo.TestClient, body string) (int, string) {
	t.Helper()
	resp, err := tc.Post("/api/v1/envelopes", []byte(body),
		tc.WithHeader("X-Test-Scopes", "envelopes:write"),
		tc.WithHeader("Authorization", authToken))
	qt.Assert(t, qt.IsNil(err))
	defer fasthttp.ReleaseResponse(resp)

	return resp.StatusCode(), string(resp.Body())
}

// statuses returns the status of every envelope the caller lists.
func statuses(t *testing.T, tc *azugo.TestClient) []string {
	t.Helper()
	resp, err := tc.Get("/api/v1/envelopes", tc.WithHeader("X-Test-Scopes", "envelopes:read"))
	qt.Assert(t, qt.IsNil(err))
	defer fasthttp.ReleaseResponse(resp)
	var out listResponse
	qt.Assert(t, qt.IsNil(json.Unmarshal(resp.Body(), &out)))

	got := []string{}
	for _, e := range out.Envelopes {
		got = append(got, e.Status)
	}

	return got
}

// A create that fails after the draft was made leaves it cancelled, records how long
// it is kept, answers the refusal itself and announces nothing. Nothing is released
// for a document already on it: the draft was never sent, so it holds none.
func TestFailedCreateCancelsItsDraft(t *testing.T) {
	cases := map[string]struct {
		body   string
		status int
		code   string
	}{
		"the second document is somebody else's": {
			body:   `{"documents":["doc-1","doc-2"],"slots":[{"orderIndex":1}]}`,
			status: fasthttp.StatusNotFound,
			code:   "err:document:notFound",
		},
		"a signer slot over the limit": {
			body:   `{"documents":["doc-1"],"slots":[{"orderIndex":1},{"orderIndex":2},{"orderIndex":3}]}`,
			status: fasthttp.StatusUnprocessableEntity,
			code:   "err:envelope:slotLimit",
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cap, rec := newCaptureAudit(t)
			doer := &ownedDoer{}
			app := failingCreateApp(t, doer, rec, nil)
			app.Start(t)
			defer app.Stop()
			tc := app.TestClient()

			status, body := refusedCreate(t, tc, c.body)
			qt.Check(t, qt.Equals(status, c.status))
			qt.Check(t, qt.IsTrue(strings.Contains(body, c.code)), qt.Commentf("%s", body))

			qt.Check(t, qt.DeepEquals(statuses(t, tc), []string{"cancelled"}))
			qt.Check(t, qt.IsFalse(slices.ContainsFunc(doer.calls, func(call string) bool {
				return strings.Contains(call, "/signing-release")
			})))
			qt.Check(t, qt.IsTrue(doer.made("/api/v1/documents/doc-1/retention ")))

			qt.Check(t, qt.HasLen(cap.eventTypes(), 0))
			qt.Check(t, qt.HasLen(cap.recordTypes(), 0))
		})
	}
}

// When the draft cannot be cancelled the caller still gets the error that failed
// the create.
func TestFailedCreateKeepsItsErrorWhenCancellingFails(t *testing.T) {
	_, rec := newCaptureAudit(t)
	refusing := &refusingStore{}
	app := failingCreateApp(t, &ownedDoer{}, rec, func(s store.Store) store.Store {
		refusing.Store = s

		return refusing
	})
	app.Start(t)
	defer app.Stop()
	tc := app.TestClient()

	status, body := refusedCreate(t, tc, `{"documents":["doc-2"]}`)
	qt.Check(t, qt.Equals(status, fasthttp.StatusNotFound))
	qt.Check(t, qt.IsTrue(strings.Contains(body, "err:document:notFound")), qt.Commentf("%s", body))

	qt.Check(t, qt.IsTrue(refusing.bounded))
	qt.Check(t, qt.DeepEquals(statuses(t, tc), []string{"draft"}))
}
