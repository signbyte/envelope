# Changelog

Notable changes to this service, newest first, per release. This file is written for whoever
runs the service or integrates against it.

## v0.8.0

**Deploy the database release of the same change first, then this service.** Nothing to set. A caller that sends no
`confirmedFiles` is served as before.

### Added

- **The files a signer confirmed.** `POST /api/v1/envelopes/{id}/slots/{slot}/job` takes an optional `confirmedFiles`:
  the names of the files not signed by everybody that the signer confirmed before signing, at most 1000 of 1 to 1024
  characters (`422` otherwise). The slot in the envelope view and in the signer inbox carries `confirmedFiles`, left out
  when there is none; a new signing job replaces it.

### Changed

- **Only access tokens typed `at+jwt` are taken**; any other type gets `401`. A signing key set that cannot be fetched
  answers `503`, where it answered `401`. **Check** that your authorization server types its access tokens so.
- **go-authbyte v0.58.0** (was v0.54.0), **go-gdpr-audit v1.6.0** and **go-sec-events v1.6.0** (both were v1.5.0),
  **pgx v5.14.1** (was v5.13.0). An access record given while the service stops, or kept in
  `ACCESS_AUDIT_OUTBOX_DIR` through a power cut, is no longer lost.

## v0.7.0

**Deploy in this order: the database release of the same change, this service, the signing orchestrator, the web
application.** The orchestrator that goes with this version cannot store a signature on an older envelope service.

### Added

- **The claim before a signature is stored.** `POST /api/v1/envelopes/{id}/slots/{slot}/finishing`
  `{"jobId","ttlSeconds"}` answers `200 {"granted":true,"until"}` or `200 {"granted":false,"reason"}` (`cancelled`,
  `declined`, `expired`, `slot_signed`, `not_open`, `busy`), and `DELETE …/finishing?jobId=` gives the claim back with
  `204`. Both need `envelopes:transition`, which the signing service already holds.

### Changed

- **A cancelled signing stays cancelled.** While a claim lives, a cancel, a decline and a return to draft answer
  `409 err:envelope:finishing` ("A signature is being added. Try again in a moment.") and can be repeated, and the
  expiry sweep leaves the envelope for its next pass. A signature reported on a cancelled, declined or expired envelope
  is recorded on its slot and no longer turns the envelope into a completed one.
- **Only an envelope that has not ended is cancelled.** `POST /api/v1/envelopes/{id}/cancel` on a completed, declined or
  expired envelope answers `409 err:envelope:invalidState`; it used to mark it cancelled, so a cancel pressed again
  after the last signature landed cancelled a completed envelope. On an envelope that is cancelled already it answers
  `200` as before, without writing or announcing anything a second time; so a cancel whose event was lost when the
  service stopped at that moment is not announced by repeating it.
- **go-platform-kit v1.20.0.** The start waits up to 30 seconds for a file named by a `<NAME>_FILE` variable to exist
  and hold something; `SECRET_FILE_WAIT` changes the wait and `0` turns it off. A file that never comes still stops
  the start where it did, half a minute later.
  The image’s `health` command never waits.
- **With it, what go-platform-kit v1.19.0 brought:** the request log carries a request’s path without its query, and
  a referrer without its query and fragment; a request the server refuses before routing it is no longer written with
  its raw bytes. **Logs already written may still hold them:** look for `error when reading request headers` and
  `contents:`, remove those lines or restrict who reads them, and treat tokens and cookies found there as exposed.
  A dashboard or search that reads a query from the request log finds nothing.

## v0.6.1

### Changed

