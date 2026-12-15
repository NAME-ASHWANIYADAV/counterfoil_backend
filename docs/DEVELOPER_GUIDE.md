# Developer guide

How to add a workflow and how to add a system. Paths are relative to the repository root. Go 1.24, standard library only.

```
extensions/<name>/package.json   a workflow, as data
policy/reserved.json             the reserved decisions (a floor HR can add to, never remove)
rules/*.json                     rule sets HR edits through the rule editor (versions, two people)
integrations/bindings.json       action family -> adapter (in force)
integrations/contracts/          contracts loaded at start (stand-ins today)
integrations/contracts.real/     the real adapters' contracts (not loaded until the switch)
internal/kernel/                 engine, gate, ledger, dispatcher, packages, change control
internal/adapters/<name>/        one adapter per system
```

## 1. A new workflow (a package)

A workflow is one JSON file: steps, the effect each step has on another system, and how each effect is read back. No code is loaded with it. It runs only after it passes the admission check and two different people activate exactly the certificate hash the check printed.

### 1.1 Write the package

```json
{
  "format": "counterfoil.package/v1",
  "name": "probation",
  "version": "1.0.0",
  "service_line": "Probation reviews",
  "description": "...",
  "schedule": {"each": "employee", "date_from": "join_date", "add_months_rule": "probation.months",
               "days_before": 7, "fact": "probation_end", "basis_fact": "probation_basis"},
  "steps": [
    {"id": "review", "n": 1, "title": "Probation review", "kind": "human_input", "role": "manager", "escalate": true, "auto": false},
    {"id": "close", "n": 2, "title": "Case closed", "kind": "rule", "impl": "close_case", "auto": true, "depends_on": ["review"]}
  ]
}
```

That is `docs/rehearsal/probation-reminder.package.json`, the worked example (test: `internal/kernel/probation_test.go`).

Step fields (`StepDef` in `internal/kernel/pkg.go`):

| Field | Meaning |
|---|---|
| `kind` | `agent`, `rule`, `approval`, `effect` or `human_input` |
| `impl` | the registered function an `agent` or `rule` step runs (see 1.4) |
| `reserved`, `approver_role` | for `approval`: the RSV id from `policy/reserved.json` and who decides |
| `role` | for `human_input`: the role that owns the task; `escalate: true` runs the escalation ladder (`rules/escalation.json`) |
| `depends_on` | step ids that must be done (or skipped by design) first; cycles are refused |
| `at` | `lwd` (the LWD cut-off), `doj`, or `doj-N` (N working days before the joining date) |
| `optional`, `requires`, `trigger` | optional by design (the exit survey); eligibility the case must hold (`kit`, `account`), else skipped; run once per named event |
| `effect` | for `effect`: `action`, `target`, `read_back` (`strategy` attributed, observed, or none with a `justification`), `required_evidence`, `retry_safe`, `reversibility` |

`args_from` is parsed but not used by this build: an effect's arguments are built by the kernel per action (1.4).

### 1.2 Check it

```
go run ./cmd/cfoil check extensions/<name>
```

The check (`CheckManifestWith`, `internal/kernel/pkg.go`) refuses:

| Code | Refused |
|---|---|
| E0 | a format other than `counterfoil.package/v1` |
| E1, E2 | a step with no id, a duplicate id, an unknown kind |
| E3 | an approval without its RSV id and approver role, or marked `auto` |
| E4 | approval by silence or timeout (`approve_if_silent`, `timeout_approve_hours`) |
| E5, E6, E7 | an effect without its declaration, its read-back strategy (or a justification for `none`), or its required evidence |
| E8 | an effect whose action is reserved but that does not depend on its approval step |
| E9 | a dependency on an unknown step, or a cycle |
| unbound-action | an action no bound contract declares (`integrations/bindings.json`) |

Warnings: W1 (no read-back: the step can only ever reach reply-only evidence), W2 (no title). A pass prints the certificate hash.

### 1.3 Activate it (two people)

Two ways, both receipted:

