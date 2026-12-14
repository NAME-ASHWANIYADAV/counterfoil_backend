# Counterfoil Round 2: execution plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task by task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Turn the design spec into working software, phase by phase. That means a modular adapter layer, a Darwinbox stand-in seeded from TBO's dummy data, and four journeys on real developer sandboxes (Zoho Desk, Entra/Outlook/Teams, DocuSign) and the Admin team's Excel sheet, with role-based access and HR-editable rules.

**Architecture:** Packages name vendor-neutral actions, and `integrations/bindings.json` routes each action family to an adapter. Each adapter (Go) has a JSON contract that declares its fields, its idempotency method and its read-back. The engine, intent ledger and receipts keep working as they do today. Find-before-send and deterministic case IDs keep restarts from creating duplicates.

**Tech stack:** Go 1.24+, standard library only. Server-rendered UI, as today.

**Spec:** [docs/superpowers/specs/2026-12-14-tbo-integration-design.md](../specs/2026-12-14-tbo-integration-design.md)

**How this plan is written:** at the team's request, the plan holds **no code**. Each task names its files, the interfaces it produces and consumes, the tests to write with their expected results, the commands to run, and when it counts as done. The code lives only in the codebase.

**Level of detail:** Phase 0 and Phase 1 are planned in full. Phases 2–7 are listed task by task here and get their own detailed plan when they start, because the Phase 2 spikes against the real APIs will change their details.

## Global constraints