- **One document, one signing at a time.** `POST /api/v1/envelopes/{id}/send` answers `409 err:document:inAnotherSigning`
  when a document of the envelope is out in another one; the envelope stays a draft. Ending one envelope no longer
  unlocks a document that another still holds. **Deploy the document service that has the `signing-hold` and
  `signing-release` routes, and the database release of the same change, before this version.**
  A hold that an envelope left behind (it has ended, no longer exists, or has stayed a draft for ten minutes) is
  released at the next send of the document, and a warning names both envelope ids.
  Going back to an older version: what it finishes opens as before, but a document that was held at that moment keeps
  its holder, so it cannot be bundled or edited (`409 err:document:outForSigning`) until this version is back and
  releases it as left over.
  **Before you upgrade,** lift the download freeze of every document that no open envelope covers
  (`POST /api/v1/documents/{id}/result-freeze` with `{"frozen": false}`): an older version leaves one when a send fails
  after it, and this version takes such a freeze for a signing that is still out and refuses the document.
- **An envelope whose documents could not be released is tried again** on every sweep, and is not retired until it is.
  A `404` from the document service counts as "no such document" only with the code `err:document:notFound`; any
  other is a failure, answered `502` where a request is waiting.
- **A draft deleted as abandoned gives back** any hold it still had on its documents.
- **Access records no longer carry identity codes.** An invited person is named by a keyed pseudonym. Set
  `AUDIT_SUBJECT_PSEUDONYM_KEY` (or `_FILE`), the same value as for the other services that name people; without it the
  records name no invited person. A `_FILE` that is missing or empty stops the start. Records already posted or
  waiting in the outbox keep what they held.
- **go-gdpr-audit v1.5.0.** A record of access to personal data is no longer given up while the access audit is away: it
  is sent again after a wait that grows to 5 minutes, without a maximum. One that the access audit refuses as invalid is
  set aside and logged once.
- **go-platform-kit v1.18.0.** In a logged address the values of `state`, `code`, `nonce`, `ticket`, tokens and other
  sign-in parameters read `[REDACTED]`; their names stay.
  A request's trace no longer carries the caller's address; the request log keeps it (`source.ip`).

### Fixed

- **A create that fails no longer leaves a draft behind.** `POST /api/v1/envelopes` makes the envelope before it
  attaches the documents and adds the slots, and a refusal there (a document that is not the caller's, a slot over the
  limit) left a draft whose id the caller was never told. That draft is now cancelled; the caller gets the same error as
  before. No lifecycle event is published for it. The caller's listing shows it as `cancelled`. Nothing to do.
- **An envelope that ends opens every document it held, also when one document's retention cannot be read.** The first
  such failure used to leave the download freeze on the documents after it until the repair pass. Nothing to do.
- **A further signing round that expires lets its documents go.** It kept the retention date of the round before and
  was passed over by the repair pass. Needs the database release of the same change.

## v0.6.0

### Changed

