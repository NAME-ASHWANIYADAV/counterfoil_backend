# Counterfoil × TBO: integration layer and Round 2 journeys

**Design spec, 14 Dec 2026. Branch `round2`.**
Team Init to Win It, VoyageHack 4.0 PS2. Submission closes Thu 24 Dec 2026, 23:59 IST (our own target is 12:00). Feature freeze is Mon 21 Dec.

## 1. Goal

Counterfoil is the TBO-owned layer that sits above Darwinbox. It turns HR events into work in TBO's own tools, and proves each step by reading the target system's own record. Round 2 adds three things:

1. **A modular integration layer**, as Pinky asked for on 14 Dec: systems, APIs, triggers and approval workflows mapped separately.
2. **Four journeys** that run on real developer sandboxes of the tools TBO uses: joiner readiness, e-signature, milestones, and an upgraded exit.
3. **Role-based access and HR-editable rules**, following Sid's guidance that restrictions belong at the user-authorisation level.

Darwinbox stays the system of record. We never reverse-engineer it or any other third-party product.

## 2. Decisions and their sources

| # | Decision | Source |
|---|---|---|
| D-1 | IT tickets go to **Zoho**. We build against **Zoho Desk** (India data centre) and keep ITSM behind a vendor-neutral binding, so ManageEngine or ServiceNow is a binding change. | Afsar, 14 Dec: "all IT tickets … through Zoho only". He named no product after being asked twice, so we stop asking. |
| D-2 | Accounts, mail and chat are on **Microsoft 365 / Teams**, so accounts live in **Entra ID**. | Sid and Afsar, 14 Dec. |
| D-3 | M365 access for the build: a **free Entra ID tenant**, plus **one Microsoft 365 Business Basic seat** for a service user. The seat gives a sender mailbox and Teams posting. | Team choice, 14 Dec. The free E5 developer sandbox needs a Visual Studio Pro/Enterprise subscription, and Graph `sendMail` needs an Exchange Online mailbox. |
| D-4 | E-signature uses a **DocuSign developer account** (demo environment, free). DocuSign is used at TBO but is not integrated with Darwinbox because that integration is chargeable. | Afsar, 14 Dec. |
| D-5 | **Darwinbox is a stand-in**, seeded from `TBO_Master_HR_Dummy_Data.xlsx`. It behaves the way Darwinbox's *public* documentation describes. | Team choice, 14 Dec. Sid: "use any field the way you want". |
| D-6 | **Seats and access cards stay in the Admin team's Excel sheet on SharePoint.** Admin allots them by hand and keeps the sheet; Counterfoil adds each request as a row in that workbook (a named Excel table, through Microsoft Graph) and reads back the seat and card number Admin fills in. Admin learns no new tool. TBO cannot give us access to its SharePoint, so we build against the same sheet on a SharePoint site in our own M365 tenant. At TBO, Counterfoil runs inside TBO's tenant and its app is granted access to that one site only; we never hold TBO credentials. | Afsar, 14 Dec: "No seat access allotted through Zoho"; (7:02 pm) "It's manual process from now, they maintain excel sheet"; (8:30 pm) "SharePoint but can't give you the access" for security. |
| D-7 | Adapter approach **A**: one Go adapter per system plus a JSON contract. New workflows are data only. | Team choice, 14 Dec. **Pending the mentors' reply** (asked on the group, 14 Dec). If they prefer B or C, only §4 changes. |
| D-8 | Claude builds phase by phase; the team owns the accounts, the demo, the deck and reviews. | Team choice, 14 Dec. |
| D-9 | Periodic post-exit re-checks (+7 and +30 days) are **dropped**. Exit keeps one read-back at LWD+1. | TBO, 10 Dec: reconciliation was "an additional operational requirement". The draw.io diagram (page 2) is corrected to match. |
| D-10 | **Payroll is run by MYND** (MYND Integrated Solutions, payroll platform MyPay). MYND publishes no API documentation, so the `mynd_payroll` adapter runs in **stand-in mode only**, labelled as such. Its contract carries the F&F input and its status (Received, Processed, Paid, Rejected), so a real binding needs only MYND's API or file spec, shared through TBO. | Afsar, 14 Dec (8:29 pm): "Myndsoul", which we read as MYND (myndsolution.com). MYND's own pages say it connects to HRMS by API or by file, without public specs. |

**Not in scope:** recruitment-funnel report, PF/compliance forms, sentiment, LinkedIn/Naukri intake, insurance, multi-entity, and "Sign in with Microsoft" (stretch only).

## 3. Architecture