- Go standard library only. No third-party modules.
- No secret in the repository, logs or receipts. Secrets live in Render's environment, and locally in the git-ignored `.env`.
- Secrets are **never shared on WhatsApp**. Use a password manager or a private note shared person to person.
- `TBO_Master_HR_Dummy_Data.xlsx` is never committed. It is read from `CFOIL_HRIS_XLSX`.
- Darwinbox and other third-party products are never reverse-engineered. Stand-ins follow public documentation only.
- Never claim "exactly once", "guaranteed", "tamper-proof", "first" or "only".
- All people and data are synthetic. Mail goes only to the team's allowlisted addresses.
- Work on branch `round2`, with one commit per task. Nothing is pushed without the team's approval.
- Commit messages carry no co-author trailer; Ashwani Yadav is the only author.
- After every task, `go vet ./...` and `go test ./...` must pass.
- Engineering bar: this is a production integration, not a prototype.
  - Every behaviour is written test-first.
  - Tasks run in batches; one review at the end of each phase, fixing real bugs only (changed 14 Dec at the team's request).
  - A task counts as done only on test and command output, never on a claim.

## File map (Phase 1)

| Path | Responsibility |
|---|---|
| `internal/adapters/adapter.go` | The `Adapter` interface and its value types |
| `internal/adapters/contract.go` | Loading and validating contracts; field allowlist; identity arguments |
| `internal/adapters/registry.go` | Bindings, adapter registration, action → adapter resolution |
| `internal/adapters/standin/` | Adapter for today's mock server (the protocol moved out of `dispatch.go`) |
| `internal/adapters/fault/` | Fault-injection wrapper around any adapter |
| `internal/adapters/adaptertest/` | In-memory fake adapter for tests (shared by adapter and kernel tests) |
| `integrations/bindings.json` | Family → adapter (Phase 1: everything → `standin`) |
| `integrations/contracts/standin.json` | Contract for the stand-in adapter |
| `internal/kernel/adapters.go` | Builds the registry from config; accessors |
| `internal/kernel/dispatch.go` | Modified: dispatch through the registry; Find-before-send; read-back that allows for lag |
| `internal/hris/` | XLSX reader, associate parsing, data-quality report, Darwinbox stand-in store, server and client |
| `internal/intake/` | Events, event keys, case IDs, poller with circuit breaker |
| `internal/core/clock.go` | Demo date (`CFOIL_DEMO_DATE`) |
| `cmd/cfoil/main.go` | Modified: mount the Darwinbox stand-in, HRIS config, `hris-check` command |

---

## Phase 0: accounts (team, 14–15 Dec, in parallel with Phase 1)

Each owner records the values listed below in the password manager under the environment-variable names shown. Phase 2 uses them. Nothing in Phase 1 waits for this phase.

### 0.1 DocuSign developer account
- [ ] Sign up for a free developer account at developers.docusign.com.
- [ ] Settings → **Apps and Keys**. Note the *API Account ID* (`CFOIL_DOCUSIGN_ACCOUNT_ID`) and the *User ID* (`CFOIL_DOCUSIGN_USER_ID`).
- [ ] Add an app, and note its *Integration Key* (`CFOIL_DOCUSIGN_INTEGRATION_KEY`).
- [ ] Under Authentication, generate an RSA key pair and save the private key (`CFOIL_DOCUSIGN_PRIVATE_KEY`; the whole PEM).
- [ ] Add the redirect URI `https://counterfoil-backend.onrender.com/oauth/docusign/callback`.
- [ ] Grant consent once, while signed in: open `https://account-d.docusign.com/oauth/auth?response_type=code&scope=signature%20impersonation&client_id=<INTEGRATION_KEY>&redirect_uri=<REDIRECT_URI>` and accept. (The page it lands on may show an error; that is fine, because consent is stored.)
- [ ] Connect (webhooks) is configured in Phase 4, once the endpoint exists.

### 0.2 Zoho Desk free (India data centre)
- [ ] Sign up for Zoho Desk Free at `desk.zoho.in` with a team-controlled email.
- [ ] Create a department named **IT**. Note its department ID (`CFOIL_ZOHO_DEPARTMENT_ID`).
- [ ] Try to add a single-line ticket custom field named **Counterfoil Ref**: Setup → Customization → Layouts and Fields → Tickets. Write down whether the free plan allows it. If it does not, we put the reference in the subject.
- [ ] Note the `orgId`, from Setup → Developer Space → API (`CFOIL_ZOHO_ORG_ID`).
- [ ] At `api-console.zoho.in`, create a **Self Client** and note its client ID and secret (`CFOIL_ZOHO_CLIENT_ID`, `CFOIL_ZOHO_CLIENT_SECRET`).
- [ ] Generate a code with scope `Desk.tickets.ALL,Desk.search.READ,Desk.basic.READ` and a 10-minute expiry.
- [ ] Exchange the code at once for a refresh token (`CFOIL_ZOHO_REFRESH_TOKEN`) with `POST https://accounts.zoho.in/oauth/v2/token`, passing `grant_type=authorization_code`, the client ID, the client secret and the code. If Zoho rejects a scope name, check its OAuth scope list and note the correct one.

### 0.3 Microsoft 365 tenant, Entra app and Teams
- [ ] Buy **one** Microsoft 365 Business Basic seat. This creates the tenant (`<org>.onmicrosoft.com`) together with its admin user. Entra ID Free comes with it, and no separate Azure account is needed.
- [ ] Create the service user `counterfoil.bot@<org>.onmicrosoft.com` and give it the seat. It is the sender mailbox and the Teams poster.
  - `CFOIL_GRAPH_SENDER` is this user's address.
  - `CFOIL_GRAPH_DOMAIN` is `<org>.onmicrosoft.com`.
- [ ] Register an app named **Counterfoil** at entra.microsoft.com → App registrations, single tenant.
  - Note the tenant ID and client ID (`CFOIL_GRAPH_TENANT_ID`, `CFOIL_GRAPH_CLIENT_ID`).
  - Create a client secret (`CFOIL_GRAPH_CLIENT_SECRET`).
  - Under Authentication, set "Allow public client flows" to **Yes**. Teams and the Admin sheet share one device-code login as the service user, because Graph accepts only delegated permission for both.
- [ ] API permissions → Microsoft Graph:

  | Type | Permissions |
  |---|---|
  | Application | `User.ReadWrite.All`, `User.RevokeSessions.All`, `Mail.Send`, `Mail.Read` |
  | Delegated | `ChannelMessage.Send`, `Files.ReadWrite.All`, `offline_access`, `User.Read` |

  `Files.ReadWrite.All` is needed because the Admin sheet sits in a SharePoint site, not in the service user's own OneDrive. Task 2.1 tries `Sites.Selected` (one site only) as the narrower option.

  Then **Grant admin consent**.
- [ ] Recommended: limit the app's mail access to the service mailbox only (Exchange "RBAC for Applications").
- [ ] In Teams, create the team **TBO People Updates** with a channel **Milestones**, and add the service user. Use "Get link to channel" to note the team ID and channel ID (`CFOIL_TEAMS_TEAM_ID`, `CFOIL_TEAMS_CHANNEL_ID`).
- [ ] **Admin sheet (on SharePoint, like TBO's).** Signed in as the M365 admin, create a SharePoint team site named **TBO Admin** and add the service user as a member.
  - In the site's **Documents** library, create the workbook `Admin Allocations.xlsx`.
  - In it, make one Excel **table** (Insert → Table) named `Requests`.
  - Its column headers, in this order: `Ref`, `Type`, `Associate ID`, `Name`, `Date`, `Location`, `Unit`, `Requested On`, `Request`, `Request Note`, `Status`, `Seat No`, `Card No`, `Done By`, `Done On`, `Admin Note`.
  - Share the workbook for editing with the team member who plays Admin in the demo ("specific people").
  - `CFOIL_ADMIN_SITE` is `<org>.sharepoint.com:/sites/TBOAdmin`, `CFOIL_ADMIN_SHEET_PATH` is `/Admin Allocations.xlsx`, and `CFOIL_ADMIN_SHEET_TABLE` is `Requests`.
- [ ] List the team-controlled test addresses that may receive mail (`CFOIL_MAIL_ALLOWLIST`, comma-separated). Pick one as the redirect inbox (`CFOIL_MAIL_REDIRECT`).

### 0.4 Render
- [ ] Environment → add every variable above. No value goes in the repository.
- [ ] Environment → **Secret Files** → upload `TBO_Master_HR_Dummy_Data.xlsx`. Set `CFOIL_HRIS_XLSX=/etc/secrets/TBO_Master_HR_Dummy_Data.xlsx`.
- [ ] Locally, put the same variables in `.env` at the repository root. It is already git-ignored.

**Phase 0 is done when** every value above sits in the password manager and on Render. The "hello" calls against each system are Task 2.1.

---

## Phase 1: foundation (15–16 Dec)

### Task 1.1: Characterization tests for today's dispatch

The refactor in 1.6 must not change behaviour. These tests pin down today's behaviour first, and they must pass on the **current** code before anything else changes.

**Files:**
- Create: `internal/kernel/testenv_test.go` (helpers)
- Create: `internal/kernel/dispatch_test.go`

**Interfaces (test helpers, package `kernel`):**
- `newTestApp(t) (*App, *httptest.Server)` does four things:
  - starts `mocksrv` on an `httptest.Server`, with a temp data dir seeded from `../../rules/employees.json`;
  - builds `New(Config)` with a temp `DataDir`;
  - points `SignerURL` at `http://127.0.0.1:1` (unreachable on purpose; appends still work);
  - uses the repository's `extensions`, `policy` and `rules` paths.
- `openTestCase(t, a, caseID, pkg, empID string) *core.Case` emits a `case.opened` receipt, the way `onboarding.go` does.
- `mockRecords(t, srv, collection, clientRef string) []map[string]any` reads the mock's own records.

**Tests to write** (all use the exits package's real step definitions, through `a.stepDef`):

| Test | Setup | Expected |
|---|---|---|
| `TestDispatchCreatesOneAttributedTicket` | Exit case for `EMP-1042`; run step `asset_ticket` | Intent `COMMITTED`, evidence `attributed`, exactly 1 ticket in the mock carrying `client_ref = Short(key)` |
| `TestDispatchTwiceSendsOnce` | Run `asset_ticket` twice | Still 1 ticket; the second run makes no new ledger entry |
| `TestDispatchLieModeGoesInDoubt` | `POST /admin/itsm/lie?on=1`, then run `asset_ticket` | Intent `IN_DOUBT`, one open in-doubt item, 0 tickets |
| `TestDisableIsAttributed` | Run step `disable` | `COMMITTED`; evidence `attributed` (the mock's `last_action_ref` equals our ref) |
| `TestReconcileFindsEffectAfterCrash` | Ledger `Begin` the intent, POST to the mock directly with our headers (a send, then a "crash"), then call `ReconcilePending` | `COMMITTED`, an `effect.reconciled` receipt, still 1 record |
| `TestCanaryLyingReplyHeld` | `RunCanaries("test")` | C6 `Held == true` |

- [ ] Step 1: write the helpers and the six tests.
- [ ] Step 2: run `go test ./internal/kernel -run "Dispatch|Disable|Reconcile|Canary" -v`. Expected: **all PASS on the unchanged code**. If one fails, the test is wrong; fix the test, not the code.
- [ ] Step 3: run `go test ./...`. Expected: PASS.
- [ ] Step 4: commit `test: pin down today's dispatch behaviour before the adapter refactor`.

**Done when:** six characterization tests pass on the unchanged code.

### Task 1.2: Adapter types and contracts

**Files:**
- Create: `internal/adapters/adapter.go`, `internal/adapters/contract.go`
- Create: `internal/adapters/contract_test.go`, `internal/adapters/testdata/*.json`

**Produces:**

**The interface.** `Adapter` has these methods:
- `Name() string`
- `Contract() Contract`
- `Find(ctx, core.Intent) (Record, bool, error)`
- `Send(ctx, core.Intent) (Reply, error)`
- `ReadBack(ctx, core.Intent, Reply) (Verdict, error)`
- `Health(ctx) Health`

**Value types:**

| Type | Fields |
|---|---|
| `Record` | `map[string]any` |
| `Reply` | `Status int`, `ID string`, `Body map[string]any` |
| `Verdict` | `State` (`applied`, `not_applied`, `unknown`), `Evidence` (`attributed`, `observed`, `reply_only`), `ExternalRef`, `Note` |
| `Health` | `OK bool`, `Mode string`, `Detail string`, `CheckedAt time.Time` |
| `Contract` | `Format` (`counterfoil.adapter/v1`), `Adapter`, `System`, `Mode` (`real` or `standin`), `Auth`, `Env []string`, `Actions map[string]ActionSpec`, `ReadFields []string` |
| `ActionSpec` | `IdentityFields`, `WriteFields []string`, `Idempotency` (`native_key`, `search_before_create`, `natural_key`, `convergent`), `ReadBack` (`by_id`, `by_ref`, `by_natural_key`, `state_probe`), `Evidence`, `LagSeconds int`, `Params map[string]string` |

**Functions:**
- `LoadContract(path) (Contract, error)`
- `(Contract) Validate() error`
- `(Contract) Spec(action) (ActionSpec, bool)`
- `(ActionSpec) CheckArgs(args map[string]any) error`, which returns a `*FieldError{Refused []string}`
- `(ActionSpec) IdentityArgs(args) map[string]any`. An empty `IdentityFields` means a copy of all the arguments.

**Tests:**

| Test | Expected |
|---|---|
| Valid contract loads | No error; `Spec("itsm.ticket.create")` found |
| Wrong `format` | `Validate` error names the format |
| Unknown `idempotency` or `read_back` value | Error names the action and the value |
| Action with empty `write_fields` | Error |
| `CheckArgs` with `salary` not in `write_fields` | `*FieldError` with `Refused == ["salary"]` |
| `IdentityArgs`, empty identity | Returns all arguments (an independent copy) |
| `IdentityArgs`, `["employee_id","kind"]` | Returns only those two keys |

- [ ] Step 1: write the tests. Run `go test ./internal/adapters -v`. Expected: FAIL (undefined).
- [ ] Step 2: implement the two files.
- [ ] Step 3: run the tests. Expected: PASS.
- [ ] Step 4: commit `feat(adapters): adapter interface and JSON contracts`.

### Task 1.3: Registry, bindings and the test fake

**Files:**
- Create: `internal/adapters/registry.go`
- Create: `internal/adapters/adaptertest/fake.go`
- Create: `internal/adapters/registry_test.go`, written as the external test package `adapters_test`, so that importing `adaptertest` causes no import cycle

**Consumes:** `Adapter`, `Contract` and `ActionSpec` from 1.2.

**Produces (test fake).** `adaptertest.Fake` is an in-memory adapter used by the adapter and kernel tests. Its knobs:
- `Records`, keyed by ref.
- `SendCount`.
- `Lie`: reply 201 and store nothing.
- `LagCalls int`: `ReadBack` reports `not_applied` for the first N calls after a send.
- `Contract`, which can be set.

**Produces:**
- `Bindings{Format string; Families map[string]string}`
- `LoadBindings(path) (Bindings, error)`
- `Family(action) string`: the text before the first dot.
- `NewRegistry(Bindings) *Registry`
- `(r) Register(Adapter) error`: a duplicate name is an error.
- `(r) Resolve(action) (Adapter, ActionSpec, error)`, with the sentinel errors `ErrUnboundFamily`, `ErrNoAdapter` and `ErrNoContractEntry`.
- `(r) Validate() error`: every bound adapter is registered.
- `(r) Adapters() []Adapter`, sorted by name.
- `(r) Adapter(name) (Adapter, bool)`.

**Tests:**

| Test | Expected |
|---|---|
| Resolve with a registered fake | Returns the fake and its spec |
| Unbound family | `errors.Is(err, ErrUnboundFamily)` |
| Bound, but the adapter's contract lacks the action | `ErrNoContractEntry` |
| Register the same name twice | Error |
| Binding names an unregistered adapter | `Validate` error names it |

- [ ] Step 1: write the tests. Expected: FAIL.
- [ ] Step 2: implement the registry and the fake.
- [ ] Step 3: PASS, then commit `feat(adapters): registry, family bindings and test fake`.

### Task 1.4: Stand-in adapter (today's mock protocol, moved)

**Files:**
- Create: `internal/adapters/standin/standin.go`, `internal/adapters/standin/standin_test.go`
- Create: `integrations/contracts/standin.json`, `integrations/bindings.json`

**Consumes:** the 1.2 types.

**Produces:** `standin.New(baseURL string, c adapters.Contract, httpClient *http.Client) *Adapter`, which implements `adapters.Adapter`.

**Behaviour.** This is a move of today's logic in `dispatch.go`. It must not be a rewrite.

| Method | What it does |
|---|---|
| `Send` | `POST base + Params["path"]` with a JSON body of the arguments, plus the headers `Idempotency-Key: <intent key>` and `X-Client-Ref: Short(key)` |
| `ReadBack` | `GET base/Params["collection"]?client_ref=<ref>`, with up to 3 tries 150 ms apart on transport or decode errors. The result is graded below. |
| `Find` | The same lookup by reference, without the probe. "Found" means exactly one record. |
| `Health` | `GET /healthz` |

How `ReadBack` grades what it reads:
- Exactly one record whose fields match the arguments (today's `fieldsMatch`, ignoring `status`) → `applied` / `attributed`.
- More than one record → `unknown`.
- None, and `Params["probe"]` is set (for example `/directory/users/{email}`, filled in from `Params["probe_field"]`) → read the record and compare its `status` with `Params["probe_status"]`. If it matches: `attributed` when `last_action_ref` equals our ref, otherwise `observed`.
- Otherwise → `not_applied`.

**Contract content.**
- **Actions:** `itsm.ticket.create`, `directory.disable`, `cards.revoke`, `payroll.stage`, `payroll.release` and `canary.create`. Each has an empty `identity_fields` (so intent keys stay exactly as today), plus `params` for path, collection and probe.
- **`write_fields`:** exactly the union of the keys `effectArgs` builds today: `employee_id`, `type`, `name`, `due`, `asset`, `email`, `card_id`, `payroll_id`, `monthly_gross_inr`, `start`, `amount_inr`, `period`, `status`, `probe`.

**Bindings.** `itsm`, `directory`, `cards`, `payroll` and `canary` are all bound to `standin`.

**Tests** run against `mocksrv` on an `httptest.Server`:

| Test | Expected |
|---|---|
| Send, then ReadBack, for a ticket | `applied`, `attributed`, `ExternalRef` like `TKT-0001` |
| Lie mode on | Send returns 201; ReadBack `not_applied` |
| `directory.disable` | ReadBack `attributed` through the probe |
| Directory user disabled earlier under another ref | `observed` |
| Find before any send / after a send | not found / found |
| Mock server stopped | ReadBack `unknown` with the transport error in `Note` |

- [ ] Step 1: write the tests. Expected: FAIL.
- [ ] Step 2: implement, and write both JSON files.
- [ ] Step 3: PASS, then commit `feat(adapters): stand-in adapter carrying today's mock protocol`.

### Task 1.5: Fault injector

**Files:** create `internal/adapters/fault/fault.go` and `internal/adapters/fault/fault_test.go`.

**Consumes:** `adaptertest.Fake` from 1.3, as the inner adapter in the tests.

**Produces:**
- `fault.Fault{Mode string; Delay time.Duration; Remaining int}`. The modes are `drop_reply_after_send`, `timeout_before_send`, `fake_success_no_send` and `slow_readback`. `Remaining > 0` makes the fault clear itself after N uses.
- `fault.Wrap(a) *Injector`, which implements `Adapter` with the inner adapter's name and contract.
- `(i) Set(Fault)`, `(i) Clear()`, `(i) Active() (Fault, bool)`.
- Injected errors wrap `fault.ErrInjected`.

**Tests:**

| Mode | Expected |
|---|---|
| `drop_reply_after_send` | Inner `SendCount == 1`; `Send` returns an error that wraps `ErrInjected` |
| `timeout_before_send` | Inner `SendCount == 0`; error |
| `fake_success_no_send` | `Reply.Status == 201`; inner `SendCount == 0` |
| `slow_readback`, Delay 200 ms | ReadBack takes ≥ 200 ms, then the inner verdict |
| `Remaining: 1` | The second call goes through untouched |

- [ ] Step 1: write the tests. Expected: FAIL.
- [ ] Step 2: implement the injector.
- [ ] Step 3: PASS, then commit `feat(adapters): fault injector`.

### Task 1.6: Kernel dispatches through the registry

**Files:**
- Create: `internal/kernel/adapters.go`
- Modify: `internal/kernel/app.go` (Config, App, New)
- Modify: `internal/kernel/dispatch.go`
- Modify: `internal/kernel/canary.go` (C6 definition)
- Modify: `cmd/cfoil/main.go` (`defaultCfg`)

**Consumes:** the registry (1.3), the stand-in (1.4) and the injector (1.5).

**Produces:**
- `Config.IntegrationsDir string`, holding `bindings.json` and `contracts/`.
- `Config.Registry *adapters.Registry`: an optional override used by tests. When nil, the registry is built from files.
- `buildRegistry(cfg) (*adapters.Registry, map[string]*fault.Injector, error)`. A factory switch maps `"standin"` to `standin.New(cfg.MocksURL, …)`, and every adapter is wrapped in an injector.
- `(a *App) Adapters() *adapters.Registry` and `(a *App) Fault(name string) (*fault.Injector, bool)`.
- `New` fails with a clear message if `Validate` fails.

**Changes in `dispatch.go`:**
- **`runEffect`:**
  - It resolves `(ad, spec)` through the registry. On error, it emits `effect.refused` with the reason and opens an in-doubt item ("no adapter bound for <action>").
  - Before touching the ledger, it calls `spec.CheckArgs(args)`. If that fails, it emits `effect.refused` ("field X is outside the <adapter> contract") and opens an in-doubt item. Nothing is written to the ledger (I9).
  - The intent key is built from `spec.IdentityArgs(args)`.
  - `Intent.Target` = the adapter name.
  - The `effect.dispatched` receipt gains `adapter` and `mode`.
- **`sendAndReadBack(in, def, firstSend)`** keeps its signature and its branch logic exactly. It uses `ad.Send` and `a.readBack`.
- **`readBack(in, def)`** keeps its signature (`investigate.go` and the reconciler call it) and delegates to `ad.ReadBack`.
- **Removed:** `observedLookup` and `fieldsMatch`, which now live in the stand-in.
- **Canary C6** uses `canary.create` through the registry.

**Tests:**
- Every Task 1.1 test, **unchanged**.
- New: `TestOutOfContractFieldRefused`, using a fake whose contract lacks one argument. Expected: an `effect.refused` receipt, no ledger entry, and one in-doubt item.
- New: `TestUnboundActionRefused`.

- [ ] Step 1: write the two new tests. Expected: FAIL.
- [ ] Step 2: do the refactor.
- [ ] Step 3: run `go test ./internal/kernel -v`. Expected: the **six characterization tests pass without edits**, and the new tests pass.
- [ ] Step 4: run `go vet ./... && go test ./...`. Expected: PASS.
- [ ] Step 5: commit `refactor(kernel): dispatch through adapter registry (no behaviour change)`.

**Done when:** `grep -n MocksURL internal/kernel/dispatch.go` finds nothing. `investigate.go` and `router.go` still read the mock directly; they move to adapters in Task 2.8.

### Task 1.7: Find-before-send and read-back that allows for lag

**Files:** modify `internal/kernel/dispatch.go`; extend `internal/kernel/dispatch_test.go`.

**Behaviour:**
- **Find-before-send.** After `Begin` returns `began == true` and before `Send`, call `ad.Find`.
  - On a hit: transition the intent to `COMMITTED` with `ExternalRef`, the contract's evidence, and the note "found a record carrying our reference; nothing was sent". Emit an `effect.found_existing` receipt and settle as done.
  - On a Find error: go on to Send only when `RetrySafe`; otherwise mark the intent in doubt.
- **`readBackWithLag`.** If the verdict is `not_applied` and `spec.LagSeconds > 0`, re-read with backoff (250 ms, doubling, capped at 4 s) until the lag window has passed. Only then conclude `not_applied`. This also delays the "2xx reply but no record" contradiction until the lag window ends.

**Tests** use `Config.Registry` with `adaptertest.Fake`:

| Test | Setup | Expected |
|---|---|---|
| `TestFindBeforeSendSkipsSend` | Fake already holds a record under the ref | `SendCount == 0`, `COMMITTED`, an `effect.found_existing` receipt |
| `TestRestartDoesNotDuplicate` | Run the effect, build a **new App over a fresh DataDir** with the same fake (simulating a Render disk wipe), and run the same case and step again | `SendCount == 1` in total |
| `TestLagThenApplied` | `LagCalls = 2`, `LagSeconds = 2` | `COMMITTED`, not in doubt |
| `TestLagExpiredInDoubt` | `Lie = true`, `LagSeconds = 1` | `IN_DOUBT` after ≥ 1 s |
| `TestIdentityFieldsReuseIntent` | Identity `["employee_id","kind"]`; run with `due = A`, then `due = B`, on the same case and step | One ledger key, `SendCount == 1` |

- [ ] Step 1: write the tests. Expected: FAIL.
- [ ] Step 2: implement.
- [ ] Step 3: run `go test ./...`. Expected: PASS, including the 1.1 tests.
- [ ] Step 4: commit `feat(kernel): find-before-send and lag-aware read-back`.

`TestRestartDoesNotDuplicate` holds only because the case ID is the same. Joiner cases get deterministic IDs in Task 1.12 (`intake.CaseID`).

### Task 1.8: `cfoil check` validates actions against the bindings

**Files:**
- Modify: `internal/kernel/pkg.go`
- Modify: `cmd/cfoil/main.go` (`checkMain`)
- Modify: `internal/kernel/kernel_test.go`

**Produces:** `CheckManifestWith(m, isReserved, resolve func(action string) error) CheckResult`. A finding with rule `unbound-action` (severity error) is raised for every effect action, except `internal` targets, that does not resolve. `CheckManifest` stays as a wrapper with no resolver, so the existing hostile-package test is untouched. `RunCheck` and `checkMain` pass the registry's resolver.

**Tests:**

| Test | Expected |
|---|---|
| Package with `hr.unknown.thing` | An `unbound-action` error; no certificate |
| `extensions/exits` and `extensions/onboarding` with the Phase 1 bindings | 0 errors |

- [ ] Steps: failing tests → implement → PASS → commit `feat(check): refuse actions with no bound contract`.

### Task 1.9: XLSX reader (standard library)

**Files:** create `internal/hris/xlsx.go` and `internal/hris/xlsx_test.go`.

**Produces:**
- `ReadSheet(path, sheet string) (header []string, rows []map[string]string, err error)`
- `ReadSheetFrom(r io.ReaderAt, size int64, sheet string) (...)`

**How it reads.** It resolves the sheet through `xl/workbook.xml` and `xl/_rels/workbook.xml.rels`. It handles cell types `s` (shared strings), `inlineStr`, `str` and plain numbers (raw text), and sparse rows (a missing cell becomes `""`). Header cells are trimmed. It is built only on `archive/zip` and `encoding/xml`.

**Tests.** The test builds a small workbook in memory with `archive/zip`. It is synthetic, with no TBO rows.

| Test | Expected |
|---|---|
| Shared and inline strings | Resolved text |
| Numeric cell `49990` | `"49990"` (text, no float formatting) |
| Row missing column C | `row["C header"] == ""` |
| Unknown sheet name | Error lists the available sheets |

- [ ] Steps: failing tests → implement → PASS → commit `feat(hris): stdlib xlsx sheet reader`.

### Task 1.10: Associate records, strict dates and data quality

**Files:** create `internal/hris/associate.go`, `internal/hris/quality.go` and `internal/hris/associate_test.go`.

**Produces:**

**`Associate`** has these fields:
- `ID`, `Name`, `Status`, `ContractType`
- Dates: `DOJ`, `GroupDOJ`, `DOB`, `DateOfExit`, `SeparationApproved`, `NoticeStart`, `AddedDate`, `LastLogin`. All are `time.Time`; zero means missing.
- `WorkEmail`, `PersonalEmail`, `L1ManagerID`, `L2ManagerID`, `L0Unit`, `L1Unit`, `L2Unit`, `Band`, `Location`
- `IsOnNotice`, `IsTerminated` (bool)
- `SeparationRevokeReason`, `SeparationCategory`
- `Raw map[string]string`

**Other types and functions:**
- `Issue{AssociateID, Column, Value, Problem string}`.
- `ParseAssociate(row) (Associate, []Issue)`. Column formats: `dd-mm-yyyy` for the date columns, `dd-Mon-yy` for `Notice Period Start Date`, and `dd-mm-yyyy hh:mm` for `Last Login`. Booleans are `Yes`/`No`. Blank is "missing", which is not an error. Any other value is an issue.
- `LoadWorkbook(path) (map[string]Associate, []Issue, error)`. A duplicate Associate ID is an issue.
- `StaleReport(assocs, today time.Time) []Issue`, which flags:
  - a pending joiner whose DOJ is before `today`;
  - a person on notice whose exit date is before `today`;
  - a person on notice who also has a revoke reason (S12).

**Tests:**

| Input | Expected |
|---|---|
| `29-02-1992` | Valid date |
| `31-02-2000` | Issue, `Problem` mentions an invalid date |
| Blank DOB | Zero time plus a "missing" issue |
| `07-Oct-26` in Notice Period Start Date | 2026-10-07 |
| `03-12-2026 20:41` in Last Login | Parsed with time |
| `Maybe` in Is On Notice | Issue |
| On notice + revoke reason | `StaleReport` flags it |
| Pending, DOJ 2026-11-13, today 2026-12-04 | Flagged |

- [ ] Steps: failing tests → implement → PASS → commit `feat(hris): strict associate parsing and data-quality report`.

### Task 1.11: Darwinbox stand-in (store, API, client)

**Files:**
- Create: `internal/hris/store.go`, `internal/hris/server.go`, `internal/hris/client.go`
- Create: `internal/hris/store_test.go`, `internal/hris/server_test.go`

**Produces:**

**Store:**
- `NewStore(map[string]Associate, now func() time.Time) *Store`
- `(s) Get(id) (Associate, bool)`
- `(s) Delta(since time.Time) []Associate`, ordered by UpdatedAt ascending
- `(s) UpdatedAt(id) time.Time`

**Mutations.** Each one bumps UpdatedAt, and an invalid transition returns an error.

| Mutation | Effect | Allowed when |
|---|---|---|
| `SetDOJ(id, date)` | Changes the DOJ | — |
| `Withdraw(id)` | Pending → Inactive | Status is Pending |
| `ApproveSeparation(id, approvedOn, exit)` | Puts the person on notice | — |
| `RevokeSeparation(id, reason)` | Clears the notice | — |
| `Terminate(id, date)` | Sets `IsTerminated` and the exit date | — |

**HTTP server:** `NewServer(store, apiKey, quality []Issue) http.Handler`, mounted at `/darwinbox/`.

| Route | Behaviour |
|---|---|
| `POST /darwinbox/api/employees/delta` | Body `{"updated_since": RFC3339}` |
| `POST /darwinbox/api/employee` | Body `{"associate_id": …}` |
| `POST /darwinbox/api/demo/{mutation}` | **Stand-in only**; labelled so in the response |
| `GET /darwinbox/_standin/quality` | Our data-quality report |

- Successful responses use the envelope `{"status":1,"data":…}`.
- Errors come back **inside HTTP 200** as `{"status":0,"message":…}`: a wrong `api_key` header, a bad body, or an unknown ID.
- A non-POST request to `/api/` returns 405.

**Client:**
- `NewClient(baseURL, apiKey string, hc *http.Client) *Client`.
- `(c) Delta(ctx, since) ([]Associate, error)` and `(c) Get(ctx, id)`.
- `status: 0` becomes `*RemoteError{Message}` (S3).

**Tests:**

| Test | Expected |
|---|---|
| Delta after a mutation | Only the mutated record, newest last |
| `Withdraw` on an Active person | Error |
| Wrong api key | HTTP 200, `status 0`; the client returns `*RemoteError` |
| `GET /darwinbox/api/employee` | 405 |
| Client round trip on `httptest` | Records equal the store's |

- [ ] Steps: failing tests → implement → PASS → commit `feat(hris): Darwinbox stand-in store, API and client`.

### Task 1.12: Intake (events, keys, case IDs, poller, circuit breaker)

**Files:**
- Create: `internal/intake/events.go`, `internal/intake/poller.go`, `internal/intake/intake_test.go`
- Create: `internal/kernel/hris.go`, and add `case "hris.event"` and `case "hris.events.released"` to `apply` in `app.go`
- Create: `internal/kernel/hris_test.go`

**Produces:**

**Events.**
- `Event{Key, Type, AssociateID string; Data map[string]any; Observed time.Time}`.
- Types: `joiner.pending`, `joiner.doj_changed`, `joiner.withdrawn`, `separation.approved`, `separation.lwd_changed`, `separation.revoked`, `separation.terminated`.
- `Diff(prev *hris.Associate, cur hris.Associate) []Event`. A nil `prev` means first sight: Pending with a DOJ gives `joiner.pending`; on notice gives `separation.approved`.
- `EventKey(type, id, value string) string`: a short canonical hash, so the same change always gets the same key (S1).
- `CaseID(ev Event) string`: `JOIN-<id>`, or `EXIT-<id>-<yyyymmdd of SeparationApproved>`.

**Poller.**
- `Poller{Source interface{ Delta(ctx, time.Time) ([]hris.Associate, error) }; Overlap time.Duration (2m); BreakerLimit int (25); Emit func(Event) error; Hold func([]Event) error; Seen func(key string) bool}`.
- `(p) PollOnce(ctx) (int, error)`:
  1. Fetch since `cursor − overlap`.
  2. Diff against the snapshot.
  3. Drop keys already seen.
  4. If there are more than `BreakerLimit` events, call `Hold` with all of them (S8); otherwise call `Emit` for each one.
  5. Advance the cursor only after success. On a source error the cursor does not move (S2).
- `(p) LastSuccess() time.Time`, used for the stale banner.

**Kernel.**
- `(a *App) IngestEvent(ev) error` emits an `hris.event` receipt with the key, type, associate ID, case ID and data. A key that has already been seen is a no-op.
- The seen keys are rebuilt on replay, so a restart does not re-ingest.
- `(a *App) HeldEvents() []intake.Event` and `(a *App) ReleaseHeld(by string) error` emit `hris.events.released` (actor type human).
- `Config.HRISURL`, `Config.HRISKey` and `Config.HRISPollEvery` (default 5 min; the demo uses 30 s).
- `Start` launches the poller only when `HRISURL` is set.

**Tests:**

| Test | Expected |
|---|---|
| First sight: Pending with a DOJ | One `joiner.pending`; `CaseID == "JOIN-59729"` |
| DOJ changed | `joiner.doj_changed` with old and new in Data |
| Pending → Inactive | `joiner.withdrawn` |
| Revoke reason set | `separation.revoked` |
| Same delta polled twice | No new events |
| Source returns an error | Cursor unchanged; error returned |
| 30 events, limit 25 | `Hold` called with 30; `Emit` never called |
| Kernel: ingest the same key twice | One `hris.event` receipt |
| Kernel: new App over the same DataDir | Seen keys restored; re-ingest is a no-op |

- [ ] Steps: failing tests → implement → PASS → commit `feat(intake): HRIS events, deterministic case IDs, poller with circuit breaker`.

### Task 1.13: Wiring, demo clock, `hris-check`, docs

**Files:**
- Create: `internal/core/clock.go`, `internal/core/clock_test.go`
- Modify: `cmd/cfoil/main.go`, `.env.example`, `README.md`

**Produces:**

**Demo clock.**
- `core.DemoToday() (time.Time, error)` returns the date in `CFOIL_DEMO_DATE` (`YYYY-MM-DD`) if it is set; otherwise today's date in IST.
- An invalid value is an error, and `serve` refuses to start on it.

**`MocksMain`.**
- When `CFOIL_HRIS_XLSX` is set: it loads the workbook, builds the store, and mounts `hris.NewServer` at `/darwinbox/`, ahead of the mock server's handler. The API key comes from `CFOIL_HRIS_API_KEY`, default `standin-key` (documented as stand-in only).
- When it is not set: the stand-in serves an empty store, and the quality endpoint says "no workbook configured".

**`serveMain`.** Sets `HRISURL = http://127.0.0.1:7072/darwinbox` and `HRISKey`.

**`cfoil hris-check <xlsx>`.** Prints:
- row count;
- counts by status;
- missing DOB count;
- 29 February birthdays;
- issues grouped by column and problem;
- `StaleReport` for `DemoToday()`.

**Docs.**
- `.env.example` lists every new variable name, with no values.
- `README.md` gets a short "Integrations (Round 2)" section: bindings, contracts, stand-in vs real, and the data file policy.

**Tests:**
- Clock: env set, unset and invalid.
- Manual check against the real file (it is not in tests, because the file is not in the repository): run `go run ./cmd/cfoil hris-check "C:/Users/HP/Downloads/TBO_Master_HR_Dummy_Data.xlsx"`. Expected:
  - 1,951 rows;
  - Active 866, Inactive 1,080, Pending 5;
  - 2 missing DOB;
  - 1 born on 29 February;
  - Associate 53264 flagged as contradictory.

- [ ] Steps: failing tests → implement → PASS → manual check → commit `feat: mount Darwinbox stand-in, demo clock and hris-check`.

### Task 1.14: Phase 1 gate

- [ ] Run `go vet ./... && go test ./...`. Expected: all PASS.
- [ ] Run `CFOIL_HRIS_XLSX=<path> go run ./cmd/cfoil demo -reset`. Then walk the exit journey in DEMO.md in the browser:
  - the ₹1 tamper is refused;
  - lie mode gives an in-doubt item;
  - all 7 canaries hold.
- [ ] Export from the audit room, then run `go run ./cmd/verify-audit -dir export`. Expected: 10/10 checks pass.
- [ ] After the first poll, the receipts show `hris.event` entries: 5 `joiner.pending`, and the on-notice people as `separation.approved`, except contradictory records, which appear in the quality report.
- [ ] Review with the team. The push to `origin/round2` and the Render deploy happen **only with the team's approval**.

---

## Phases 2–7: task lists

Each phase starts by writing its detailed plan with the writing-plans skill, using what the earlier phases taught us. The tasks below fix the scope and order.

### Phase 2: real adapters (16–17 Dec)
- **2.1 Spikes** (needs Phase 0). Integration-tagged tests (`-tags integration`) prove the following, and the results are written to `docs/superpowers/notes/2026-12-16-spikes.md`:

  | System | What the spike proves |
  |---|---|
  | Zoho | Create, search by ref and get a ticket; measure the search-index lag; whether custom fields work on the free plan |
  | Graph users | Create, get, patch and delete a user; measure the replication lag |
  | Graph mail | `sendMail`, then find the message in Sent Items by an extended property |
  | Teams | Delegated post to a channel via device code |
  | Admin sheet | With the same delegated login: resolve the SharePoint site and its drive; add a row to `Requests`; find it again by `Ref` after Admin has sorted the table; write while the file is open in Excel for the web; check whether `Sites.Selected` alone is enough |
  | DocuSign | JWT login; create an envelope with a custom field; list status changes by that field; verify the Connect HMAC |

- **2.2 OAuth token manager** (`internal/adapters/oauth`): client credentials, refresh token and JWT bearer (RS256 with `crypto/rsa`). It caches tokens and refreshes once on a 401 (I1). `invalid_grant` turns the adapter's health red (I2).
- **2.3 `zoho_desk` adapter** and contract: search-before-create, a subject-tag fallback, a credits meter (I3), and the lag declared in the contract (I6).
- **2.4 `entra` adapter**: `directory.account.create/enable/disable/delete`, `directory.sessions.revoke`, and the `directory.disable` alias. Includes the UPN naming rule and the conflict rule (A8, S11).
- **2.5 `outlook` adapter** (`mail.send`): ref in an extended property; recipient redirect and allowlist (O2).
- **2.6 `teams` adapter** (`chat.post`) and the `cfoil auth m365` device-code command. It signs in once as the service user, with the delegated scopes for Teams and the Admin sheet, and writes the refresh token only to the local `.env`; the team copies it to Render. It never prints or logs the token.
- **2.7 `docusign` adapter**: `esign.envelope.create/void/correct`, status read-back, and a hash of the combined PDF.
- **2.8 `admin_excel` adapter** and contract for the `cards` family: `cards.issue`, `cards.update`, `cards.cancel` and `cards.revoke`.
  - The workbook is addressed by SharePoint site and path, both from config.
  - Find by `Ref` before adding a row.
  - `write_fields` lists only Counterfoil's columns (spec §3.5).
  - Read-back takes `Status`, `Seat No` and `Card No` from Admin's columns. Evidence is `observed`.
  - Never deletes a row.
- **2.9 Adapter health page**, a mode banner, and `mode` on receipts (I13). The investigation tool and `router.go` read through adapters.
- **2.10 `cfoil seed-entra`** creates accounts for the people on notice and a few active employees (O3).
- **Gate:** the I1–I13 drills pass against the sandboxes, and the bindings switch `itsm`, `directory` and `cards` to the real adapters.

### Phase 3: joiner readiness (17–18 Dec)
- 3.1 Working-day calendar (Gurugram holidays in config) and a scheduler whose timers are receipts, so they survive a restart.
- 3.2 Escalation ladder: T, T+1, T+2 (owner + L1 head) and T+3 (HR Ops board); configurable; never approves by silence.
- 3.3 Joiner package v2 with vendor-neutral actions (spec §5A) and kit rules from config (A9, S13).
- 3.4 Intake event → `JOIN-<id>` case, with the late-joiner path (A7), tasks from T−10 (A10) and a holiday flag (A6).
- 3.5 DOJ change → update intents (`itsm.ticket.update`) and re-planned timers (A1).
- 3.6 Withdrawal → compensations, each with a receipt (A2). Rehire with an old account → in doubt (A11).
- 3.7 Seat and card request: an `Issue` row in the Admin sheet, plus a Teams/mail note to Admin.
  - A DOJ change updates the row's `Date` (A1). A withdrawal sets `Request = Cancelled` (A2).
  - The row's due date comes from config. Default: DOJ−2 working days. After that the escalation ladder runs.- 3.8 Readiness board UI, with Admin's open rows, `Cannot do` rows (F9) and card-number clashes (F7).
- 3.9 Drills A1–A11 and F1–F11.

### Phase 4: e-signature (18–19 Dec)
- 4.1 Versioned HTML offer template and rendering.
- 4.2 Maker and checker under RSV-2, with the mandate bound to the document hash (B1).
- 4.3 Envelope dispatch through the `esign` binding, with Find by custom field (B4).
- 4.4 `/hooks/docusign`: HMAC verification (B7) and an idempotent handler (B3). Adds the injector's `duplicate_webhook` mode.
- 4.5 Sweep every 20 minutes, at most once per 15 minutes per envelope (B2, B10).
- 4.6 Signed PDF stored with its hash (B9).
- 4.7 Declined, expired, bounced, withdrawn and revised flows (B5, B6, B8, B11).
- 4.8 Darwinbox write-back (`hris.offer.update`): bind the `hris` family to a Darwinbox stand-in adapter. The resulting `joiner.pending` event starts Journey A.
- 4.9 Drills B1–B11. Configure DocuSign Connect to the Render URL.

### Phase 5: milestones (19–20 Dec)
- 5.1 Month-day index and the daily 09:00 IST scan; catch-up until 23:59 (C7).
- 5.2 Event rules in config: types, offsets, audience and channel; 29 February rule (C4); service years from DOJ (C5).
- 5.3 Eligibility at send time: status, opt-out, contract type and `accountEnabled` (C2, C3, C10, C12).
- 5.4 Versioned templates, with day and month only (C11, C13).
- 5.5 Personal mail, plus one Teams digest per day (C8, C9, C14).
- 5.6 Ledger key person + event + year (C1); a skipped-and-reported list (C6).
- 5.7 Drills C1–C14.

### Phase 6: exit, access and change control (20–21 Dec, feature freeze)
- 6.1 Exit effects bound to Entra, Zoho and the Admin sheet; access off at 18:00 on the LWD, or at once on termination (D9); revoke as its own step (D10); a `Revoke` row for the access card; one read-back at LWD+1.
- 6.2 Laptop return as a two-event obligation; F&F never waits for it (D2, D12).
- 6.2a `mynd_payroll` adapter and contract, in stand-in mode only (D-10).
  - `payroll.stage` submits the F&F input with our ref; `payroll.release` still needs the RSV-6 mandate.
  - Read-back is the status by ref: Received, Processed, Paid or Rejected, with MYND's statement number.
  - A `Rejected` status goes to the F&F owner with MYND's reason, and the clock keeps running (D13).
  - The binding switches `payroll` to `mynd_payroll`. The screen and the receipts say "stand-in".
- 6.3 Clearance board.
- 6.4 HRIS events for LWD change, revoke and termination → case updates (D7, D8). A leaver's tasks are reassigned (D11).
- 6.5 IT and Admin roles; `policy/fields.json`; a server-side filter; the field-leak test (G6).
- 6.6 Personas mapped to rows of the dummy file.
- 6.7 HR rule editor (milestone events, templates, escalation timings, kit rules, holidays, approvers, allowlist) → package versions, dry-run, two-person activation and rollback (G5).
- 6.8 Rehearse the probation reminder as the live extension test.
- 6.9 Drills D1–D13 and G1–G6.

### Phase 7: proof (22–23 Dec; submit by 12:00 on 24 Dec)
- 7.1 `cfoil drills`: one command runs every drill and prints the table for the metrics slide.
- 7.2 Fault-injection duplicate counts per real adapter; lying-reply catch rate.
- 7.3 Consistency test (10 inputs × 20 runs) and the resignation-intent precision/recall set.
- 7.4 Metrics: automation depth per journey, ₹ per completed workflow, human touches, time to ready. Each figure states its method.
- 7.5 `docs/DEVELOPER_GUIDE.md`: a new workflow (package) and a new system (adapter + contract + binding).
- 7.6 README update; draw.io diagram update (drop the +7/+30 re-checks, show Admin's Excel sheet as a connected system, show live statuses); deck numbers.
- 7.7 Sync the `counterfoil_frontend` mirror. Push and submit **with the team's approval**.

## Cut order (if time runs short)

1. Teams digest (mail only).
2. "Sign in with Microsoft" (stretch).
3. Dry-run polish.
4. C8 and C14.

Journeys A and B are never cut.