- **As a folder.** Put it at `extensions/<name>/package.json`. It loads inactive at start. HR Admin runs the check and activates in *Controls → Service packages*; a second, different person confirms (`App.Activate(name, proposer, confirmer)`; one person twice is refused). The core does not change; `git status` shows only the new folder.
- **Through the rule editor, at run time.** HR Ops pastes the package in the editor (`App.ProposeChange(maker, "package", name, doc)`). The proposal is checked, carries a diff and a dry run (for a scheduled package: who would get a case, and on which date), and records the version in force. It goes live only when HR Admin, never the maker, confirms the exact hash with their PIN (`App.ConfirmChange`); a proposal made on a version no longer in force is refused. Rollback is a new version proposed and confirmed the same way (`ProposeRollback`).

New cases take the new version; a running case keeps the version stamped when it opened.

### 1.4 What still needs code

A package can use only what the kernel already has. These need a code change and a review, and the package is then no longer data alone:

- **A new `impl`.** Registered in `App.runImpl` (`internal/kernel/engine.go`): `records_check`, `disclosure_screen`, `notice_calc`, `kit_rule`, `approval_pack`, `confirm_clocks`, `clearance`, `ff_compute`, `admin_row`, `payroll_status`, `esign_watch`, `esign_document`, `deadline_monitor`; `close_case` is handled by the engine itself.
- **A new action, or a new package sending an existing one.** `App.effectArgs` (`internal/kernel/dispatch.go`) builds the typed arguments per action (and per package where they differ). Dates, money and identifiers come from rules and facts, never from model text.
- **A new schedule kind.** `schedule.go` supports `each: employee` from `join_date` only.
- **A new reserved decision.** Add it to `policy/reserved.json` (the floor can grow, never shrink).

### 1.5 Test it

- A test that runs the workflow through the kernel on the stand-ins, as `probation_test.go` does (helpers in `internal/kernel/testenv_test.go`: `newTestApp`, `newFakeApp`, `openTestCase`, `mockRecords`).
- Each edge case gets a register ID (spec §8) and a test named for it (`TestP1…`). `cfoil drills` finds tests by name in `internal/kernel` and `internal/webapp` for the letters A–G and I; a new letter or a new case goes into the catalog in `internal/proof/drills.go` (journey and what it proves). `TestCatalogMatchesTheTests` fails until the catalog and the test names agree.
- If the workflow is a journey with a measurable completed workflow, add a `TestMetricsJourney*` scenario (`internal/kernel/metrics_test.go`) so `cfoil metrics` reports it.

## 2. A new system (adapter + contract + binding + tests + spike)

An action's family is the text before its first dot (`itsm.ticket.create` is `itsm`). The bindings map each family to one adapter, so pointing a family at a new system is a bindings change once the adapter exists.

### 2.1 The adapter

`internal/adapters/<name>/`, implementing `adapters.Adapter` (`internal/adapters/adapter.go`):

```go
Name() string
Contract() Contract
Find(ctx, in core.Intent) (Record, bool, error)     // a record carrying our reference, before any send
Send(ctx, in core.Intent) (Reply, error)            // one write per call; never retries a write on its own
ReadBack(ctx, in core.Intent, r Reply) (Verdict, error) // the target's own record: applied / not_applied / unknown, with evidence
Health(ctx) Health
```

