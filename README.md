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
`CFOIL_AI_API_KEY` (a Google Gemini API key). Without it the product runs whole on
rules — and says so.

Useful commands:

```
go run ./cmd/cfoil check extensions/onboarding    # package admission check (REFUSED / PASS + certificate)
go run ./cmd/verify-audit -dir export             # offline audit: 10 checks, no network, no database
go test ./...                                     # targeted tests: hashes, ledger, clocks, checker
```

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

## The exit journey (19 steps, 2 reserved decisions)

Agents and rules run 15 of the 19 steps; a named manager accepts the resignation and fixes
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
  onboarding), the duplicate-hire check reads the directory live, the offer is a reserved
  decision (RSV-2) with its own mandate, and the provisioning effects walk the same
  warrant path to `attributed`. Two journeys, one kernel, zero core files changed.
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

The provider is the **Google Gemini API** (`CFOIL_AI_API_KEY` in `.env`; see
[.env.example](.env.example)). The models were chosen from the provider's live model
list by *measured* capability on this product's needs — verified function calling, a
grounded tool round-trip, schema-constrained JSON, interactive latency — not by version
number: primary `gemini-2.5-flash`, fallback `gemini-3.5-flash-lite` on rate limits and
5xx (both overridable via `CFOIL_AI_MODEL` / `CFOIL_AI_MODEL_FALLBACK`). The key is read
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

## Integrations (Round 2)

- **Bindings.** [integrations/bindings.json](integrations/bindings.json) maps each action
  family (itsm, directory, cards, payroll, canary) to an adapter. Today every family is
  bound to `standin`; pointing a family at a real system is a bindings change, not a code
  change in the engine.
- **Contracts.** Each adapter declares a contract in `integrations/contracts/` (actions,
  write and identity fields, idempotency, read-back, evidence). The kernel refuses to
  start when a binding names an adapter that is not registered, and `cfoil check`
  checks a package's actions against the bindings.
- **Stand-in vs real.** Darwinbox is TBO's system of record for people. Here it is a
  stand-in served by `cfoil mocks` at `/darwinbox/` (POST, `api_key` header, errors as
  `{"status":0}` inside HTTP 200, as Darwinbox's public docs describe; `/api/demo/*` and
  `/_standin/quality` exist only in the stand-in). `cfoil serve` polls its delta feed
  (every 5 minutes; 30 seconds under `demo`); each change becomes an event with a stable
  key, so a re-delivered change is not ingested twice. A burst of more than 25 events is
  held; HR Ops or HR admin releases it from the In doubt page, and the release is receipted
  under their name. The poller's cursor follows the server's `updated_at`
  and does not move when a poll fails.
- **Demo clock.** `CFOIL_DEMO_DATE` (yyyy-mm-dd) sets "today" for the rules; otherwise
  it is today in IST.
- **Data file policy.** TBO's HR workbook is never committed or copied into this
  repository (`*.xlsx` is gitignored) and tests use synthetic data only. Point
  `CFOIL_HRIS_XLSX` at your local copy, and run
  `go run ./cmd/cfoil hris-check` to see row counts, status counts and data-quality
  findings (IDs only, no names or values).

## Status: what is real here, and what is not

This is a hackathon prototype on synthetic data. Honestly separated:

**Working in this repository** — both journeys end to end on the stand-ins: the 19-step
exit and the 16-step onboarding (opened from a signed offer after two-person activation);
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
cmd/cfoil-signer     the signer as its own binary        cmd/cfoil-mocks   the stand-ins
cmd/verify-audit     the offline verifier
internal/core        canonical JSON + hashing, JSONL stores, receipt chain, intent ledger
internal/kernel      policy gate & mandates, rules & clocks, dispatcher & read-back,
                     step engine, packages & admission check, canaries, model router,
                     the AI service (Gemini client, tool-calling loop, receipts)
internal/webapp      the product surface (server-rendered; one CSS file; no JS framework)
internal/mocksrv     TargetSys stand-ins with lie modes
internal/hris        Darwinbox stand-in: xlsx reader, parsing, quality report, API
internal/intake      HRIS events, stable keys, case IDs, poller + circuit breaker
internal/signersrv   the key-holding process              internal/audit    the 10 checks
extensions/          exits (19 steps) + onboarding (16, ships inactive)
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
