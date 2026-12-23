# Counterfoil — backend

**Named humans decide. Agents do the rest. Done means confirmed.**

> **TBO VoyageHack 4.0 · PS2 (AI-native HR services platform) · Team Init to Win It.**
> This repository is the complete, runnable product: the kernel *and* the interface it
> renders (deliberately server-rendered — one binary, no build step, the UI reads the
> same receipts the audit does). Deploy it on Render as-is. The companion repo
> [`counterfoil_frontend`](https://github.com/NAME-ASHWANIYADAV/counterfoil_frontend)
> is the Vercel front door that serves it at a `*.vercel.app` URL and mirrors the
> interface source for review.

Counterfoil is an agent-first HR services platform, shown in depth on employee exits
(resignation to full-and-final settlement). It is Team *Init to Win It*'s prototype for
TBO VoyageHack 4.0, PS2 — "AI-native HR services platform" (Unstop topic: Darwin box
Automation).

The one idea: **a reply is a claim; the record is the fact.** Every HR action on another
team's system runs under a *warrant* — who asked, under which rule and, for reserved
decisions, a named person's signed approval of exactly that request — and a step counts as
done only when the *target system's own record* confirms it. Every state transition leaves
a *counterfoil*: a hash-chained, countersigned receipt that an auditor can re-check offline.

## Links

| What | Where |
|---|---|
| Live product | https://counterfoilfrontend.vercel.app/ (pick a demo persona at sign-in; [DEMO.md](DEMO.md) is the walkthrough) |
| Demo video, 5 min | https://youtu.be/M0mzLsTeiVQ |
| Backend (this repo) | https://github.com/NAME-ASHWANIYADAV/counterfoil_backend |
| Frontend (Vercel proxy and interface source) | https://github.com/NAME-ASHWANIYADAV/counterfoil_frontend |
| Supporting documents | https://drive.google.com/drive/folders/1Q_Paoa6xi_gj_ZQvONxMux9wcd7sG9uD |

Every person, employee record and vendor system in the demo is synthetic. The other
teams' systems are stand-ins we built from each vendor's public API docs; connecting
TBO's real accounts is the next step.

## Run it

Requirements: Go 1.24+ on Windows, macOS or Linux. No database, no Node, no external
dependencies — the standard library only.

```
go run ./cmd/cfoil demo -reset
```

That starts three separate processes and wipes old demo data:

| Process | Port | What it is |
|---|---|---|
| `cfoil` (product) | http://localhost:7070 | the platform: chat, approvals, case room, dashboard, controls, audit room |
| `cfoil-mocks` | http://localhost:7072 | **TargetSys** — the other teams' systems (IT service desk, directory, access cards, payroll), built and labelled as ours; each has a *lie mode* |
| `cfoil-signer` | http://localhost:7071 | the separate process that alone holds the checkpoint signing key |

Then open http://localhost:7070 and follow [DEMO.md](DEMO.md) — the whole journey takes
about seven minutes. Sign-in is a demo persona picker; PINs (in
[rules/users.json](rules/users.json)) stand in for the identity provider's re-login and
are asked only at decisions.

To enable the AI agent, copy [.env.example](.env.example) to `.env` and set
`CFOIL_AI_API_KEY` (an Anthropic Claude API key). Without it the product runs whole on
rules — and says so.

Useful commands:

```
go run ./cmd/cfoil check extensions/onboarding    # package admission check (REFUSED / PASS + certificate)
go run ./cmd/cfoil drills                         # every edge-case drill on the stand-ins: case, journey, pass/fail, evidence
go run ./cmd/cfoil faults                         # fault-injection duplicate counts per adapter, with the method
go run ./cmd/cfoil metrics                        # drills + faults + metric scenarios -> docs/METRICS.md
go run ./cmd/verify-audit -dir export             # offline audit: 10 checks, no network, no database
go test ./...                                     # all tests, offline
```

All three proof commands run offline on the stand-ins and httptest doubles; no account,
key or network is needed. Adding a workflow or a system: [docs/DEVELOPER_GUIDE.md](docs/DEVELOPER_GUIDE.md).

## Why this design (the problem behind the problem)

TBO's brief already names the failure that matters: *"Retries must not duplicate actions,
for example ordering two laptops."* Retry protection handles that — but it does not notice
the opposite failure, which real incident reports keep showing: **a system replies
"created" and saves nothing**, an agent believes it, and the workflow marks a step done
that never happened. In HR this is an ex-employee's account that still works, or final
wages that were never released — with a statutory clock running.

So Counterfoil treats an exit as a set of **clocks** (final wages within two working days
of the last working day; the relieving letter; gratuity where eligible), and a clock
closes **only on evidence at its declared level**:

| Evidence level | Meaning |
|---|---|
| `attributed` | the target's own record carries *our* reference — proof our request did this |
| `observed` | the end state is right, but cannot be tied to our request |
| `reply_only` | only the target's reply claims success — never enough to close a money clock |

A success reply cannot close a clock. An agent's message cannot. A timeout cannot. And the
kill switch cannot — pausing agents never silently extends a legal deadline.

## The exit journey (Round 1 shape: 19 steps, 2 reserved decisions)

In Round 1, agents and rules ran 15 of the 19 steps (Round 2's `exits` 2.0.0 has 27; measured depth in [docs/METRICS.md](docs/METRICS.md)); a named manager accepts the resignation and fixes
the release date (RSV-1), a payroll approver signs off and releases the settlement
(RSV-6), the manager confirms handover, and the leaver may fill the exit survey. The
journey ships as a data package ([extensions/exits/package.json](extensions/exits/package.json));
dates, money and approvers come from the cited rule pack
([rules/rulepack.json](rules/rulepack.json)) and from people — never from model text.

The warrant path for every external effect:

```
policy gate (reserved list · kill switch · mandate hash check)
  → intent ledger: PENDING, synced to disk BEFORE any bytes leave
  → send once, with Idempotency-Key and X-Client-Ref
  → read back the target's own record, by our reference
  → Done (with its evidence level) or IN DOUBT → a named person
```

A crash between send and commit is reconciled on restart by *reading the target*, never by
resending blindly. A changed request after approval — one rupee added — fails the mandate's
hash check and is refused with a receipt.

## What makes it a platform, not a point solution

- **Packages.** A service line is one folder of data: steps, effects, read-back
  declarations. `cfoil check` refuses unsafe rules (approval by silence or timeout, a
  reserved effect without its approval step, an effect with no read-back declaration) and
  issues a certificate hash; **two named people** activate exactly that hash. The
  onboarding package ships inactive so activation can be shown live — and once active,
  it RUNS: HR opens a real onboarding case from a signed offer (People → Start
  onboarding) or the HRIS opens one for a pending joiner, a default kit comes from the
  kit rules for HR Ops to confirm, and the provisioning effects walk the same warrant
  path to `attributed`. One kernel for every journey; a new package changes no core file.
- **Reserved list as configuration.** The brief's six reserved decisions are a floor HR
  can add to but never remove ([policy/reserved.json](policy/reserved.json)).
- **Canaries.** Seven probes re-test the guards on demand — a forged mandate, a tampered
  amount, an agent trying to decide an approval, an expired mandate, a duplicate intent, a
  lying success reply, a kill-switch bypass — and every run leaves a receipt.
- **Audit by export.** The audit room exports the receipt bundle; `verify-audit` re-checks
  it offline: the hash chain, the signer's countersignatures, a human-issued mandate behind
  every reserved effect, a read-back or in-doubt behind every dispatch, clock closures at
  their declared evidence, intent uniqueness, canaries and two-person activations. The
  signer's public key is pinned **out of band** — the `-pub` flag, or the live signer when
  verifying from inside the product; the exported `signer_pub.txt` is a convenience copy to
  hand to the auditor *separately*, and a key read from inside the bundle is never treated
  as a pin (the verifier then says UNPINNED in so many words). The signer itself refuses to
  countersign a different history for a sequence it already signed. In the one-command demo
  the signing endpoint trusts loopback; set `CFOIL_SIGNER_TOKEN` (same value for both
  processes) in any shared environment. An in-doubt item on a
  reserved step can only be re-dispatched under its mandate — never closed or cancelled by
  hand — and a skipped step satisfies dependencies only when it was optional by design.
  All three processes bind to loopback by default; `CFOIL_SIGNER_TOKEN` adds a shared
  secret on the signing endpoint.

## Where the AI is (and is not)

Rules decide dates, money, approvers and routing; named people decide the reserved
decisions. The model's place is *reading, drafting and staging* — and with a key
configured, that place is a real tool-calling agent, not a text box:

- **The leaver's chat** is an agent with four typed tools: `get_policy` (the cited rule
  pack), `get_my_exit_status` (the live case, steps, clocks and in-doubt items — from
  receipts), `get_my_settlement` (the computed F&F lines, or honestly "not computed
  yet"), and `propose_resignation` — which only *stages the confirmation card*; the
  employee's own click is the tender, and a named approver decides acceptance. A clear
  "I resign" is detected by rules without any model; the agent catches the long tail
  ("it is time for me to move on…"). Every answer carries a source chip showing which
  model ran and which tools actually executed.
- **The in-doubt queue** has "Draft investigation summary": a bounded agent with three
  read-only tools (`get_item_details`, `read_target_record` — a fresh read of the
  target's own records with the dispatcher's production read-back logic — and
  `get_case_receipts`), followed by a schema-constrained JSON recommendation. On a
  reserved step the schema's enum is just `["retry"]` — the draft cannot even phrase a
  forbidden resolution. The card shows what actually ran, step by step, and says in
  bold: a named person decides; a draft resolves nothing.

The provider is **Anthropic Claude**, called through the official Go SDK
(`CFOIL_AI_API_KEY` in `.env`; see [.env.example](.env.example)). The default model is
`claude-haiku-5-5` at low effort: the cheapest current Claude model, and enough for
this product's needs (typed tool calls, a grounded tool round-trip, schema-constrained
JSON at interactive latency). `CFOIL_AI_MODEL`, `CFOIL_AI_MODEL_FALLBACK` and
`CFOIL_AI_EFFORT` override it. The key is read
server-side, travels only in a request header, and never appears in a URL, a log, a
template, a receipt or this repository.

The guard rails do not move for the agent: tool arguments are validated against their
declared schema before anything runs; tools execute serially and are never invented —
an error runs back into the loop as an error; the loop is capped; tool results shown in
the interface are the real execution log. Every model call is metered and receipted
(`model.call`), and the dashboard shows the spend. With no key, the product runs whole
on rules and says so — "rules (no model configured)"; if a call fails mid-chat, rules
answer and the chip says why. An `ANTHROPIC_API_KEY` alone still drafts the intake
acknowledgement (default `claude-haiku-4-5` via `CFOIL_MODEL`), without the agent.
POSH/grievance text is routed only, sealed, and never reaches a model or the receipts
(a hash stands in).

## Round 2: the journeys, and what each one touches

| Journey | Package | What it does | Reserved decision |
|---|---|---|---|
| A · joiner readiness | `onboarding` 2.2.0 (18 steps) | from the HRIS joiner record: kit rule, laptop ticket, disabled account, seat and access-card row in Admin's sheet, welcome mail, day-1 check, account enabled on the joining date; a DOJ change re-plans, a withdrawal unwinds | none (no decision is taken for a person) |
| B · offer e-signature | `offers` 1.3.0 (8 steps) | an approved offer becomes an envelope; signing, decline, expiry, void and correction are read back from the e-signature service and written to the HRIS record | RSV-2 (HR Admin): extend, modify or withdraw an offer |
| C · milestones | `milestones` 1.0.0 | birthdays and work anniversaries: one mail per person, a Teams digest, opt-outs, HR-approved greeting templates | none |
| D · exit | `exits` 2.0.0 (27 steps) | resignation to full-and-final: notice and LWD, clearance, ticket and card revoke, account disable at the LWD cut-off, F&F staged and released to payroll | RSV-1 (manager): accept, and fix the release date |
| change control | rule editor | HR edits a rule set or adds a package (the probation reminder) as data; a second person confirms the exact hash with their PIN; rollback the same way | two people, never the maker |

### Stand-in or real, per system

Every family is bound to a stand-in today ([integrations/bindings.json](integrations/bindings.json)).
The real adapters are built and tested against httptest doubles copied from each vendor's
public API documentation; none has run against a real account yet.

| Family | System | Today | Real adapter |
|---|---|---|---|
| hris | Darwinbox | stand-in (`/darwinbox/`, public docs only) | none: TBO's Darwinbox is not reachable from here |
| itsm | Zoho Desk | stand-in | `zoho_desk`, built, not bound |
| directory | Microsoft Entra ID (Graph users) | stand-in | `entra`, built, not bound |
| mail | Outlook (Graph sendMail) | stand-in | `outlook`, built, not bound |
| chat | Microsoft Teams (Graph channel messages) | stand-in | `teams`, built, not bound |
| cards | Admin's Excel sheet on SharePoint (Graph workbook table) | stand-in | `admin_excel`, built, not bound |
| esign | DocuSign eSignature | stand-in (`esign_standin`) | `docusign`, built, not bound |
| payroll | MYND | stand-in only (`mynd_payroll`) | none: MYND has published no API |

The switch is manual and visible: [integrations/bindings.real.example.json](integrations/bindings.real.example.json)
says how, after the sandbox spikes pass ([docs/superpowers/notes/2026-12-16-spikes.md](docs/superpowers/notes/2026-12-16-spikes.md)).
The kernel refuses to start if a binding names an adapter that is not registered; there is
no fallback to a stand-in. Every effect receipt and the `/adapters` page say which mode
each family runs in.

**Phase 0 accounts still pending** (so the spikes have not run): the DocuSign developer
account, Zoho Desk free (India data centre), the Microsoft 365 tenant with its Entra app
and Teams channel (also hosting the Admin workbook on SharePoint), and the Render
environment values. Until they exist, nothing here has touched a real tenant.

### Drills and metrics

- `cfoil drills` runs every case of the edge-case register (spec §8: A1–A11, B1–B11,
  C1–C14, D1–D13, F1–F11, G1–G6, I1–I13 and the canaries) and prints case, journey, what it
  proves, pass/fail and evidence (receipts, intents by state). I10 has no drill yet and is
  listed as such.
- `cfoil faults` runs each adapter, the stand-ins and the real adapters against their
  doubles, 20 times per fault mode (reply dropped after send, timeout before send, 2xx with
  nothing sent, slow read-back) and counts duplicates created and lying replies caught,
  next to a control with no Find and no read-back.
- `cfoil metrics` writes [docs/METRICS.md](docs/METRICS.md): automation depth, human
  touches, model spend and external writes per completed workflow, time to ready, the fault
  counts, a consistency run (10 inputs × 20 runs) and the resignation-intent precision and
  recall. Every figure carries its method and inputs; all inputs are synthetic.

### Other Round 2 details

- **Darwinbox stand-in.** Served by `cfoil mocks` at `/darwinbox/` (POST, `api_key` header,
  errors as `{"status":0}` inside HTTP 200, as Darwinbox's public docs describe;
  `/api/demo/*` and `/_standin/quality` exist only in the stand-in). `cfoil serve` polls its
  delta feed (every 5 minutes; 30 seconds under `demo`); each change becomes an event with
  a stable key, so a re-delivered change is not ingested twice. A burst of more than 25
  events is held until HR Ops or HR Admin releases it from the In doubt page, under their
  name. The cursor follows the server's `updated_at` and does not move when a poll fails.
- **Contracts.** Each adapter declares its actions, write and identity fields, idempotency,
  read-back and evidence in `integrations/contracts/`; an argument outside the contract is
  refused before the ledger, and `cfoil check` checks a package's actions against the
  bindings.
- **Demo clock.** `CFOIL_DEMO_DATE` (yyyy-mm-dd) sets "today" for the rules; otherwise
  it is today in IST.
- **Data file policy.** TBO's HR workbook is never committed or copied into this
  repository (`*.xlsx` is gitignored) and tests use synthetic data only. Point
  `CFOIL_HRIS_XLSX` at your local copy, and run
  `go run ./cmd/cfoil hris-check` to see row counts, status counts and data-quality
  findings (IDs only, no names or values).

## Status: what is real here, and what is not

This is a hackathon prototype on synthetic data. Honestly separated:

**Working in this repository** — journeys A–D end to end on the stand-ins (above), with
change control; the real adapters built and tested against vendor-shaped doubles;
mandates bound to canonical request hashes with refusal on mismatch, browsable in a
mandates registry; the intent ledger with crash-safe claims; read-back with three
evidence levels; the in-doubt queue with model-drafted investigation summaries; clocks
with working-day arithmetic and a clocks board; kill switch; package check + two-person
activation; canaries; hash-chained receipts — each one a page of its own that recomputes
its hash on request — a separate signer with a countersignature history, export and the
10-check offline verifier; people pages with live target reads; real survey forms whose
submissions are receipts; global search; printable letter and settlement documents; a
public about page whose figures are read live from the chain, with footer pages for
security, privacy and credits that describe the product truthfully; the full web product.

**Deliberately simplified** — storage is append-only JSONL + replay (PostgreSQL is the
production design); the demo IdP is a persona picker + PIN (production design: OIDC
re-authentication with nonce = mandate hash); the durable-execution engine (DBOS/Temporal)
is replaced by a tick loop + ledger reconciliation; TargetSys stand-ins are ours — **TBO's
mock APIs are not published yet**, and when they are, the dispatcher points at them;
laptop-return tracking, PF/ESI, multi-entity and multi-tenant are out of scope; statutory
rules are demo fixtures flagged `needs_legal_confirmation` — not legal advice.

**Measured here** — [docs/METRICS.md](docs/METRICS.md), regenerated by `cfoil metrics`.

**Measured elsewhere, not here** — our design spikes (separate from this repo, 17 Nov):
read-back caught 82 of 82 false "created" replies (control: 0 of 82); 0 duplicate creates
across 275 mid-protocol process kills; the package checker found 80 of 82 planted defects
in 91 synthetic packages. Crash-stop faults only; not TBO's mocks; a target that commits
after our deadline is outside the stated fault model and can still duplicate.

## Prior art, credited

None of the building blocks is new to the world, and we say so: idempotency keys and
intent logs (mycelium-runtime; Anchor — 1st place, CockroachDB × AWS hackathon 2026, whose
protocol write-up we also credit for *attributable evidence* and the three-valued
verdict), request-bound signed approvals (the AP2 protocol; the counter-sign draft),
read-back verification (SailPoint IdentityIQ), canary probes (Overpass), statutory
deadline traces (Instanter), replay-gated activation (OneDecision), and the governed
action flow sketched in TBO's own brief (as in fellow PS2 designs TBO-Helm, HireLoop and
Karya). **What we add is the join**: read-back on every HR effect including final pay,
HR's own reserved list enforced on every path, legal clocks closed only by confirmed
receipts, and extensions that inherit the same guarantees.

