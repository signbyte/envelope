package clients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Documents is the client for the document service — the platform's owner of
// document bytes and canonical hashes. The envelope service reads only metadata
// (byte-free) to validate a reference and pin its content hash; the bytes
// themselves never transit the envelope service.
type Documents struct {
	doer     Doer
	baseURL  string
	audience string
}

// NewDocuments builds a document-service client over the given outbound doer.
func NewDocuments(d Doer, baseURL, audience string) *Documents {
	return &Documents{doer: d, baseURL: strings.TrimRight(baseURL, "/"), audience: audience}
}

const (
	scopeDocRead  = "documents:read"
	scopeDocGrant = "documents:grant"
)

// grantACLRequest is the body of the document-store chain-ACL grant route.
type grantACLRequest struct {
	Serial string `json:"serial"`
}

// Meta is the document-metadata projection the envelope service needs: the owner
// (to confirm the reference belongs to the signing user) and the content hash (to
// pin at attach as the "same document" invariant).
type Meta struct {
	ID          string `json:"id"`
	Owner       string `json:"owner"`
	ContentHash string `json:"contentHash"`
}

// Validate fetches a document's metadata on behalf of the signing user and
// confirms the reference is usable: the document service owner-filters on the user
// subject, so a document the user does not own returns not-found there (mapped to
// an HTTP error by the caller). It returns the metadata, including the content hash
// to pin. Acts on behalf of the signing user; fails closed without a subject token.
func (c *Documents) Validate(ctx context.Context, id string, obo OnBehalf) (*Meta, error) {
	url := fmt.Sprintf("%s/api/v1/documents/%s", c.baseURL, id)

	var out Meta
	if err := doJSONOnBehalf(ctx, c.doer, "document", c.audience, scopeDocRead, http.MethodGet, url, obo, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// GrantChainACL grants an invited participant standing access (read + co-sign) to
// the chain of the given document. Unlike the on-behalf reads, this is a SERVICE
// call with the envelope's OWN identity (documents:grant) — the envelope is the
// sharing authority that populates the document ACL at send. Idempotent: a
// re-send re-grants without error.
func (c *Documents) GrantChainACL(ctx context.Context, documentID, serial string) error {
	url := fmt.Sprintf("%s/api/v1/documents/%s/acl", c.baseURL, documentID)

	body, err := json.Marshal(grantACLRequest{Serial: serial})
	if err != nil {
		return fmt.Errorf("document: marshal grant: %w", err)
	}
	hdr := http.Header{}
	hdr.Set("Content-Type", "application/json")

	resp, err := c.doer.DoService(ctx, c.audience, scopeDocGrant, http.MethodPost, url, hdr, body)
	if err != nil {
		return fmt.Errorf("document: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HTTPError{Service: "document", StatusCode: resp.StatusCode, Body: string(resp.Body)}
	}

	return nil
}

// ChainRetention reads when the document's chain stops being downloadable. The
// envelope keeps its own record only as long as that download exists, and cannot
// work the instant out for itself: retention rolls forward every time a signature
// lands, so a value read at attach is already a lower bound by the time the workflow
// ends. Read at the terminal transition — the last moment retention can move — with
// the same service identity and grant scope as the rest of the chain administration.
//
// A zero instant with no live rows means the chain holds nothing any more: there is
// no download left to outlive.
func (c *Documents) ChainRetention(ctx context.Context, documentID string) (time.Time, int, error) {
	url := fmt.Sprintf("%s/api/v1/documents/%s/retention", c.baseURL, documentID)

	resp, err := c.doer.DoService(ctx, c.audience, scopeDocGrant, http.MethodGet, url, http.Header{}, nil)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("document: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return time.Time{}, 0, &HTTPError{Service: "document", StatusCode: resp.StatusCode, Body: string(resp.Body)}
	}

	var out struct {
		RetentionUntil time.Time `json:"retentionUntil"`
		LiveRows       int       `json:"liveRows"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return time.Time{}, 0, fmt.Errorf("document: decode retention: %w", err)
	}

	return out.RetentionUntil.UTC(), out.LiveRows, nil
}

// CodeInAnotherSigning is the document service's refusal of a hold: the document is
// out in another signing.
const CodeInAnotherSigning = "err:document:inAnotherSigning"

// InAnotherSigning is the refusal of a hold: the document is out in another signing.
// It says which signing has it and since when, so that the caller can find out
// whether that signing is still going on. Holder is empty when nobody is named, and
// HeldAt is zero when the service did not say, or said it unreadably.
//
// The holder is kept out of the error's own text, which ends up in logs.
type InAnotherSigning struct {
	Holder string
	HeldAt time.Time
}

func (e *InAnotherSigning) Error() string {
	return "document: the document is out in another signing"
}

// HoldForSigning takes the hold on the given document's chain for one signing,
// named by holder (the envelope id). A chain has one holder at a time: while another
// signing has it the answer is *InAnotherSigning. With freeze the signed result
// cannot be downloaded until the hold is released; without it the download stays as
// it is. The same holder asking again succeeds. Same service identity + grant scope
// as the ACL administration.
func (c *Documents) HoldForSigning(ctx context.Context, documentID, holder string, freeze bool) error {
	url := fmt.Sprintf("%s/api/v1/documents/%s/signing-hold", c.baseURL, documentID)

	err := c.postService(ctx, url, map[string]any{"holder": holder, "freeze": freeze})

	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusConflict {
		return err
	}
	var refusal struct {
		Code   string `json:"code"`
		Holder string `json:"holder"`
		HeldAt string `json:"heldAt"`
	}
	// A member of the wrong type leaves that member empty, which reads as not said.
	_ = json.Unmarshal([]byte(httpErr.Body), &refusal)
	if refusal.Code != CodeInAnotherSigning {
		return err
	}
	heldAt, parseErr := time.Parse(time.RFC3339, refusal.HeldAt)
	if parseErr != nil {
		heldAt = time.Time{}
	}

	return &InAnotherSigning{Holder: refusal.Holder, HeldAt: heldAt}
}

// ReleaseFromSigning gives up the holder's hold on the document's chain and lifts
// its download freeze. A chain held by another signing is left as it is, which is a
// success. A freeze that names no holder is lifted only with unnamed. Idempotent.
func (c *Documents) ReleaseFromSigning(ctx context.Context, documentID, holder string, unnamed bool) error {
	url := fmt.Sprintf("%s/api/v1/documents/%s/signing-release", c.baseURL, documentID)

	return c.postService(ctx, url, map[string]any{"holder": holder, "unnamed": unnamed})
}

// ReleaseLeftOver gives up the hold that a refusal named, in its holder's name, and
// that hold alone: when its holder has taken the document again since, nothing changes.
func (c *Documents) ReleaseLeftOver(ctx context.Context, documentID string, hold *InAnotherSigning) error {
	url := fmt.Sprintf("%s/api/v1/documents/%s/signing-release", c.baseURL, documentID)

	in := map[string]any{"holder": hold.Holder, "unnamed": false}
	if !hold.HeldAt.IsZero() {
		in["heldAt"] = hold.HeldAt.Format(time.RFC3339Nano)
	}

	return c.postService(ctx, url, in)
}

// postService posts a JSON body with the service's own identity and grant scope.
func (c *Documents) postService(ctx context.Context, url string, in map[string]any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("document: marshal request: %w", err)
	}
	hdr := http.Header{}
	hdr.Set("Content-Type", "application/json")

	resp, err := c.doer.DoService(ctx, c.audience, scopeDocGrant, http.MethodPost, url, hdr, body)
	if err != nil {
		return fmt.Errorf("document: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HTTPError{Service: "document", StatusCode: resp.StatusCode, Body: string(resp.Body)}
	}

	return nil
}