- **go-authbyte v0.50.0** (was v0.46.0): the proof check honours `X-Forwarded-Proto` and `X-Forwarded-Host` only from a proxy the service trusts (`REVERSE_PROXY_TRUSTED_IPS`, judged on the connection's own peer). A deployment behind a TLS-ending proxy must list that proxy there, or bound calls are refused with `invalid_dpop_proof`. golang.org/x/net v0.65.0 and golang.org/x/crypto v0.62.0. Built with Go 1.27.5.
- **Azugo v0.53.2** (was v0.50.2), with go-platform-kit v1.16.0 and go-authbyte v0.54.0. Behind a proxy, forwarded
  values (`X-Forwarded-For`, `-Host`, `-Proto`) are taken from the nearest `REVERSE_PROXY_LIMIT` proxies only
  (default 1): a deployment with more than one proxy in front must set it, and `0` now means none (it meant no limit).
  A proxy listed by address in `REVERSE_PROXY_TRUSTED_IPS` stays trusted after the client's address is read.
- **The trace span of an outgoing call is named by its method alone** (`GET`, was `HTTP GET`): a filter or dashboard
  that names the old form needs the new one.
- A request line that carries a fragment (`/path#part`) is refused with `400` before any handler runs.

## v0.5.0

### Changed

- **The service now runs on Go 1.27.4 and azugo v0.50.2**, with go-authbyte v0.46.0, go-gdpr-audit v1.2.0,
  go-platform-kit v1.13.0 and go-sec-events v1.3.0. Nothing about the configuration or the database changes.
- **Request bodies are held to the framework's limit:** a body over 4 MiB answers 413. That is the default; set
  `SERVER_MAX_REQUEST_BODY_SIZE` to change it. Envelope requests carry document references, not document content,
  so no route needs more.

## v0.4.1

A security release. A token exchanged on a caller's behalf is no longer reused for a different token of the same
person, and **the service now builds with Go 1.27.3**. The database connection string can now be read from a file;
nothing about the API or the database changes.

### Added

- **`ENVELOPE_STORE_DSN_FILE`.** The database connection string carries the role's password, so it can now be
  read from a file (for example one a secrets agent writes), as `SERVICE_CLIENT_SECRET` already can.
  `ENVELOPE_STORE_DSN`, when set, still wins, so an existing deployment changes nothing. If the file is named but
  missing or empty, the service refuses to start instead of falling back to the non-durable in-memory store.
- **A signer slot may name the `legacyEid` flow** (`"flow":"legacyEid"`): the eID card signed in the person's
  browser through the eParaksts provider's own plugin rather than Web eID. It needs the database's matching
  migration.

### Security

- **The authentication library moves to `go-authbyte` v0.31.1.** It caches a token exchanged on a caller's behalf
  under the caller's own token, not under the person alone, and stops reusing it once that token has expired.
  Before, a person whose token was renewed with different claims (another organisation, a stronger sign-in) could
  have this service's onward calls carried for a few minutes by the token exchanged for the earlier one. Nothing to
  configure; one more exchange per renewed token.
- **Go 1.27.3** (was 1.27.2), in `go.mod` and as the image's default build toolchain (`ARG GO_VERSION` in the
  `Dockerfile`). Go 1.27.3 fixes GO-2026-6809 in `crypto/x509`, which code making TLS calls reaches. **Rebuild the
  image to pick the fix up.**
- **Access records and correlation ids keep their own request's values** (`go-gdpr-audit` v1.1.8, `go-platform-kit`
  v1.11.6). An access record queued while the access audit was unreachable, and the correlation id carried on
  traces, audit records and background calls, could name another request's envelope, person or id. Both libraries
  now keep copies of their own.

### Fixed

- **Development only, without a store DSN:** the in-memory store keeps its own copy of the envelope id it files a
  document or a signer slot under. It kept the id as read from the request path, which shares a buffer the server
  reuses for the next request, so a document or a slot added there could drop off its envelope.

### Changed

- **Libraries:** azugo → v0.40.2, go-authbyte → v0.32.0, go-gdpr-audit → v1.1.8, go-platform-kit → v1.11.6,
  go-sec-events → v1.2.3,
  `fasthttp` → v1.77.0, `valkey-go` → v1.0.79, `go-jose` → v4.1.6, plus their indirect modules.

## v0.4.0

### Changed — a signer slot names the CSC flow by how the card is read

A slot's `flow` accepts `cscEidScan` and `cscEidPlugin` in place of `csc`, which is now refused. Slots
already stored with `csc` are read back as they are.

```http
POST /api/v1/envelopes
{ "title": "…", "slots": [ { "orderIndex": 1, "flow": "cscEidPlugin" } ] }
```