We never claim "exactly once", "tamper-proof", "guaranteed" or "first".

## Repository map

```
cmd/cfoil            the binary: demo | serve | signer | mocks | check | verify | hris-check
                     | drills | faults | metrics
cmd/cfoil-signer     the signer as its own binary        cmd/cfoil-mocks   the stand-ins
cmd/verify-audit     the offline verifier
internal/core        canonical JSON + hashing, JSONL stores, receipt chain, intent ledger
internal/kernel      policy gate & mandates, rules & clocks, dispatcher & read-back,
                     step engine, packages & admission check, canaries, model router,
                     the AI service (Claude client, tool-calling loop, receipts)
internal/webapp      the product surface (server-rendered; one CSS file; no JS framework)
internal/mocksrv     TargetSys stand-ins with lie modes
internal/hris        Darwinbox stand-in: xlsx reader, parsing, quality report, API
internal/intake      HRIS events, stable keys, case IDs, poller + circuit breaker
internal/signersrv   the key-holding process              internal/audit    the 10 checks
internal/adapters    one adapter per system (stand-ins and real), contracts, bindings,
                     the fault injector and the fault-count harness, the sandbox spikes
internal/proof       cfoil drills / faults / metrics: runs the tests and reads their evidence
integrations/        bindings.json, contracts/ (loaded), contracts.real/ (built, not loaded)
extensions/          exits, onboarding, offers, milestones (packages as data)
policy/ rules/       reserved floor; cited rule pack, users, synthetic employees
```