Optional: `Lister` (rows matched by reference, the Admin sheet), `Getter` (read by the target's id), `Documenter` (a signed PDF).

Rules the kernel relies on:

- Every write carries our reference, derived from the intent key (`core.Short(intent.Key)`, or an HMAC of it where others can write the same field, as `zoho_desk` does), in a field the target keeps and lets us search.
- `Find` returns `adapters.ErrConflict` when a record for the same natural key exists that is not ours, or when two records carry our reference; the dispatcher then sends nothing and a person decides.
- `ReadBack` says `attributed` only when the record carries our reference and our values; `observed` when the end state is right but not tied to us; `unknown` when it cannot tell. A 2xx reply proves nothing on its own.
- A 429 or used-up quota returns `*oauth.RateLimited` (with Retry-After), so the kernel queues the intent and finds before it retries (I3).
- Tokens through `internal/adapters/oauth` (client credentials, refresh token, JWT bearer; refreshed once on a 401; a refused grant turns health red and stops requests).
- A recipient (mail, envelope, chat) is checked against the allowlist before the ledger (O2); an adapter that sends to people checks it again, as `outlook` does.

### 2.2 The contract

`integrations/contracts.real/<name>.json` (format `counterfoil.adapter/v1`, validated by `Contract.Validate`):

```json
{
  "format": "counterfoil.adapter/v1",
  "adapter": "teams",
  "system": "what it is, and what it was built from",
  "mode": "real",
  "auth": "oauth_refresh_delegated",
  "env": ["CFOIL_ENTRA_TENANT_ID", "CFOIL_M365_CLIENT_ID", "CFOIL_M365_REFRESH_TOKEN", "CFOIL_TEAMS_CHANNELS"],
  "read_fields": ["id", "from", "body", "createdDateTime"],
  "actions": {
    "chat.post": {"identity_fields": [], "write_fields": ["channel", "date", "text"],
                  "idempotency": "search_before_create", "read_back": "by_ref", "evidence": "attributed", "lag_seconds": 15}
  }
}
```

- `write_fields`: everything the action may send; any other argument is refused before the ledger, with a receipt (I9).
- `identity_fields`: the arguments that make two intents the same business intent (they go into the intent key). Keep them equal to the stand-in's for the same action, or switching re-derives different keys.
- `idempotency`: `native_key` (the target honours our key), `search_before_create` (it keeps no key: Find is the only guard, and nothing is sent while Find fails), `natural_key`, or `convergent`.
- `read_back`: `by_id`, `by_ref`, `by_natural_key` or `state_probe`. `lag_seconds`: how long read-back keeps looking before "not applied" stands (I6).

### 2.3 Register and bind

1. Build it in `internal/kernel/adapters.go`: add the name to the real-systems `case` in `buildRegistry` and a `case` in `realDeps.build` that reads its variables with `needEnv` (secrets from the environment only; add the names to `.env.example`, never values) and returns the adapter.
2. Map its family in `integrations/bindings.real.example.json`.
3. The switch, once the spike passes, is manual and visible: copy `integrations/contracts.real/*.json` into `integrations/contracts/`, set the variables, replace `integrations/bindings.json` with the example. The kernel refuses to start if a binding names an adapter that is not registered; there is no silent fallback to a stand-in. Every effect receipt and the adapter health page (`/adapters`) say which mode each family runs in (I13).

### 2.4 Tests

- **Unit, against an httptest double** in the adapter's package that copies the vendor's documented request and response shapes (no credentials, so it runs anywhere). Cover create, Find before and after, read-back attributed, a 2xx with nothing stored (I5), two records with our reference (I7), lag (I6), an expired token (I1), a revoked grant (I2), a 429 (I3). Name the case in a comment, and list the test under its I case in the catalog (`internal/proof/drills.go`) so `cfoil drills` runs it.
- **Conformance**: add the adapter to the list in `TestRealContractsCoverJourneyFields` (`internal/kernel/contract_conformance_test.go`). It holds the real contract to every action and field the journeys send to its family.
- **Fault counts**: a `TestFaultCounts` in the adapter's package running `faultcount.Run` (`internal/adapters/faultcount`) for each mode against the double, counting the double's records. `cfoil faults` and `cfoil metrics` pick it up.

### 2.5 The spike

A spike in `internal/adapters/spikes/spikes_test.go` (build tag `integration`, skipped unless `CFOIL_SPIKE=1` and its variables are set) runs the adapter once against the vendor's sandbox: create, find, read back, measure the lag, then undo what it can. Add its checklist to `docs/superpowers/notes/2026-12-16-spikes.md` and fill in the "Result" lines when it runs. Change the contract or the adapter wherever the real system differs from the double, before the switch.

```
CFOIL_SPIKE=1 go test -tags integration -count=1 -v ./internal/adapters/spikes
```

## 3. Before a commit

```
go vet ./...
gofmt -l ./internal/ ./cmd/        # must print nothing
go test ./...
go run ./cmd/cfoil drills          # every drill on the stand-ins
```

Claims in docs and receipts follow the repository's rule: no "exactly once", "guaranteed", "tamper-proof", "first" or "only"; every figure states its method.