```
 Darwinbox stand-in ──delta poll, 5 min──┐
 (TBO dummy data)                        ▼
 DocuSign Connect ──webhook = hint──► Event intake ──► Engine (existing)
 Scheduler (09:00 IST, SLA timers) ──┘   policy gate → intent ledger → orchestrator → receipts
                                                         │ vendor-neutral action, e.g. itsm.ticket.create
                                                         ▼
                                           bindings.json: itsm → zoho_desk, directory → entra …
                                                         ▼
                                    Adapter (Go) + contract (JSON) + fault injector
                                                         ▼
             Zoho Desk · Entra/Graph · Outlook · Teams · DocuSign · Admin Excel sheet · stand-ins
```

### 3.1 Units and their boundaries

| Unit | Location | Does | Depends on |
|---|---|---|---|
| Event intake | `internal/intake/` | Polls the HRIS adapter, turns record changes into typed events with stable keys, and applies the circuit breaker | HRIS adapter, core stores |
| Scheduler | `internal/kernel/schedule.go` | Daily scans, SLA timers and working-day arithmetic (IST) | Calendar config |
| Engine | `internal/kernel/` (existing) | Policy gate, mandates, intent ledger, step engine, receipts | Adapter registry |
| Adapter registry | `internal/adapters/registry.go` | Loads bindings and contracts, resolves action → adapter, enforces field policy | Contracts |
| Adapters | `internal/adapters/<system>/` | Auth, Find, Send, ReadBack and Health for one system | That system only |
| Fault injector | `internal/adapters/fault/` | Wraps any adapter to drop replies, delay, fake success or duplicate webhooks | Adapter interface |
| Stand-ins | `internal/mocksrv/` (existing) and `internal/standins/` | Darwinbox and MYND payroll stand-ins, plus offline twins of the real systems (the Admin sheet included) | — |
| Field policy | `policy/fields.json` | One allowlist mechanism for people (roles) and systems (contracts) | — |

### 3.2 Packages stay vendor-neutral

Packages name actions only, for example `itsm.ticket.create`, `directory.account.create`, `mail.send` and `esign.envelope.create`. An action's **family** is the text before its first dot. `bindings.json` maps each family to an adapter:

```json
{
  "format": "counterfoil.bindings/v1",
  "families": {
    "itsm": "zoho_desk",
    "directory": "entra",
    "mail": "outlook",
    "chat": "teams",
    "esign": "docusign",
    "cards": "admin_excel",
    "payroll": "mynd_payroll",
    "canary": "standin"
  }
}
```

The `cards` family is the Admin team's Excel sheet (`admin_excel`, §3.5). Existing action names (`directory.disable`, `cards.revoke`, `payroll.stage`, `payroll.release`) keep their meaning, so the exit package works unchanged. In Phase 1 every family is bound to `standin`, so behaviour stays exactly as it is today.

### 3.3 Adapter interface

```go
type Adapter interface {
    Name() string
    Contract() Contract
    // Find looks for a record carrying our reference (or the action's natural key)
    // BEFORE any send. A hit means the earlier attempt landed: never send again.
    Find(ctx context.Context, in core.Intent) (Record, bool, error)
    Send(ctx context.Context, in core.Intent) (Reply, error)
    // ReadBack reads the target's own record and grades the evidence.
    ReadBack(ctx context.Context, in core.Intent, r Reply) (Verdict, error)
    Health(ctx context.Context) Health // token state, last success, mode
}

type Verdict struct {
    State       string // applied | not_applied | unknown
    Evidence    string // attributed | observed | reply_only
    ExternalRef string
    Note        string
}
```

`dispatch.go` drops its hard-coded `MocksURL` and the action switch in `observedLookup`. In their place it does five things:
1. Gate.
2. Ledger `Begin`.
3. `Find`: if there is a hit, commit it.
4. `Send`.
5. `ReadBack`, retrying with backoff inside the contract's declared lag window.

The existing branches (false OK → in doubt, one careful retry on a transport error, unknown → pending) stay as they are.

### 3.4 Contract (one per adapter)

```json
{
  "format": "counterfoil.adapter/v1",
  "adapter": "zoho_desk",
  "system": "Zoho Desk, India data centre",
  "auth": "oauth_refresh",
  "env": ["CFOIL_ZOHO_CLIENT_ID", "CFOIL_ZOHO_CLIENT_SECRET", "CFOIL_ZOHO_REFRESH_TOKEN", "CFOIL_ZOHO_ORG_ID"],
  "actions": {
    "itsm.ticket.create": {
      "identity_fields": ["employee_id", "kind"],
      "write_fields": ["employee_id", "name", "doj", "unit", "location", "kit", "manager_id", "due_date", "kind"],
      "idempotency": "search_before_create",
      "read_back": "by_id",
      "evidence": "attributed",
      "lag_seconds": 60
    }
  },
  "read_fields": ["id", "status", "subject", "cf_counterfoil_ref", "modifiedTime"],
  "limits": { "daily_api_credits": 5000 }
}
```

`itsm.ticket.update` and `itsm.ticket.close` follow the same shape in the same file. Every action an adapter serves has an entry, and an action with no entry is refused.