## Team and tools

Team **Init to Win It** — Sonal Verma (lead), Ashwani Yadav, Arpita, Vaibhav Gupta,
Lakshay Bansal. Built with Go's standard library only. AI tools: Claude (Claude Code) was
used for research, drafting and writing this prototype's code under the team's direction;
see the Round 1 architecture brief for the full disclosure. License: to be chosen by the
team before publishing; no third-party code is vendored. The only vendored assets are
fonts, all SIL OFL 1.1 and self-hosted (Montserrat, Open Sans, IBM Plex Mono and Serif —
license text at
[internal/webapp/static/fonts/LICENSE.txt](internal/webapp/static/fonts/LICENSE.txt));
no font, script or style is ever loaded from a CDN. The interface follows TBO's own
public design language, measured from tbo.com and the TBOHolidays portal (their declared
Montserrat + #307FE2/#F36B21 brand tokens; the portal's Open Sans, navy #014693 chrome,
gold accents, card and input geometry) so the product reads as a native TBO back-office
tool; no TBO logo or mark is used.

## Deploying on Render (free tier)

- **Build command:** `go build -o cfoil ./cmd/cfoil`
- **Start command:** `./cfoil demo`   (one service: product + signer + stand-ins)
- **Environment:** set `CFOIL_AI_API_KEY` (and optionally `CFOIL_AI_MODEL` /
  `CFOIL_AI_FALLBACK`). Render injects `PORT` and `RENDER_EXTERNAL_URL` itself:
  cfoil binds `0.0.0.0:$PORT`, and a keep-alive goroutine pings its own public
  `/healthz` through Render's edge every 60s so the free instance never idles
  to sleep (tune with `CFOIL_KEEPALIVE_SECONDS`, minimum 20; point elsewhere
  with `CFOIL_KEEPALIVE_URL`; unset both locally and nothing pings).
- **Caveats:** the free instance has no persistent disk, so every deploy or
  restart starts a pristine receipt chain — fine for a judge demo. Keeping the
  service awake spends the ~750 free instance-hours a month, which fits exactly
  one always-on service. In any shared deployment set `CFOIL_SIGNER_TOKEN`
  (same value for cfoil and the signer).

## Split deployment: Vercel in front, Render behind

```
browser ── https://<your-app>.vercel.app ── Vercel (counterfoil_frontend: proxy)
                                               │  every path, same origin
                                               ▼
                               Render (this repo: Go binary)
                               renders the UI · runs the kernel · holds the receipts
```

1. Deploy **this repo** on Render (section above). Note the service URL,
   e.g. `https://counterfoil-backend.onrender.com`.
2. Deploy [`counterfoil_frontend`](https://github.com/NAME-ASHWANIYADAV/counterfoil_frontend)
   on Vercel and set that URL in its `vercel.json` (one line). Done — the whole
   product is served at your Vercel URL; sessions, forms and the live poller work
   unchanged because the proxy keeps everything first-party.
