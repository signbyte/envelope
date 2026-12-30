package envelope

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"azugo.io/azugo"
	"github.com/go-quicktest/qt"
	"github.com/valyala/fasthttp"

	"github.com/gmb-lib/go-authbyte/authclient"
	"github.com/gmb-lib/go-gdpr-audit/gdpr"
	"github.com/gmb-lib/go-platform-kit/broker"
	"github.com/gmb-lib/go-platform-kit/correlation"
)

// A record posted in a request reaches the sink under the request's correlation
// id, and a sink that does not answer is left when the audit client's time limit
// runs out.
func TestAccessRecordPostCarriesCorrelationIDAndTimeLimit(t *testing.T) {
	for name, hangs := range map[string]bool{"the sink answers": false, "the sink does not answer": true} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			received := make(chan string, 1)
			mux := http.NewServeMux()
			mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"access_token":"t","token_type":"DPoP","expires_in":300}`))
			})
			mux.HandleFunc("/v1/access-records", func(w http.ResponseWriter, r *http.Request) {
				received <- r.Header.Get("X-Correlation-ID")
				if hangs {
					select {
					case <-release:
					case <-time.After(10 * time.Second):
					}
				}
				w.WriteHeader(http.StatusCreated)
			})
			sink := httptest.NewServer(mux)
			defer sink.Close()
			defer close(release)

			ac, err := authclient.New(&authclient.Configuration{
				IssuerURL: sink.URL, ServiceClientID: "svc:test", ServiceClientSecret: "test",
			})
			qt.Assert(t, qt.IsNil(err))
			gc, err := gdpr.New(gdpr.Configuration{Timeout: 500 * time.Millisecond},
				newAccessAuditPoster(ac, sink.URL, "svc:access-audit", "access-audit:write"))
			qt.Assert(t, qt.IsNil(err))

			recorded := make(chan error, 1)
			app := azugo.NewTestApp()
			app.Use(correlation.Middleware())
			app.Get("/touch", func(ctx *azugo.Context) {
				recorded <- gc.RecordPrivileged(ctx, "test.read", gdpr.Access{
					Actor:        broker.Actor{ID: "svc:test", Type: "service"},
					DataSubjects: []string{"subject-ref"},
					Resource:     broker.Resource{Type: "document", ID: "1"},
					Operation:    broker.OpRead,
					LawfulBasis:  gdpr.BasisContract,
					Purpose:      "test",
				})
			})
			app.Start(t)
			defer app.Stop()

			tc := app.TestClient()
			start := time.Now()
			resp, err := tc.Get("/touch", tc.WithHeader("X-Correlation-ID", "corr-of-this-request"))
			qt.Assert(t, qt.IsNil(err))
			fasthttp.ReleaseResponse(resp)

			err = <-recorded
			qt.Check(t, qt.Equals(<-received, "corr-of-this-request"))
			if !hangs {
				qt.Check(t, qt.IsNil(err))

				return
			}
			qt.Check(t, qt.IsTrue(errors.Is(err, context.DeadlineExceeded)), qt.Commentf("%v", err))
			qt.Check(t, qt.IsTrue(time.Since(start) < 5*time.Second))
		})
	}
}