Fields follow three rules:
- **`identity_fields`** feed the intent key. When a mutable field changes, such as the DOJ, the result is an *update* intent on the same record, never a second create.
- Any field outside `write_fields` is **refused with a receipt**.
- `cfoil check` refuses a package that has an effect action with no entry in the bound adapter's contract. The field allowlist itself is enforced at dispatch time, because the kernel builds effect arguments; packages do not declare them.
- An empty `identity_fields` means *all* arguments, which is today's behaviour. Money actions keep it that way, so a changed amount can never reuse an earlier intent.

### 3.5 Per-system notes

| System | Duplicate guard | Read-back | Verify in the Phase 1 spike |
|---|---|---|---|
| Zoho Desk | No native idempotency key. Our ref goes in a custom field (or a subject tag if the free plan blocks custom fields), and we search by ref before create | `GET /api/v1/tickets/{id}` | Create and search on the free edition; how long search indexing lags |
| Entra (Graph) | UPN and `employeeId` are unique. An `ObjectConflict` with the same `employeeId` means our earlier create (success); with a different `employeeId` it is a different person, so take the next suffix | `GET /users/{upn}`: `accountEnabled`, `employeeId` | Replication lag after create |
| Outlook (Graph) | Our ref in a custom message property | Sent Items, matched by that property | Filtering Sent Items by an extended property |
| Teams | One digest per day, keyed by date | `GET` the channel message by id | Channel posting needs a *delegated* token (the seat's service user). Application permissions cannot send normal channel messages. |
| DocuSign | Our ref in an envelope text custom field; search by that field before any resend | Envelope status, plus a hash of the combined signed PDF | JWT grant and consent; filtering status changes by custom field; Connect HMAC |
| Admin sheet (Excel on SharePoint, via Graph) | Our ref in the `Ref` column; read the table and match the ref before adding a row | The row with our ref: `Status = Done` with a seat and card number → `observed` (the card itself cannot be seen) | The Excel workbook APIs accept only *delegated* permission, so the service user's device-code login (shared with Teams) is reused. A file in a SharePoint site needs `Files.ReadWrite.All`; try `Sites.Selected` first, which limits the app to one site. Also: writing while someone has the file open in Excel, and reading a sorted or filtered table |
| MYND payroll (stand-in) | Our ref on each F&F input; a second input with the same ref is refused | Status by ref: Received, Processed, Paid or Rejected, with MYND's statement number | — (no public API; real mode waits for MYND's spec through TBO) |
| Darwinbox stand-in | Delta cursor plus event key | Record by Associate ID | — (ours) |

**Admin sheet layout.** One workbook with a named table `Requests`. The columns are split by owner, and **Counterfoil never writes Admin's columns.**

| Owner | Columns |
|---|---|
| Counterfoil | `Ref`, `Type` (Issue or Revoke), `Associate ID`, `Name`, `Date` (DOJ or LWD), `Location`, `Unit`, `Requested On`, `Request` (Open, Changed or Cancelled), `Request Note` |
| Admin team | `Status` (Done or Cannot do), `Seat No`, `Card No`, `Done By`, `Done On`, `Admin Note` |

Rows are matched by `Ref`, never by position, so Admin can sort, filter and add their own rows freely. A DOJ change updates `Date` and sets `Request = Changed` on the same row. A withdrawal sets `Request = Cancelled`; Counterfoil never deletes a row. The contract's `write_fields` lists only Counterfoil's columns, so the field allowlist enforces the split.

### 3.6 Modes, the fault injector and secrets

**Modes.** Each adapter runs in `real` or `standin` mode, set in config. Switching is manual and visible: a banner shows it, and every receipt carries `mode`. **There is never a silent fallback.**

**Fault injector.** It wraps any adapter with these modes: `drop_reply_after_send`, `timeout_before_send`, `fake_success_no_send`, `duplicate_webhook` and `slow_readback`. With it, the existing drills D4–D6 and the new I-drills run against the real sandboxes.

**Secrets.** Tokens, client secrets and the DocuSign RSA key live only in Render's environment (locally in `.env`, which is git-ignored). They never appear in the repository, in logs or in receipts, and logs redact `Authorization` headers.

### 3.7 Deterministic identifiers

The free Render instance has no persistent disk, so a restart loses the ledger. Case IDs are therefore derived from the source:

| Case | ID |
|---|---|
| Joiner | `JOIN-<AssociateID>` |
| Exit | `EXIT-<AssociateID>-<SeparationApprovedDate>` |
| Offer | `OFFER-<AssociateID>-<n>` |
| Milestone | `MS-<AssociateID>-<event>-<year>` |

Together with Find-before-send, a restart re-derives the same references and finds the records it already created. **A restart creates no duplicate.**

## 4. Darwinbox stand-in

**Loader.** It reads the `Master Data` sheet (1,951 rows, 56 columns) into the stand-in's store. The reader uses Go's standard library only (`archive/zip` and `encoding/xml`).