Needs the database migration that knows the two names (the platform database's 2026-09-28 entry).

### Changed — the service builds with Go 1.27.2, on its libraries' Go 1.27.2 releases

A security change. Nothing about the API, the configuration or the database moves with it.

- **Go 1.27.2** (was 1.27.0), both in `go.mod` and as the image's default build toolchain
  (`ARG GO_VERSION` in the `Dockerfile`). Go 1.27.2 and `golang.org/x/net` v0.60.0 fix
  vulnerabilities that this service's code reaches under 1.27.0: `govulncheck` found nine it calls,
  GO-2026-6603, -6605, -6607, -6608, -6610, -6611, -6612, -6613 and -6617, in `net/http`,
  `crypto/tls`, `net/textproto` and `golang.org/x/net`. Under the new set it finds none. **Rebuild
  the image to pick the fixes up**; an image built before this change still carries them.
- **Libraries:** `go-authbyte` → v0.29.1 (from v0.23.1), `go-platform-kit` → v1.11.4,
  `go-sec-events` → v1.2.2, `go-gdpr-audit` → v1.1.6, azugo → v0.40.0, `fasthttp` → v1.75.0, plus 41
  indirect modules with them. The go-authbyte releases in between add features this service does not
  use, with one visible change: when the authorization server refuses a token request, the error no
  longer repeats the server's answer, so a log line built from that error stops carrying it (the
  message is now `the token call responded <status>`). None of azugo v0.40.0's behaviour changes
  reaches this service: it sets no cookies, issues no redirects after a non-GET request, makes no
  outbound calls through azugo's HTTP client and implements no azugo cache.

### Notes

- The image build now caches Go modules and compiled packages between builds. The binary is built by
  the same command with the same flags; only the build's layer order and caches changed.
- CI's linter moved to golangci-lint v2.14.0. The earlier release cannot read Go 1.27.2's compiled
  standard library and stops before linting anything.
- The gate is green on Go 1.27.2: `go mod verify`, `go mod tidy -diff`, build, vet, `gofmt`,
  golangci-lint v2.14.0, `go test -race` with **0 races**; `govulncheck` reports **no
  vulnerabilities found**.

## v0.3.1

### Changed — the metrics endpoint no longer offers OpenMetrics

A scraper that asked for the OpenMetrics format by sending `Accept: application/openmetrics-text`
used to be answered in it, with the `# EOF` terminator that format requires. This service now
answers in the Prometheus text format whatever the scraper asks for, and writes no `# EOF`:

```http
GET /metrics
Accept: application/openmetrics-text

200 OK
Content-Type: text/plain; version=0.0.4; charset=utf-8
```

**The metric names, labels and values are unchanged**, so Prometheus — and anything else that
accepts the plain-text exposition format — needs nothing done. Two setups need a look: a scrape
configuration that *requires* the OpenMetrics content type, and a check that reads a missing
`# EOF` as a truncated scrape. Both need their expectation relaxed.

The endpoint itself is unchanged otherwise: still `/metrics` (or `METRICS_PATH`), still enabled by
default, and still answered only for trusted addresses (`METRICS_TRUSTED_IPS`, `127.0.0.1` by
default) — so if nothing scrapes this service, there is nothing to do. The change arrives from the
web framework this service is built on rather than from a change of its own, carried in with the
shared libraries below.

### Changed — a signer slot's identity code is stored in one spelling, and a bare code is refused

An `identityRef` on a slot is now **rewritten to one canonical spelling** before it is stored: the
identity type, the country, a hyphen, and the national code with its separators removed. The
authenticated caller's identity code is reduced the same way before it is matched against a slot.
So a person invited as `PNOLV-XXXXXX-XXXXX` is matched when they arrive as `PNOLV-XXXXXXXXXXX`, and
the other way round — which they previously were not.

```http
POST /api/v1/envelopes
Content-Type: application/json

{ "title": "contract", "slots": [ { "orderIndex": 1, "identityRef": "PNOLV-XXXXXX-XXXXX" } ] }
```

```json
{ "slots": [ { "orderIndex": 1, "identityRef": "PNOLV-XXXXXXXXXXX" } ] }
```

**A code that names no country is now refused** — `422`, naming the field, repeating no identity
code back:

```json
{
  "title": "Unprocessable entity",
  "status": 422,
  "detail": "Key: 'slots[0].identityRef' Error:Field validation for 'slots[0].identityRef' failed on the 'identityRef' tag",
  "code": "err:request:unprocessable"
}
```

This service is nowhere near the person and will not guess their country: the same eleven digits
belong to a different person in a different country, and a wrong identity key is the wrong person's
documents. Whoever is close enough to know — the screen the code was typed on, the certificate it
was read from, the register of the system that sent it — supplies it. **A caller that sends bare
national codes must start sending qualified ones** (`PNOLV-…`). Both write paths apply the rule:
`POST /api/v1/envelopes` and `POST /api/v1/envelopes/{id}/slots`.

