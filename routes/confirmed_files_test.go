package routes

import (
	"encoding/json"
	"strings"
	"testing"

	"azugo.io/azugo"
	"github.com/go-quicktest/qt"
	"github.com/valyala/fasthttp"
)

// The files a signer confirmed are recorded with the slot's signing job, every
// read of the slot answers them, a later job without any keeps none of them, and
// a list that is not one of names is refused with nothing written.
func TestConfirmedFilesOfASlotJob(t *testing.T) {
	app := appWithDocs(t, stubDoer{body: docMeta("doc-1", "owner-a", "hash-1")})
	app.Start(t)
	defer app.Stop()

	coSerial := testIDCodeLV(1)
	tc := app.TestClient()
	asOwner := []azugo.TestClientOption{
		tc.WithHeader("X-Test-Scopes", "envelopes:write,envelopes:transition,envelopes:read"),
		tc.WithHeader("X-Test-Sub", "owner-a"),
		tc.WithHeader("Authorization", authToken),
	}
	asCoSigner := []azugo.TestClientOption{
		tc.WithHeader("X-Test-Scopes", "envelopes:read"),
		tc.WithHeader("X-Test-Sub", "user-b"),
		tc.WithHeader("X-Test-Serial", coSerial),
	}

	resp, err := tc.Post("/api/v1/envelopes",
		[]byte(`{"title":"contract","documents":["doc-1"],"slots":[{"orderIndex":1},{"orderIndex":2,"identityRef":"`+coSerial+`"}]}`),
		asOwner...)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.Equals(resp.StatusCode(), fasthttp.StatusCreated))
	var env createEnvelopeResponse
	qt.Assert(t, qt.IsNil(json.Unmarshal(resp.Body(), &env)))
	fasthttp.ReleaseResponse(resp)

	resp, err = tc.Post("/api/v1/envelopes/"+env.ID+"/send", nil, asOwner...)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.Equals(resp.StatusCode(), fasthttp.StatusOK))
	fasthttp.ReleaseResponse(resp)

	setJob := func(body string) (int, string) {
		resp, err := tc.Post("/api/v1/envelopes/"+env.ID+"/slots/"+env.SlotIDs[1]+"/job", []byte(body), asOwner...)
		qt.Assert(t, qt.IsNil(err))
		defer fasthttp.ReleaseResponse(resp)

		return resp.StatusCode(), string(resp.Body())
	}
	// read answers the co-signer's slot as the envelope view and the signer inbox give it.
	read := func() (slot slotView, task signingTaskView, body string) {
		resp, err := tc.Get("/api/v1/envelopes/"+env.ID, asOwner...)
		qt.Assert(t, qt.IsNil(err))
		qt.Assert(t, qt.Equals(resp.StatusCode(), fasthttp.StatusOK))
		var view envelopeView
		qt.Assert(t, qt.IsNil(json.Unmarshal(resp.Body(), &view)))
		body = string(resp.Body())
		fasthttp.ReleaseResponse(resp)

		resp, err = tc.Get("/api/v1/signing-tasks", asCoSigner...)
		qt.Assert(t, qt.IsNil(err))
		qt.Assert(t, qt.Equals(resp.StatusCode(), fasthttp.StatusOK))
		var inbox signingTasksResponse
		qt.Assert(t, qt.IsNil(json.Unmarshal(resp.Body(), &inbox)))
		body += string(resp.Body())
		fasthttp.ReleaseResponse(resp)
		qt.Assert(t, qt.Equals(len(inbox.Tasks), 1))
		// The owner's own slot confirmed nothing.
		qt.Assert(t, qt.IsNil(view.Slots[0].ConfirmedFiles))

		return view.Slots[1], inbox.Tasks[0], body
	}

	names := []string{"annex.pdf", strings.Repeat("ā", 1024)}
	withNames, err := json.Marshal(map[string]any{"jobId": "job-1", "confirmedFiles": names})
	qt.Assert(t, qt.IsNil(err))
	status, body := setJob(string(withNames))
	qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))

	slot, task, _ := read()
	qt.Assert(t, qt.DeepEquals(slot.ConfirmedFiles, names))
	qt.Assert(t, qt.DeepEquals(task.ConfirmedFiles, names))

	// A list the rules refuse answers 422; a value that is not a list of strings
	// does not decode and answers 400.
	refused := map[string]struct {
		list   string
		status int
		code   string
	}{
		"an empty name":     {`["annex.pdf",""]`, fasthttp.StatusUnprocessableEntity, "err:request:unprocessable"},
		"a null name":       {`[null]`, fasthttp.StatusUnprocessableEntity, "err:request:unprocessable"},
		"a name too long":   {`["` + strings.Repeat("a", 1025) + `"]`, fasthttp.StatusUnprocessableEntity, "err:request:unprocessable"},
		"too many names":    {`[` + strings.Repeat(`"a",`, 1000) + `"a"]`, fasthttp.StatusUnprocessableEntity, "err:request:unprocessable"},
		"not a list":        {`"annex.pdf"`, fasthttp.StatusBadRequest, "err:request:invalid"},
		"a list of numbers": {`[1]`, fasthttp.StatusBadRequest, "err:request:invalid"},
	}
	for what, want := range refused {
		status, body := setJob(`{"jobId":"job-2","confirmedFiles":` + want.list + `}`)
		qt.Check(t, qt.Equals(status, want.status), qt.Commentf("%s: %s", what, body))
		qt.Check(t, qt.StringContains(body, `"code":"`+want.code+`"`), qt.Commentf("%s", what))

		slot, _, _ := read()
		qt.Check(t, qt.Equals(slot.JobID, "job-1"), qt.Commentf("%s", what))
		qt.Check(t, qt.DeepEquals(slot.ConfirmedFiles, names), qt.Commentf("%s", what))
	}

	// A new job with nothing to confirm, left out or empty: the old answer is gone.
	for _, later := range []string{`{"jobId":"job-3"}`, `{"jobId":"job-3","confirmedFiles":[]}`} {
		status, body := setJob(string(withNames))
		qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))
		status, body = setJob(later)
		qt.Assert(t, qt.Equals(status, fasthttp.StatusOK), qt.Commentf("%s", body))

		slot, task, answers := read()
		qt.Check(t, qt.Equals(slot.JobID, "job-3"))
		qt.Check(t, qt.IsNil(slot.ConfirmedFiles))
		qt.Check(t, qt.IsNil(task.ConfirmedFiles))
		qt.Check(t, qt.Not(qt.StringContains(answers, "confirmedFiles")))
	}
}