**The file is never committed.** The path comes from `CFOIL_HRIS_XLSX`: a local path on our machines, and a Render *Secret File* on the deployment. Tests use a small synthetic workbook that they build themselves.

**Dates.** Parsing is strict per column:

| Columns | Format |
|---|---|
| Date Of Joining, Date Of Birth, Date Of Exit and the other date columns | `dd-mm-yyyy` |
| Notice Period Start Date | `dd-Mon-yy` |
| Last Login | `dd-mm-yyyy hh:mm` |

A row that fails to parse goes to a **data-quality report**. Nothing is guessed.

**Field use.**

| Purpose | Columns |
|---|---|
| Identity | Associate ID, Associate Name |
| Status | Service Status (`Active` 866, `Inactive` 1,080, `Pending` 5), Is On Notice, Is Terminated |
| Joiner | Date Of Joining, Associate Added Date, Band, L0/L1/L2 Unit, Location Code, Contract Type, L1 Manager Employee ID |
| Exit | Separation Approved Date, Notice Period Start Date, Date Of Exit, Separation Revoke Reason, Separation Category |
| Milestones | Date Of Birth (day and month only), Date Of Joining, TBO Group Date of Joining |
| Escalation | L1 Manager Employee ID (owner's head = L1), L2 Manager Employee Id |
| Contact | Personal Email ID, used for joiners before a work mailbox exists, as in Sid's example |

**API shape.** POST-only endpoints with an `api_key` header. Errors can come back **inside HTTP 200** (`{"status": 0, "message": …}`). The delta endpoint is `updated_since`. Everything comes from public documentation only.

**Demo clock.** The data has a fixed "today", so a configurable demo date (`CFOIL_DEMO_DATE`) drives every rule, and the UI shows it. The loader lists records that are stale relative to that date, such as pending joiners whose DOJ has passed, or people on notice whose exit date has passed.

**Mutations.** HR can change a DOJ, withdraw a joiner, approve a separation or revoke it, so judges can trigger events live.

## 5. Journeys

### A · Joiner readiness
**Trigger:** an event `joiner.pending` (Service Status = Pending, DOJ set).

| # | Step | System | Done means |
|---|---|---|---|
| 1 | Open case `JOIN-<id>`; default kit from rules (Band, Unit → kit) | Engine | — |
| 2 | HR Ops confirms the kit | Counterfoil | Named person's receipt |
| 3 | Laptop and accessories ticket (T−10 working days, or at once if closer) | Zoho Desk | Ticket carries our ref (attributed) |
| 4 | Account created **disabled** at T−3 working days | Entra | GET shows `employeeId` and `accountEnabled=false` |
| 5 | Seat and access-card request added as an `Issue` row in the Admin sheet, with a Teams/mail note to Admin | Admin Excel sheet | The row shows `Status = Done` with a seat and card number (observed) |
| 6 | Joining-formalities mail to the personal email | Outlook | Sent Items holds our ref |
| 7 | DOJ−1 readiness check across all three systems | Read-backs | Readiness board |
| 8 | Account **enabled** on the morning of the DOJ | Entra | `accountEnabled=true` |

**Changes.**
- **DOJ change:** update intents (ticket due date, the Admin row's `Date`, timers). There is no second ticket and no second row.
- **Withdrawal:** close the ticket with a note, delete the account, set the Admin row to `Request = Cancelled`. Each step leaves a receipt.

### B · E-signature (DocuSign)
**Trigger:** HR starts an offer for a joiner.

| # | Step | System |
|---|---|---|
| 1 | HR Ops (maker) renders the offer from a versioned HTML template | Counterfoil |
| 2 | HR Admin (checker, a different person) approves under RSV-2; the mandate is bound to the document's hash | Counterfoil |
| 3 | Find by ref, then create the envelope (text custom field = our ref) addressed to the personal email | DocuSign |
| 4 | Connect webhook (HMAC verified) = a hint to look; a sweep every 20 min covers envelopes awaiting signature, at most once per 15 min per envelope | DocuSign |
| 5 | On completed: download the combined PDF, hash it, store it, write a receipt | DocuSign read-back |
| 6 | Darwinbox stand-in: offer accepted, document attached (a verified effect). **This raises `joiner.pending` for Journey A.** | Darwinbox stand-in |

**Declined, voided or expired:** the case goes to a named HR owner with the reason. It is never retried silently.

### C · Milestones
**Trigger:** the scheduler runs at 09:00 IST every day over `Active` employees, using a month-day index.

Steps:
1. Compute the events: birthday, work anniversary, and 1/3/5/10/15-year milestones.
2. Check eligibility at send time: still active, not opted out, and contract type eligible.
3. Render the HR-approved template version.
4. Send a personal mail.
5. Post **one** Teams digest per day.

**Ledger key:** person + event + year. **No model is used.**

### D · Exit (upgrade)
The 19 existing steps stay. The upgrades:

**Access.** On the LWD at 18:00 (configurable), and immediately when `Is Terminated = Yes`:
- `directory.account.disable` (Entra `accountEnabled=false`).
- `directory.sessions.revoke`, which runs as its own step.
- One read-back at LWD+1.

**Laptop return.** A Zoho ticket with two events (the employee declares, IT acknowledges) and its own clock. **F&F never waits on it.**

**Other effects.**
- Access card: a `Revoke` row in the Admin sheet; done when Admin marks it `Done` (observed).
- F&F: sent to MYND payroll (stand-in), due within 2 working days of the LWD. Release still needs the payroll owner's mandate (RSV-6).

**Clearance board.** The F&F owner sees who has cleared, who has not, and since when.

### Escalation ladder (A and D)
- **T:** the task owner is assigned.
- **T+1 working day:** reminder with a one-click acknowledgement.
- **T+2:** the owner and the owner's head (from the Darwinbox reporting line).
- **T+3:** flagged on the HR Ops board; a named person decides.

Every timing is configurable. Working days use a Gurugram holiday calendar kept in config. **Nothing is ever approved by silence.**

## 6. Role-based access

One field-policy mechanism (`policy/fields.json`) covers both people and adapters.

**Enforcement** happens server-side in three layers:
1. Action permissions.
2. Record scope.
3. Field filtering.

Templates receive already-filtered data.

| Role | Records | Fields | Actions |
|---|---|---|---|
| Employee | Own | Own case and receipts | Tender, survey, declare asset |
| Manager | Own team (L1 reporting line) | Name, DOJ, role, case status | Handover, first-week plan, RSV-1 |
| HR Ops | All | All, including personal email | Kit confirm, offer maker, resolve in-doubt |
| HR Admin | All | All | Checker (RSV-2), second activator |
| IT (new) | IT tasks | Name, ID, DOJ/LWD, unit, location, kit, manager | Acknowledge ticket or asset |
| Admin (new) | Seat and card requests | Name, DOJ/LWD, unit, location | Works in their own sheet; in Counterfoil, sees their open rows and overdue items |
| Payroll | F&F cases | F&F lines | RSV-6 release |
| Auditor | All, read-only | Receipts, hashes, export | None |

**Rules.**
- Maker and checker must be different people.
- Reserved decisions ask for the PIN again (already built).
- Every action leaves a receipt.

**Personas** map to real rows of the dummy file. The judge-facing persona picker and PINs stay.

**Test.** No response served to the IT or Admin persona ever contains DOB year, personal phone or salary-like fields.

## 7. Change control (HR edits rules without code)

**What HR can edit in the UI:**
- Milestone events (type, offset, audience, channel).
- Templates.
- Escalation timings.
- Kit rules.
- Holiday calendar.
- Approver mapping.
- The demo recipient allowlist.

**How an edit goes live.** Each edit is a new package version:

```
HR Ops edits → cfoil check (no approval by silence or timeout; every effect has a read-back;
fields within the bound contract; template renders on sample rows)
→ dry-run on the dummy data ("tomorrow: 14 mails, 2 tickets")
→ HR Ops proposes + HR Admin confirms the exact hash (two different people)
→ new cases take the new version; running cases keep theirs
→ rollback = activating the previous version, by the same two-person rule
```

**Finale rehearsal.** "Remind the manager 7 days before probation ends." The dummy file has no probation column, so the probation end date is DOJ + probation months taken from the rule pack, and the rule says so. The edit is made through the HR form, then check, dry-run and activation.

**Developer guide.**
- A new workflow is one package JSON.
- A new system is one adapter file, one contract and one binding line.

## 8. Edge-case register

The register has 97 cases. "TBO data" marks a case that occurs in TBO's own dummy file, and "Built" marks one the repository already handles.

### S · Darwinbox intake
| ID | Scenario | Handling |
|---|---|---|
| S1 | Same record seen in two polls | Event key = Associate ID + field + value hash |
| S2 | Darwinbox down | Cursor does not advance; backoff; "data is stale" banner after N minutes; no event lost |
| S3 | Error inside HTTP 200 | Treated as failure, never as an empty result |
| S4 | Record changes during a poll | 2-minute cursor overlap plus dedupe |
| S5 | Missing or unparseable date, mixed formats | Strict per-column parse; data-quality report; never guessed. **TBO data:** 2 rows have no DOB |
| S6 | Manager missing or inactive | Unit head, else HR Ops |
| S7 | Rehire or transfer (DOJ ≠ TBO Group DOJ) | New case. Service years count from Date Of Joining by default (configurable to Group DOJ). **TBO data:** 8 rows |
| S8 | Bulk change (reorg) | Circuit breaker: more than N events in one poll are held for HR confirmation |
| S9 | Webhook hint with no matching record | Ignored, with a receipt |
| S10 | Dummy data has a fixed "today" | `CFOIL_DEMO_DATE`; stale records listed |
| S11 | Pending joiner's "Work Email ID" is a personal address | Never used as the UPN; the UPN comes from the naming rule. **TBO data:** all 5 pending |
| S12 | Contradictory separation (on notice and a revoke reason filled in) | In doubt to HR Ops; no exit actions. **TBO data:** Associate 53264 |
| S13 | Contract type (Trainee, Consultant, Third Party) | Per-type eligibility for kit, account and wishes, set in config. **TBO data:** 183 non-employees |

### I · Integration (every adapter)
| ID | Scenario | Handling |
|---|---|---|
| I1 | Access token expires mid-run | Refresh once, then Find, then the same intent |
| I2 | Refresh token revoked or expired (Zoho; Teams delegated token after inactivity) | Adapter health turns red; its intents go to the in-doubt queue; IT is alerted; never a silent switch to the stand-in |
| I3 | 429, or Zoho API credits used up | Honour `Retry-After`; queue; credits meter on the dashboard |
| I4 | Timeout after send | Find by ref before any resend |
| I5 | Success reply, nothing stored | Read-back → in doubt (Built) |
| I6 | Read-back lag (Entra replication, Zoho search index) | Declared `lag_seconds`; backoff inside it; read by ID before search |
| I7 | Two records carry our ref | Unknown → in doubt (Built) |
| I8 | A person edits or closes the record in the target | Target wins for its own fields; the receipt notes the external change |
| I9 | Field outside the contract | Refused, with a receipt |
| I10 | Account created but the ticket failed | Independent intents; no rollback of what succeeded; the failure goes to in doubt |
| I11 | Crash between send and commit | Reconciled on restart via Find (Built, now on real adapters) |
| I12 | Render restart loses the ledger | Deterministic case IDs plus Find-before-send (§3.7) |
| I13 | Adapter in stand-in mode | Banner, plus `mode` on every receipt |

### A · Joiner readiness
| ID | Scenario | Handling |
|---|---|---|
| A1 | DOJ changes | Update intents on the same ticket; timers re-planned; if the new DOJ is within 3 days, act at once and flag as urgent |
| A2 | Candidate withdraws | Close ticket, delete account, set the Admin row to `Request = Cancelled`; one receipt each |
| A3 | Imported twice | Dedupe by Associate ID |
| A4 | IT says done, no record | In doubt |
| A5 | Owner never acknowledges | Escalation ladder |
| A6 | DOJ on a holiday | Flag to HR; clocks on working days. **TBO data:** DOJ 01-01-2027 |
| A7 | DOJ already past at intake | Late-joiner path: everything at once after HR confirms. **TBO data:** 2 pending joiners have a DOJ before 04-Dec-2026, and 4 before 14-Dec-2026 |
| A8 | Same name, UPN conflict | Same `employeeId` = our earlier create; different = next suffix. **TBO data:** 26 duplicate active names |
| A9 | No kit rule matches | HR Ops chooses; never guessed. **TBO data:** Band "TBD" on 130 rows |
| A10 | DOJ far away | Tasks created at T−10 working days, not on intake |
| A11 | Rehire with an old disabled Entra account | In doubt to HR: re-enable or create new |

### B · E-signature
| ID | Scenario | Handling |
|---|---|---|
| B1 | Offer edited after approval | Hash mismatch → refused → re-approval |
| B2 | Webhook lost | 20-minute sweep |
| B3 | Webhook delivered twice | Idempotent handler, one receipt |
| B4 | Envelope created, then our call timed out | Find by custom field, then decide |
| B5 | Declined or expired | Named HR owner, with the reason |
| B6 | Email bounces | In doubt; HR fixes the address; the **same** envelope is corrected |
| B7 | Webhook HMAC invalid | Rejected, with a receipt |
| B8 | Offer withdrawn while the candidate signs | Void on withdrawal; if it completed first, in doubt to HR |
| B9 | Signed PDF download fails or the hash differs | Retry, then in doubt |
| B10 | DocuSign polling limits | At most once per 15 minutes per envelope |
| B11 | Revised offer | Old envelope voided with a receipt; new mandate |

### C · Milestones
| ID | Scenario | Handling |
|---|---|---|
| C1 | Job runs twice | Key = person + event + year |
| C2 | Person has left | Status checked at send time; skip receipt |
| C3 | Opted out | Preference per event type |
| C4 | Born on 29 February | Config: 28 Feb or 1 Mar. **TBO data:** 1 row |
| C5 | Rehire anniversary | As S7 |
| C6 | DOB missing or invalid | Skipped and reported. **TBO data:** 2 rows |
| C7 | Server down at 09:00 | Catch up the same day until 23:59; after that, skip with a receipt |
| C8 | Weekend birthday | Mail on the day; Monday's digest includes the weekend |
| C9 | Many events on one day | One digest; mail rate-limited |
| C10 | Mailbox not created yet, or disabled | `accountEnabled` checked before send; skip |
| C11 | Template edited during the day | The version active when the run started is used |
| C12 | Employee on notice | Sent by default (still an employee); configurable |
| C13 | Age is sensitive | Day and month only; no age in the digest |
| C14 | Birthday and anniversary on the same day | One mail mentioning both |

### D · Exit
| ID | Scenario | Handling |
|---|---|---|
| D1 | Policy changes mid-case | Version stamped at case open |
| D2 | IT has not acknowledged the laptop | F&F proceeds; the asset obligation escalates |
| D3 | HR says inactive, directory says active | In doubt, with an owner |
| D4 | Amount changed after approval (+₹1) | Refused by the hash check (Built) |
| D5 | "201 Created", nothing stored | Read-back (Built) |
| D6 | Crash between send and commit | Reconciled (Built) |
| D7 | LWD changes (buyout or extension) | Access-off re-timed; re-enabling an already-disabled account needs HR approval |
| D8 | Resignation revoked before the LWD | Everything cancelled; the account is untouched |
| D9 | Termination | Access off at once, not at 18:00 |
| D10 | Disabled, but session revoke failed | Separate step, separate in-doubt item |
| D11 | Leaver owns or approves other cases | Tasks reassigned to their manager, with receipts |
| D12 | Laptop never returned | OPEN. Default: a separate obligation; F&F not held |
| D13 | MYND rejects the F&F input (for example, a missing bank detail) | Status `Rejected` with MYND's reason goes to the F&F owner; the 2-working-day clock keeps running and stays visible |

### F · Admin sheet (seats and access cards)
| ID | Scenario | Handling |
|---|---|---|
| F1 | A person deletes our row | Read-back finds no row → `unknown` → in-doubt item for the Admin owner. Counterfoil never re-adds it silently; a person decides |
| F2 | Admin sorts, filters or inserts rows | No effect; rows are matched by `Ref`, never by position |
| F3 | Someone edits the `Ref` cell | Same as F1 for our row. A row carrying a ref we never issued is ignored and listed in the sheet report |
| F4 | Table renamed, file moved or deleted | Adapter health turns red; requests wait as PENDING; banner on the readiness board |
| F5 | A write fails while the file is open or busy | Retry with backoff; then in doubt. Find-before-send stops a retry from adding a second row |
| F6 | Two rows carry the same `Ref` (copy-paste) | `unknown` → in-doubt item; Counterfoil never picks one |
| F7 | The same card number on two active people | Flagged on the readiness and clearance boards; never fixed automatically |
| F8 | `Status` holds free text (for example "ho gaya") | Only `Done` and `Cannot do` count; anything else is not done, with a note to Admin |
| F9 | Admin marks `Cannot do` (for example, no seat free) | Goes to HR Ops with Admin's note; the joiner shows red on the readiness board |
| F10 | Admin overwrites one of Counterfoil's columns | The next read-back reports the mismatch. Counterfoil does not silently rewrite it; it flags the row |
| F11 | The delegated login (shared with Teams) expires | Health red and an alert; requests wait as PENDING; nothing is lost |

### G · Governance
| ID | Scenario | Handling |
|---|---|---|
| G1 | Maker is also the checker | Refused |
| G2 | Approver on leave | Delegate from config, else escalate |
| G3 | Manager changes mid-case | Owner taken from the live hierarchy when each task is created; open tasks reassigned with receipts |
| G4 | Kill switch on | Agents pause; legal clocks keep running and stay visible (Built) |
| G5 | HR edits a rule | Applies to new cases only; two-person activation |
| G6 | User sees more than their role allows | Server-side field filter (§6) |

### O · Demo and operations
| ID | Scenario | Handling |
|---|---|---|
| O1 | A sandbox is down during the finale | Per-adapter stand-in switch, labelled |
| O2 | Dummy emails are `.example` and undeliverable | Recipient redirect to the team's allowlisted mailboxes; the receipt says "redirected"; nothing is sent outside the allowlist |
| O3 | Exit needs existing Entra accounts | Seed accounts for the 8 people on notice and a few active employees |
| O4 | Secret leaks | Environment only; redacted logs |
| O5 | TBO cannot give access to its SharePoint or to MYND | We build on our own tenant and stand-ins with the same shapes. At TBO, Counterfoil runs in TBO's tenant, its app is limited to the one Admin site, and MYND is bound once its spec is shared |

### Open questions (each has a default, so nothing is blocked)
| Question | Default |
|---|---|
| Rehire service years: Date Of Joining or TBO Group DOJ? (S7, C5) | Date Of Joining |
| Is an unreturned laptop recovered from F&F? (D12) | No; separate obligation |
| Rehire with an old account: re-enable or new? (A11) | HR decides case by case |
| How does MYND take F&F inputs: API or file? (D-10) | The stand-in exposes the F&F input and status contract; the transport is chosen when TBO shares MYND's spec |
| Connector approach (D-7) | A |

## 9. Phases and gates

Every phase ends with tests green, that phase's drills passing, a deploy to Render, and a review by the team. Work happens on `round2`, with one commit per task. Nothing is pushed without the team's approval.

| Phase | Dates | Scope | Gate |
|---|---|---|---|
| 0 · Accounts (team) | 14–15 Dec | DocuSign developer account + integration key + RSA key + consent; Zoho Desk free (India) + self client + refresh token + org ID; Azure free → Entra tenant + app registration + admin consent; one Business Basic seat on a service user + a Teams team and channel; a SharePoint site holding the Admin workbook and its `Requests` table; test-mailbox allowlist; Render environment variables | A "hello" call succeeds on every system |
| 1 · Foundation | 15–16 Dec | Adapter interface, registry, bindings, contracts, field policy; `dispatch.go` refactor (mocksrv becomes the stand-in adapter); identity fields in the intent key; deterministic case IDs; Find-before-send; fault injector; Darwinbox stand-in + xlsx loader + data-quality report + demo clock; intake poller + circuit breaker | **All existing tests, drills and the 10-check offline audit pass unchanged** |
| 2 · Real adapters | 16–17 Dec | Real-API spikes first (they need the Phase 0 accounts); then Zoho Desk, Entra, Outlook, Teams, DocuSign, the Admin sheet; token managers; adapter health page; recipient redirect; the investigation tool reads through adapters | Spike results written down; I-drills pass against the sandboxes |
| 3 · Joiner readiness | 17–18 Dec | Vendor-neutral package; scheduler; working-day calendar; escalation ladder; readiness board; reschedule and withdraw; seat and card rows in the Admin sheet | A1–A11, F1–F11 |
| 4 · E-signature | 18–19 Dec | Offer template; maker and checker; envelope; Connect webhook; sweep; signed PDF store; Darwinbox write-back → Journey A | B1–B11 |
| 5 · Milestones | 19–20 Dec | Month-day index; eligibility; templates; mail + Teams digest; preferences; catch-up | C1–C14 |
| 6 · Exit, access, change control | 20–21 Dec | Entra disable + revoke; card `Revoke` row in the Admin sheet; F&F to the MYND payroll stand-in; laptop obligation; clearance board; LWD changes and termination; IT and Admin roles; people field policy; personas; HR rule editor + dry-run | D1–D13, G1–G6, the field-leak test. **Feature freeze** |
| 7 · Proof | 22–23 Dec | One-command drill runner; fault-injection counts; consistency test; metrics (automation depth, ₹ per completed workflow, human touches, time to ready); developer guide; README; diagram fix; deck numbers | Every number states its method; submit by 12:00 on 24 Dec |

**Cut order if time runs short:**
1. Teams digest (mail only).
2. "Sign in with Microsoft" (already a stretch).
3. Dry-run polish.
4. C8 and C14.

Journeys A and B are never cut; they are TBO's top asks.

## 10. Testing

1. **Unit:** each adapter against an `httptest` server that reproduces the API shapes recorded in the spikes. No credentials, so it runs in CI.
2. **Contract parity:** the same scenario on the real-shape fake and on the stand-in must give the same verdict.
3. **Integration** (`-tags integration`): against the real sandboxes with environment credentials, run by hand. The repository holds no secret.
4. **Regression after every phase:** `go test ./...` and `verify-audit` (10 checks).
5. **Drills:** `cfoil drills` runs every A, B, C, D, F and I drill and prints the table used on the metrics slide.

## 11. Risks

| Risk | Mitigation |
|---|---|
| Seven build days for one builder | Subagents run independent tasks in parallel; the cut order is fixed in advance |
| Phase 0 accounts are slow | Phase 1 runs on stand-ins; the real adapters wait only for their own account |
| Zoho free-edition limits (custom fields, credits) | Subject-tag fallback for the ref; credits meter |
| Graph read-back for sent mail is harder than expected | Spike on day 1. Fallback: `reply_only` evidence for mail, labelled honestly (milestone mail is not a money clock) |
| Teams delegated token expiry | Health check plus alert; mail still carries the wishes |
| MYND publishes no API | `mynd_payroll` runs in stand-in mode, labelled on screen and in receipts; a real binding needs only MYND's spec |
| The Admin sheet needs the same delegated login, and people edit it freely | One service-user login for Teams and Excel, with a health check; rows matched by `Ref`; Admin's columns are never written; F1–F11 drilled |
| Mentors prefer B or C for adapters | Only §3.3–3.4 change; journeys, edge cases and access stay |

**Claims.** We never claim "exactly once", "guaranteed", "tamper-proof", "first" or "only". Spike numbers stay labelled as spikes, and every published figure states its setup, sample size and date.
