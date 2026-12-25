package routes

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"
	"github.com/valyala/fasthttp"

	"github.com/signbyte/envelope/audit"
)

// Over the routes, on the access records as they are posted: an invited person is
// named by the keyed pseudonym of their code, or not at all without a key, and the
// code is nowhere in a record however the caller wrote it.
func TestAccessRecordsCarryNoIdentityCode(t *testing.T) {
	psn, err := audit.NewPseudonymizer([]byte(testPseudonymKey))
	qt.Assert(t, qt.IsNil(err))

	owner := "svc:test-client"
	cases := map[string]struct {
		psn      *audit.Pseudonymizer
		subjects []string
	}{
		"with a key":    {psn: psn, subjects: []string{owner, psn.Ref(testIDCodeLV(1))}},
		"without a key": {psn: nil, subjects: []string{owner}},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cap, rec := newCaptureAuditNaming(t, c.psn)
			app := appWithAudit(t, stubDoer{body: docMeta("doc-1", owner, "hash-1")}, rec)
			app.Start(t)
			defer app.Stop()
			tc := app.TestClient()

			env := createEnvelope(t, tc, `{"documents":["doc-1"],"slots":[{"orderIndex":1,"identityRef":"`+testIDCodeLVAsWritten(1)+`"}]}`)
			resp, err := tc.Post("/api/v1/envelopes/"+env.ID+"/send", nil, tc.WithHeader("X-Test-Scopes", "envelopes:transition"))
			qt.Assert(t, qt.IsNil(err))
			qt.Assert(t, qt.Equals(resp.StatusCode(), fasthttp.StatusOK))
			fasthttp.ReleaseResponse(resp)

			cap.mu.Lock()
			defer cap.mu.Unlock()
			qt.Assert(t, qt.HasLen(cap.records, 2)) // create and send
			for _, r := range cap.records {
				qt.Check(t, qt.DeepEquals(r.DataSubjects, c.subjects))

				raw, err := json.Marshal(r)
				qt.Assert(t, qt.IsNil(err))
				qt.Check(t, qt.IsFalse(strings.Contains(string(raw), strings.Repeat("1", 11))), qt.Commentf("%s", raw))
				qt.Check(t, qt.IsFalse(strings.Contains(string(raw), "PNOLV")), qt.Commentf("%s", raw))
			}
		})
	}
}
