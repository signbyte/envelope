package envelope

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gmb-lib/go-authbyte/authclient"
	"github.com/gmb-lib/go-platform-kit/broker"
)

// accessAuditPoster delivers one personal-data-access record to the access-audit
// service, authenticated as this service with a DPoP-bound service token.
type accessAuditPoster struct {
	auth     *authclient.Client
	url      string
	audience string
	scope    string
}

// newAccessAuditPoster builds a poster targeting baseURL's access-records endpoint.
func newAccessAuditPoster(ac *authclient.Client, baseURL, audience, scope string) *accessAuditPoster {
	return &accessAuditPoster{
		auth:     ac,
		url:      strings.TrimSuffix(baseURL, "/") + "/v1/access-records",
		audience: audience,
		scope:    scope,
	}
}

// Post delivers rec. A non-nil error means the record was NOT persisted (the audit
// client then buffers a routine record for retry, or fails a privileged one).
//
// It is always given a plain context, from a request or from the background
// drainer alike. That context holds the audit client's time limit and, for a
// record posted in a request, the request's correlation id; DoService keeps to
// the one and sends the other.
func (p *accessAuditPoster) Post(ctx context.Context, rec *broker.Envelope) error {
	body, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	resp, err := p.auth.DoService(ctx, p.audience, p.scope, http.MethodPost, p.url, nil, body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("access-audit: POST %s returned %d", p.url, resp.StatusCode)
	}

	return nil
}
