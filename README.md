# envelope

The **workflow brain** of the signing platform — the multi-document, multi-signer **Envelope/Workflow service**. It owns the `envelope` and its `signer_slot`s, runs the envelope **state machine** (`draft → sent → in_progress → completed | declined | expired | cancelled`), answers whether a slot is eligible under the signing **order**, and is the durable record of *who must sign what, in what order, and where each slot stands*. Every state change is applied atomically by a data-layer procedure (the owner's send, cancel and reopen under an **optimistic-concurrency compare-and-set** on the envelope version), so concurrent owner actions and the signing service's callback can never lose or double a transition.

It holds **no document bytes**, **no signing keys or crypto**, and **no signature evidence** — those live in their own services; this one references documents and signing jobs by plain id. A document reference is validated at attach time **on behalf of the signing user** (so the service only ever sees the user's own documents), and the document's content hash is **pinned** then, to enforce the "every party signs the same document" invariant.

Recipient and signer identities on an envelope are personal data, so the transitions that process them emit **GDPR** personal-data-access records to an access-audit service, and workflow changes publish **lifecycle events** to a broker for a notification consumer. The service participates in these two regimes but deliberately does **not** write the cryptographic signing-evidence chain — that record belongs to the signing service.

Its HTTP surface is a DPoP-gated JSON API driven by the portal's backend-for-frontend (the owner's delegated actions and the invited signers' own actions) plus one callback endpoint the signing service calls when a slot is finalized. It renders no human UI.

---

## Where it sits

`envelope` is one service in a small set. The portal's backend-for-frontend (portal-api) drives every envelope action; envelope validates and shares document references against the document store **on behalf of the user**; the signing service (signflow) reports each finalized slot back through the slot-signed callback. Envelope emits lifecycle events to a broker and personal-data-access records to access-audit, and persists workflow state to one PostgreSQL shared with its siblings.

Envelope never calls the signing service itself: the backend-for-frontend checks a slot's order-eligibility here, triggers signing at the signing service, records the resulting job id on the slot, and the signing service later calls back. The bytes and the signature evidence stay out of this service on every path.

```mermaid
flowchart LR
    SPA["portal SPA<br/>(browser)"]

    subgraph Fleet["signing platform"]
        direction TB
        PA["portal-api<br/>backend-for-frontend · orchestration"]
        EV["envelope<br/>(this service)<br/>state machine · slots · ordering"]
        SF["signflow<br/>signing service"]
        DS["document-store<br/>bytes + canonical hashes"]
        AA["access-audit<br/>GDPR access records"]
        BR["broker (NATS JetStream)<br/>workflow lifecycle events"]
        PG[(PostgreSQL<br/>envelope schema<br/>— NO bytes / keys / evidence)]
    end

    SPA --> PA
    PA -- "envelope lifecycle (DPoP)" --> EV
    PA -- "trigger signing per slot" --> SF
    EV -- "validate ref on-behalf (documents:read)<br/>grant chain ACL (documents:grant)" --> DS
    SF -- "POST .../slots/{slot}/signed (callback)" --> EV
    EV -- "procedures only" --> PG
    EV -- "lifecycle events" --> BR
    EV -- "GDPR access records" --> AA
```

Division of labour: portal-api owns the tenant relationship, the SPA, and the signing orchestration (it triggers the signing service and passes the job id back to envelope). The signing service owns the cryptographic act and the signature evidence. The document store owns the bytes and the canonical content hash. `envelope` owns the *workflow* — the envelope and its slots, the state machine, the order policy, and the composed status view — and nothing that carries bytes, keys, or evidence.

---

## HTTP surface

The authenticated API is DPoP-gated (service tokens; the backend-for-frontend acts with the user's delegated token, the signing service with its own). Reads and writes are **owner-filtered** on the caller subject; the signer-side surface additionally admits an invited signer matched on their authenticated eIDAS identity code (the `serial_number` claim — a trusted token claim, never a spoofable header). Both sides of that match are reduced to **one canonical spelling** of the code first — the identity type, the country, a hyphen, and the national code with its separators removed — so however the invitation and the login each write it, one person is one person. A slot's `identityRef` that names no country is refused (**422**, naming the field): this service will not guess a country, because the same digits in another country are another person. A miss returns **404** (absent-or-not-owned is indistinguishable — no resource enumeration), an out-of-scope call **403**, and a stale-version transition **409**.

| Method + path | Scope | Purpose |
|---|---|---|
| `GET /healthz` | — | Liveness — 200 whenever the process is up |
| `GET /readyz` | — | Readiness — 503 (plain `{status}` body, never an error envelope) when the workflow store is unreachable |
| `GET /api/v1/signing-tasks` | `envelopes:read` | The caller's **signer inbox** — `sent` and `in_progress` envelopes where the caller's identity matches a still-outstanding slot; keyed on identity, not ownership (owned envelopes are excluded). Each task's envelope carries its attached document ids (`docIds`), so a listing consumer can tell which documents an invitation covers. The envelope inside a task does not fill `slotCount`, `signedCount` or `yourTurn` (always `0` / `false`): read the task's own `yourTurn`. Keyset-paged |
| `POST /api/v1/envelopes` | `envelopes:write` | Create a draft envelope; optional initial document refs (validated on-behalf, hash pinned) + slots, an optional `expiresAt` deadline (RFC 3339 — omitted, the configured default applies), and an optional **`origin`** — the system that prepared the envelope for its own user (`name` required, `returnUrl`, `ref`), so a portal can say *Requested by …* and offer a way back. A return address is admitted only as https, absolute, without credentials or a fragment (`422` otherwise); the caller owns the allowlist it was checked against. A create that fails partway (a document that cannot be attached, a slot that is refused) answers that error and leaves the draft `cancelled`; no event is published for it |
| `GET /api/v1/envelopes` | `envelopes:read` | List the caller's envelopes with an "n of N signed" + "your turn" progress projection and the attached document ids (`docIds`); keyset-paged. **Expired envelopes are excluded from this listing** — once retention has closed an envelope its home is the durable record, not the live listing; the by-id read below still answers for it throughout its keep window. (The data layer takes an `include_expired` flag for a future consumer that needs them listed; this service does not expose it.) With `?documentId=` it becomes a targeted lookup instead: the envelopes covering that one document which the caller may see (owner, or matched participant on a non-draft), newest first, unpaged |
| `GET /api/v1/envelopes/{id}` | `envelopes:read` | The composed view: envelope + its slots + document refs (owner or matched participant) |
| `POST /api/v1/envelopes/{id}/documents` | `envelopes:write` | Attach a document ref — validated on behalf of the user, content hash pinned; draft-only |
| `POST /api/v1/envelopes/{id}/slots` | `envelopes:write` | Define a signer slot (order index, role, flow, required LoA, identity ref — stored canonical, and refused if it names no country — and an optional per-signer `returnUrl` overriding the envelope's `origin.returnUrl` — same admission rule); draft-only |
| `POST /api/v1/envelopes/{id}/send` | `envelopes:transition` | `draft → sent` (needs ≥1 document + ≥1 slot). First takes the **hold** on each document's chain under the envelope's id: a document can be out in one signing at a time, and one that is out already answers `409 err:document:inAnotherSigning` (the envelope stays a draft, the holds taken or possibly taken are given back, nobody gets access). Unless the envelope that has it is no longer signing — it has ended, does not exist, or has stayed a draft for ten minutes — in which case the hold was left behind: it is released, a warning names both envelope ids, and the hold is asked for once more. The hold also locks the chain's **download freeze** for the signing window (the signed result opens at the terminal transition; every terminal path — completed, cancelled, declined, expired — releases the hold and records the envelope's retention horizon). **Except on a further-signature round:** an envelope that already carries a signed slot has been through a round, so its container is complete and already released — the hold is taken without the freeze, which would take a finished document back from the people who had it. Then each invited participant is granted standing access to the shared documents |
| `POST /api/v1/envelopes/{id}/cancel` | `envelopes:transition` | `→ cancelled` (owner). `409 err:envelope:finishing` while a signature is being added; `409 err:envelope:invalidState` on a completed, declined or expired envelope. Cancelled already: `200`, nothing written |
| `POST /api/v1/envelopes/{id}/slots/{slot}/finishing` | `envelopes:transition` | `{"jobId","ttlSeconds"}` — **the signing service, right before it stores a signature**. `200 {"granted":true,"until"}`, or `200 {"granted":false,"reason"}` with `cancelled`, `declined`, `expired`, `slot_signed`, `not_open` or `busy` (another job holds the slot): the signature must not be stored then. Granted, the envelope cannot be cancelled, declined, expired or returned to draft — those answer `409 err:envelope:finishing` and can be repeated, and the expiry sweep leaves the envelope for its next pass — until the signature is reported, the claim is given back, or it ends by itself (300 s unless `ttlSeconds` says otherwise, at most 600) |
| `DELETE /api/v1/envelopes/{id}/slots/{slot}/finishing?jobId=` | `envelopes:transition` | The signature was not stored: that job's claim is cleared, `204` |
| `POST /api/v1/envelopes/{id}/reopen` | `envelopes:transition` | `completed → draft` (owner), so a **further signature joins the envelope that already covers the container** instead of a second envelope being minted over the same chain. Completed only — declined, cancelled and expired are closed for a reason that is not "another signature is coming". The signed slots stay as they are; they ARE the record of the previous round, and the new slot is added beside them. It deliberately does **not** open signing: chain access is granted at **send** over the whole (documents × slots) set and `add_slot` grants nothing, so a round that reached signing without a send would leave a slot whose signer cannot read the document. Reopen hands back a draft; the caller adds its slot and sends |
| `GET /api/v1/envelopes/{id}/slots/{slot}/eligible` | `envelopes:read` | Order-policy precondition — may this slot be signed now? Ask it before starting a signing: the job, finishing and signed routes do not check the order |
| `POST /api/v1/envelopes/{id}/slots/{slot}/job` | `envelopes:transition` | `{"jobId","confirmedFiles"?}` — record the signing job id when signing starts; advances the envelope on first signing. `confirmedFiles` names the files not signed by everybody that the signer confirmed for this job (at most 1000 names of 1 to 1024 characters; `422` otherwise). It replaces what an earlier job left, and every read of the slot (the composed view and the signer inbox) answers it |
| `POST /api/v1/envelopes/{id}/slots/{slot}/signed` | `envelopes:transition` | **The signing service's callback** — a slot is finalized; a repeat changes no slot or status and answers `idempotent: true`, but publishes its events again; rolls a sent or in-progress envelope up to completed once every slot is signed; on a closed envelope the signature is recorded on its slot and the envelope stays closed |
| `POST /api/v1/envelopes/{id}/slots/{slot}/decline` | `envelopes:transition` | A signer declines ⇒ envelope `→ declined`. The owner may decline any slot, on a draft too |
| `POST /api/v1/envelopes/{id}/slots/{slot}/name` | `envelopes:transition` | Record the caller's own display name on their slot from their authenticated session; write-once, idempotent |

Errors use the RFC 9457 problem envelope (`err:envelope:*`). A document the user does not own returns not-found at the document store and is deliberately surfaced as not-found here, so an unauthorized reference is indistinguishable from an absent one.

**One envelope carries two signers.** Signing here runs between two parties — a person and one counterparty — and the service enforces it rather than leaving it to whichever screen happens to be in front of the user: adding a third `signer` slot answers `422 err:envelope:slotLimit`. `approver` and `observer` slots are not signers and are not counted, so an envelope may carry them beside its two signers. In everything else the service treats them like any other slot today: no route records an approval, the envelope reaches `completed` only when they are `signed` too, and under `sequential` order an unsigned one holds back every higher-ordered slot. Coordinating a document through more parties than that is a different product and is not part of this service.

---

## The state machine

The envelope is the state machine. Every transition is **applied atomically by a data-layer procedure**. The owner's send, cancel and reopen are **decided in the service** and applied with an **optimistic-concurrency compare-and-set** on the `version`: the service passes the version it read, the procedure applies the change only if the version still matches and bumps it, else the transition fails with a conflict. The changes a slot drives (a job recorded, a signature, a decline) lock the envelope's row and move the `version` with the status. So two concurrent owner actions — or an owner action racing the signing service's callback — can never lose or double a transition ([optimistic concurrency control](https://en.wikipedia.org/wiki/Optimistic_concurrency_control)).

```mermaid
stateDiagram-v2
    [*] --> draft: create
    draft --> sent: send (≥1 doc + ≥1 slot)
    draft --> cancelled: cancel
    draft --> declined: the owner declines a slot
    sent --> in_progress: first slot job set / first slot signed
    sent --> declined: a signer declines
    sent --> cancelled: cancel
    in_progress --> in_progress: slot signed (not yet all)
    in_progress --> completed: every slot signed<br/>(one shared container)
    in_progress --> declined: a signer declines
    in_progress --> cancelled: cancel
    sent --> expired: past expiry
    in_progress --> expired: past expiry
    completed --> draft: reopen (a further signature)
    completed --> [*]
    declined --> [*]
    cancelled --> [*]
    expired --> [*]
```

**Order policy** governs *when* a slot becomes eligible:

- `parallel` — every slot opens at send; any slot may sign in any order.
- `sequential` — a slot is eligible only once **every lower-ordered slot is signed**. The eligibility precondition answers this; the routes that record a job, claim a finishing or report a signature do not check it again, so the caller that starts a signing has to ask first.

**Completion roll-up** is conservative: the envelope rolls up to `completed` only when every slot is signed (`approver` and `observer` slots included) **and** all signatures converged into one shared signed-document container. Divergent containers (which should be impossible — one container per chain) leave the envelope `in_progress` for reconciliation rather than falsely reading as completed. `completed`, `declined`, `cancelled`, and `expired` are terminal.

---

## Architecture

One application object (`App` in `app.go`) wires every dependency at startup and degrades safely on missing configuration: no store DSN falls back to the in-memory backend (development only), no document base URL makes attach report not-ready, no access-audit URL leaves GDPR records off, no broker URL routes lifecycle events to a development log transport. Cross-cutting concerns (structured logging with redaction, tracing, correlation) are installed **once** by the shared platform-kit, never wired per service.

```mermaid
flowchart TB
    subgraph App["App (app.go) — built once by New()"]
        Init["init(): platform setup → store →<br/>inbound auth → outbound client →<br/>document client → audit + events"]
    end

    subgraph Routes["routes/ — HTTP handlers"]
        EVR["envelopes.go<br/>lifecycle · slots · callback"]
        HR["health.go<br/>healthz · readyz"]
        RT["router.go<br/>route registration + scope gate"]
    end

    subgraph Store["store/ — durable workflow state"]
        SI["Store interface"]
        PGS["postgres.go<br/>SECURITY DEFINER procedures"]
        MEM["memory.go<br/>in-memory (dev/test)"]
    end

    subgraph Out["outbound + signals"]
        CL["clients/ — document client<br/>(on-behalf validate + grant ACL)"]
        AU["audit/ — GDPR records +<br/>lifecycle-event publisher"]
    end

    PG[(PostgreSQL<br/>envelope schema)]
    BR["broker / log transport"]
    AA["access-audit"]
    DS["document-store"]

    Routes --> App
    EVR --> SI
    SI --> PGS & MEM
    PGS -- "procedures only" --> PG
    EVR --> CL --> DS
    EVR --> AU
    AU --> BR
    AU --> AA
```

### Workflow, end to end

A two-signer sequential envelope, from creation to completion.

```mermaid
sequenceDiagram
    participant PA as portal-api
    participant EV as envelope
    participant DS as document-store
    participant PG as PostgreSQL
    participant SF as signflow

    PA->>EV: POST /envelopes (draft)
    EV->>PG: create_envelope
    PA->>EV: POST /envelopes/{id}/documents
    EV->>DS: validate ref on-behalf → content hash
    EV->>PG: attach_document (hash pinned)
    PA->>EV: POST /envelopes/{id}/slots (×2, ordered)
    EV->>PG: add_slot

    PA->>EV: POST /envelopes/{id}/send
    EV->>DS: grant chain ACL to each invited participant
    EV->>PG: apply_transition draft→sent (CAS on version)

    PA->>EV: GET /slots/{slot 0}/eligible
    EV-->>PA: eligible = true
    PA->>SF: trigger signing (slot 0)
    PA->>EV: POST /slots/{slot 0}/job (job id)
    EV->>PG: set_slot_job → sent→in_progress
    SF-->>EV: POST /slots/{slot 0}/signed
    EV->>PG: mark_slot_signed (idempotent)

    PA->>EV: GET /slots/{slot 1}/eligible
    EV-->>PA: eligible = true (slot 0 signed)
    PA->>SF: trigger signing (slot 1)
    SF-->>EV: POST /slots/{slot 1}/signed
    EV->>PG: mark_slot_signed → completed roll-up
    PA->>EV: GET /envelopes/{id} (composed view)
    EV-->>PA: status = completed
```

---

## Events & audit

The service participates in three independent regimes; all are best-effort and non-fatal — a failure to publish an event or persist an access record is logged and the user's workflow action still succeeds (failing a signing action on audit back-pressure would be the wrong trade).

**NIS2 security telemetry** — one event, `envelope.retention_swept`, written to the platform log pipeline for the SIEM whenever the retention sweep expired or deleted something. It is the accountability record for the only act in this service that erases personal data; see [Retention](#retention--when-an-envelope-leaves) for its shape and for why it deliberately names nobody.

**Workflow lifecycle events** — the changes below are published to the broker for a notification consumer (recording a signing job publishes nothing, also when it moves the envelope to `in_progress`):

| Event | Emitted on |
|---|---|
| `envelope.created` | Envelope created |
| `envelope.sent` | `draft → sent` |
| `envelope.slot_signed` | The signing service finalizes a slot |
| `envelope.completed` | The last slot signs and the envelope rolls up |
| `envelope.declined` | A signer declines |
| `envelope.cancelled` | The owner cancels |
| `envelope.expired` | Envelope passes its expiry |
| `envelope.reopened` | The owner reopens a completed envelope |

A repeated slot-signed callback publishes `envelope.slot_signed` again, and `envelope.completed` again when the envelope is completed, so a consumer has to tolerate both arriving more than once.

Each event carries the envelope reference, the actor, and the resulting status — enough for the consumer to notify the parties. The recipient fan-out is the consumer's job, so the events stay free of contact data. Published to [NATS JetStream](https://docs.nats.io/nats-concepts/jetstream) when a broker URL is configured, otherwise written to a development log transport with no code change.

**GDPR personal-data-access records** — the transitions that process recipient/signer identities (create, send, decline) write a [GDPR](https://gdpr-info.eu/) access record to the access-audit service, naming the data subjects touched, the lawful basis (contract), and the purpose (signing). The data subjects are the owner's subject id and, for each invited person, a keyed pseudonym of their identity code (`psn:` + HMAC-SHA256 under `AUDIT_SUBJECT_PSEUDONYM_KEY`) — never a national identifier or contact details. Without the key the records name no invited person, and the service says so once at start. Records are buffered through an optional on-disk outbox and drained in the background, flushing on shutdown.

The service does **not** write the cryptographic signing-evidence chain: a slot's signature evidence is the signing service's record, and this service only references it.

---

## State and data model

Durable workflow state lives in the PostgreSQL `envelope` schema, reached **only** through `SECURITY DEFINER` procedures via a uniform JSONB envelope. The service never issues raw table SQL — it only `CALL`s the procedures — and its database role holds `EXECUTE`-only grants, so it can never touch a table directly. Procedures return a structured `{result, data, code, message}` envelope; a `<domain>:<reason>` error code maps to a sentinel (`:not_found` → 404, `:conflict` → 409, `:duplicate` → 409, else → 422). An in-memory backend reproduces the same owner-filtering, compare-and-set, order eligibility, idempotent callback, and completion roll-up for development and test. It is not a full copy: its listing keeps expired envelopes, a page limit over the maximum falls back to the default instead of being capped, and its sweep also deletes an old draft that had been reopened.

The model, at a high level:

| Entity | Holds | Notably does **not** hold |
|---|---|---|
| `envelope` | Owner, title, status, order policy, profile, expiry, **version** (the CAS token), and the optional **origin** — the requesting system's registered name, its default return address, its own reference — when a document system prepared the envelope | — |
| `envelope_document` | The document-store id + the **content hash pinned at attach** | Document bytes |
| `signer_slot` | Order index, identity ref, role, flow, required LoA, status, the **signing job id / signature id / signed-document ref** linkage, signer display name, an optional per-signer return address, the names of the files the signer confirmed before signing | Signing keys or signature evidence |

The content hash pinned on `envelope_document` is the "same document" invariant: every party signs the document whose bytes hash to the pinned value. The signing linkage on `signer_slot` is a reference back to the signing service's job and signature — not the evidence itself.

### Retention — when an envelope leaves

A finished envelope is not harmless to keep. Its documents' bytes are gone on their own clock, the signed container belongs to the signer, and the signing acts live in the evidence chain, which references the envelope by id and does not need the row. What is left is personal data — a signer's identity code, a signer's name, the owner's subject — held past the purpose it was collected for. So a background sweep runs on a schedule and the row is **deleted**, not tombstoned: unlike a document, whose surviving metadata still answers "what was here", nothing downstream reads a dead envelope.

The sweep has three stages, each on its own configurable clock and each capped by a batch so a backlog drains over successive passes rather than one long lock:

| Stage | What it does | Clock |
|---|---|---|
| Expire | A `sent`/`in_progress` envelope past its own `expiry` becomes `expired`, publishing `envelope.expired`. Its `version` moves too, so an actor holding the pre-expiry version loses its compare-and-set instead of reopening the envelope | The envelope's own deadline (`ENVELOPE_DEFAULT_EXPIRY` at create) |
| Delete finished | A terminal envelope (`completed`, `declined`, `cancelled`, `expired`) is deleted once its documents have stopped being downloadable and the grace has run out; its signer slots and document references go with it (cascade) | the envelope's own **retention horizon** + `ENVELOPE_RETENTION_GRACE` |
| Delete drafts | A draft nobody ever sent is deleted as abandoned, judged from creation; any hold it still had on its documents is released | `ENVELOPE_DRAFT_TTL` |

**The retention horizon is derived, not configured.** This service is the tracking page for its documents, so it must not vanish while they can still be downloaded — but it cannot work out when that is: document retention *rolls forward* every time a signature lands, so any value read earlier is a lower bound. So at the terminal transition — the last moment retention can move, since no signing happens on a finished envelope — the service asks the document service how long the chain stays readable and records that instant on the envelope. There is no document-TTL setting here to drift out of step with the one that matters.

**An envelope whose horizon was never recorded is never deleted.** If that read fails, or a hold on its documents cannot be released, the transition is already committed and the envelope is simply left unjudgeable; the sweep waits rather than guessing, because waiting is recoverable and deleting a tracking page early is not. It is counted rather than left silent: every sweep that sees one logs `awaiting_horizon`, and the count rides the security event too.

**And it is repaired.** Waiting only works if something eventually settles the row, so each sweep first takes up to a batch of terminal envelopes with no horizon and settles them against their documents — releasing the hold on their documents and recording the instant, as a terminal transition does. It asks for each envelope's state just before releasing and skips one that is no longer finished, and looks again after: an envelope reopened and sent in between gets its hold back and no instant. A freeze that names no holder, left by a signing that began before holds had names, is lifted only for an envelope that was really out; for a cancelled one the repair cannot tell, and leaves it. An envelope whose hold could not be released gets no instant, so it stays on this list until it is. Three different rows land there and all take the same repair: an envelope the sweep itself expired (a terminal transition with no request behind it, so nothing read its documents), one whose read failed at the transition, and one older than the horizon being recorded at all. Without this stage the expiry stage would open an exit it could not close: `awaiting_horizon` could only grow, and a stalled envelope — the case this sweep exists for — would be terminal forever. The repair runs *before* the delete stage in the same pass, so the count a sweep reports is the residue after it, and a document service that cannot answer leaves the row on the list for the next pass rather than pinning a horizon nobody read.

That also settles the case a naive implementation gets wrong: an envelope the sweep has just expired has no horizon yet, so the same pass cannot delete it. Setting a stage's window to zero disables that stage.

**Every sweep that did something records itself.** Erasing personal data without leaving a trace of the erasure means the erasure cannot afterwards be shown to have happened, so a sweep that expired or deleted anything emits an `envelope.retention_swept` security event (severity `info`) through the platform log pipeline to the SIEM, carrying the three counts, an `erased` total for the two delete stages, and the windows that decided it. It names **no envelope and no person**: the rows removed held a signer's identity code and name, and writing those into the security stream would put back, elsewhere, exactly what the erasure took out. One event per sweep — a backlog draining over several passes is one act of policy. A sweep that found nothing writes nothing, because an hourly "erased 0" would bury the events worth seeing.

---

## Configuration

Standard fleet env (`SERVER_URLS`, `SERVICE_NAME`, `ENVIRONMENT`, `LOG_*`, `METRICS_ENABLED`, `OTEL_*`, and the broker connection) comes from the shared base configuration, plus:

| Env var | Default | Meaning |
|---|---|---|
| `AUTH_ISSUER_URL` | — (required) | Inbound DPoP token issuer |
| `SERVICE_AUDIENCE` | — (required) | This service's own token audience |
| `ENVELOPE_STORE_DSN_FILE` | — | Path of a file holding the `ENVELOPE_STORE_DSN` value (written by a secrets agent); read when `ENVELOPE_STORE_DSN` is not set, surrounding whitespace trimmed. |
| `SECRET_FILE_WAIT` | `30s` | How long the start waits for a file named by a `<NAME>_FILE` variable to exist and hold something; `0` turns the wait off. |
| `ENVELOPE_STORE_DSN` | — (empty ⇒ in-memory) | PostgreSQL DSN; connects as the EXECUTE-only role. Empty selects the non-durable in-memory backend (development/test). Pool size comes from the DSN itself — `pool_max_conns` (pgx reads it and strips it before Postgres sees it; its default is the host's CPU count): set it explicitly to the deployment's connection budget, e.g. `?sslmode=…&pool_max_conns=4&pool_min_conns=1`. |
| `DOCUMENT_BASE_URL` | — (empty ⇒ attach not-ready) | Document store base URL for on-behalf reference validation + ACL grant |
| `DOCUMENT_AUDIENCE` | `svc:document` | Token audience for the document store |
| `SERVICE_CLIENT_ID` | `svc:envelope` | Outbound service-client identity for DPoP service tokens |
| `SERVICE_CLIENT_SECRET` | — | Outbound client secret. Secret: supports the `SERVICE_CLIENT_SECRET_FILE` convention (an explicit env value still overrides it) |
| `OUTBOUND_ISSUER_URL` | — (empty ⇒ `AUTH_ISSUER_URL`) | In-network token-mint address; the issuer claim stays the inbound issuer |
| `ACCESS_AUDIT_URL` | — (empty ⇒ audit off) | Access-audit endpoint for GDPR personal-data-access records |
| `ACCESS_AUDIT_AUDIENCE` | `svc:access-audit` | Token audience for access-audit |
| `ACCESS_AUDIT_SCOPE` | `access-audit:write` | Scope requested for access-audit posts |
| `ACCESS_AUDIT_OUTBOX_DIR` | — (empty ⇒ in-memory buffer) | On-disk outbox directory for buffered access records |
| `AUDIT_SUBJECT_PSEUDONYM_KEY` | — (empty ⇒ no invited person is named) | Key of the pseudonym access records name an invited person by; the same key in every service of the deployment that names people, so one person has one reference. Secret: supports the `AUDIT_SUBJECT_PSEUDONYM_KEY_FILE` convention (an explicit env value still overrides it). A `_FILE` that is missing or empty stops the start |
| `ENVELOPE_EVENTS_TOPIC` | `envelope.events` | Broker topic for workflow lifecycle events |
| `BROKER_URL` | — (empty ⇒ dev log transport) | Broker connection; without it, lifecycle events go to the development log transport only |
| `ENVELOPE_RETENTION_GRACE` | `48h` | How long a finished envelope stays readable AFTER its documents stop being downloadable. The horizon itself is read from the document service at the terminal transition, never configured here |
| `ENVELOPE_DRAFT_TTL` | `720h` | How long a draft nobody sent survives before it is deleted as abandoned. `0` keeps drafts forever |
| `ENVELOPE_DEFAULT_EXPIRY` | `168h` | The deadline applied at create when the caller names no `expiresAt`. `0` leaves envelopes open-ended, so they never expire on their own |
| `ENVELOPE_RETENTION_SWEEP_INTERVAL` | `1h` | How often the retention sweep runs |
| `ENVELOPE_RETENTION_SWEEP_BATCH` | `500` | Rows one sweep pass may touch per stage |

---

## Directory layout

```
envelope/
├── app.go, config.go            — App container + configuration
├── auditposter.go               — access-audit poster (request + background paths)
├── logtransport.go              — dev broker transport (events → log when no broker)
├── testing.go                   — TestApp + header-driven stub auth middleware
├── cmd/server/                  — CLI entrypoint (web default, health subcommand)
├── routes/
│   ├── router.go                — route registration + envelopes:<level> scope gate
│   ├── envelopes.go             — lifecycle, slots, ordering, the slot-signed callback
│   ├── types.go                 — request/response DTOs + view mappers
│   └── health.go                — healthz · readyz
├── clients/
│   ├── clients.go               — outbound DPoP doer (on-behalf + service) + HTTP error
│   └── document.go              — document client: on-behalf validate, chain-ACL grant, signing hold
├── audit/
│   ├── audit.go                 — security events + GDPR access records + lifecycle publisher
│   ├── pseudonym.go             — the reference an invited person is named by
│   └── drain.go                 — background outbox drain task
├── settle/
│   └── settle.go                — what a workflow owes its documents when it ends (release + horizon),
│                                  shared so a request and the sweep cannot drift apart
├── tasks/
│   └── retention.go             — the retention sweep: repair, expire, then delete what is finished
└── store/
    ├── store.go                 — Store interface + domain types + sentinel errors
    ├── postgres.go              — SECURITY DEFINER procedure calls (EXECUTE-only role)
    └── memory.go                — in-memory backend (dev/test)
```

---

## Development

The service builds to a single static binary; there is no Makefile.

```bash
go build ./...                 # build
go test ./...                  # unit + route tests (in-memory store, stub auth)
go vet ./...

docker build -t envelope .     # static binary on a rootless scratch base
./server web                   # serve (the default subcommand)
./server health                # container health probe
```

The test suite runs entirely against in-process fakes: the in-memory store (which reproduces owner-filtering, compare-and-set, order eligibility, the idempotent callback, and the completion roll-up), a stub document client, and a header-driven stub auth middleware (`X-Test-Scopes` / `X-Test-Sub` / `X-Test-Serial`) — no Docker or network dependency. Production always uses the go-authbyte DPoP middleware.

---

## Security invariants

- **No bytes, keys, or evidence** — the service holds only references (document id + pinned content hash; signing job id / signature id / signed-document ref). Bytes live in the document store; crypto and signature evidence live in the signing service.
- **Order is answered, the caller honours it** — a `sequential` slot is eligible only once every lower-ordered slot is signed; the eligibility precondition answers it, and the job, finishing and signed routes do not check it; `parallel` opens all slots at send.
- **Atomic transitions** — the owner's send, cancel and reopen are applied only if the envelope version still matches the one the service read; slot-driven changes lock the envelope's row. Concurrent actions and the signing callback cannot lose or double a transition.
- **On-behalf document validation** — references are validated with the user's delegated token (never the service's own identity), so the service only ever sees the user's own documents; a call without a subject token fails closed. The content hash is pinned at attach to enforce the same-document invariant.
- **Owner/participant filtering** — reads and writes are scoped to the owner or an invited signer matched on their authenticated eIDAS identity code; a miss is 404 with no resource enumeration.
- **Idempotent callback** — a replayed slot-signed callback changes no slot or status and answers success, so the signing service can retry safely. Its lifecycle events are published again.
- **Audit is non-fatal, personal data is minimized** — access records name the owner's subject id and keyed pseudonyms only, never an identity code; a failure to audit or publish never fails the user's action.
- **Erasure is recorded, but not who was erased** — every retention sweep that removed anything emits a security event carrying counts and windows. It carries no envelope id, no subject and no identity code, so the record of an erasure never re-creates what the erasure removed.

---

## Known limitations

- **Retention deletes, and deletion is final** — a swept envelope leaves no tombstone, so once the keep window has run out neither the envelope nor its signer slots can answer anything about the signing. That is deliberate (the evidence chain is the record that survives), but it means the grace on top of the documents' own horizon is the only thing standing between a finished signing and an unanswerable question: set it against the deployment's obligations, not against the default.
- **A failed horizon read leaks rows rather than losing them** — an envelope whose terminal transition could not reach the document service is never deleted, by design. That is the safe direction, and the repair stage drains it once the service answers again, but a *steady* non-zero `awaiting_horizon` in the sweep's log or on its security event means the document service is unreachable from here, not that retention is working. Wired without a document base URL at all, the repair stage cannot run and nothing is ever retired — the service says so once, at start.
- **In-memory backend is not durable** — with no store DSN the service boots on the in-memory store for development/test; envelopes do not survive a restart. Production requires `ENVELOPE_STORE_DSN`.
- **Single shared PostgreSQL** — the service assumes one PostgreSQL reachable through the `envelope`-schema procedures; there is no read-replica or sharding awareness.
- **Notification fan-out is the consumer's job** — lifecycle events carry no contact data; turning an event into a recipient notification (email/SMS/push) is entirely downstream of this service.
---

## Contributing

Bug reports and pull requests are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) names the gate a
change has to pass, the invariants a change must not weaken, and the sign-off every commit carries.

Suspected vulnerabilities go through the private route in [SECURITY.md](SECURITY.md) — never a
public issue. This service decides who may act on an envelope and answers in what order, so that file also
says which failures we treat as most serious.

## Licence

**GNU Affero General Public License, version 3 only** — see [LICENSE](LICENSE).

This is a network service, so the clause worth knowing is the one MIT and GPL do not have: if you
run a modified version and let others interact with it over a network, you must offer those users
the corresponding source of your modified version. Running it unmodified, or modifying it for
internal use with no network users, does not trigger that.