### Notes

- The shared libraries moved to their current releases — the auth client at v0.21.0 and the
  platform kit at v1.11.2 — which carried the web framework, the HTTP stack and the JOSE library up
  with them. No endpoint, field, error or setting of this service changed, and no configuration
  needs touching. The move also clears two published advisories in the cryptography library this
  service depends on; a third has no fix available yet and was already present before the move, and
  the vulnerability scanner reports nothing this service's own code can reach.

### Changed — the shared libraries move to their current releases

`go-platform-kit` v1.11.3, `go-authbyte` v0.23.1, `go-gdpr-audit` v1.1.5 and `go-sec-events`
v1.2.1. No endpoint, field, error or setting changes with them, nothing in your configuration needs
touching, and this service's own behaviour is unchanged. `go-authbyte` crosses v0.23.0 on the way,
which adds a way to tell a natural person's identity code from an organisation's — an addition to
the library, not a change to anything this service does. The Postgres driver `pgx/v5` moves to
v5.11.0 in the same pass.

## v0.3.0

### Added — an envelope can say where it came from, and each signer where to go back

A document system can prepare an envelope for its own user and hand the signer to the portal by
link. `POST /api/v1/envelopes` accepts an optional `origin` object — `name` (required within it: the
requesting system's registered display name), `returnUrl` (the default address the signer's browser
is offered afterwards) and `ref` (the requester's own reference) — and every slot, in the create body
or through `POST /api/v1/envelopes/{id}/slots`, accepts an optional `returnUrl` overriding that
default. `GET /api/v1/envelopes/{id}` returns `envelope.origin` (absent when none was recorded) and
`slots[].returnUrl`. Nothing changes for an envelope started without an origin.

```http
POST /api/v1/envelopes
{ "title": "Delivery contract", "orderPolicy": "sequential",
  "origin": { "name": "Acme DMS", "returnUrl": "https://dms.example/return", "ref": "contracts/2026-117" },
  "slots": [ { "orderIndex": 1, "returnUrl": "https://dms.example/contracts/2026-117" },
             { "orderIndex": 2 } ] }
```

A return address is admitted only as an absolute https URL without credentials or a fragment; anything
else is refused with `422` before it is stored, because a stored address is later offered to a person's
browser as a place to go. Whether a destination is *registered* for the requester is the calling
service's check, made against its own registry before the call — this service admits the shape.

**Deployment note:** needs the platform database migration that adds the columns (`envelope` location
`V7`); apply it before or with this version. Against an older database the origin keys are dropped
silently by the procedures, so the order matters.

## v0.2.0

### Changed — the envelope listing excludes expired envelopes

`GET /api/v1/envelopes` no longer serves envelopes whose retention has expired them
(`"status": "expired"`). Once retention closes an envelope its home is the durable record:
serving it in the live listing renders a workflow nobody can act on, typically over
already-destroyed document storage. The by-id read (`GET /api/v1/envelopes/{id}`) is
unchanged and keeps answering for an expired envelope throughout its keep window, so
tracking links and history views still resolve.

A consumer that needs expired envelopes listed can ask the data layer directly — the
underlying procedure takes an `include_expired` flag — but this service deliberately does
not expose it on the API.

**Deployment note:** the behaviour lives in the platform database's `envelope.list_envelopes`
procedure and arrives by applying the platform database migration; this service's binary is
unchanged. Deployments applying migrations on every rollout get it automatically.

## v0.1.0

Initial code.

The Envelope/Workflow service as first released: the multi-document, multi-signer workflow
brain — owns envelopes and their signer slots, runs the envelope state machine, enforces
signing order, and keeps the durable record of who must sign what, in what order, and where
each slot stands. Every transition is applied atomically under optimistic concurrency on the
envelope version. The community edition carries a two-signer envelope by design.
AGPL-3.0-only.
