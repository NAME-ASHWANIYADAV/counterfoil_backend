# Counterfoil Round 2: status report (15 Dec 2026)

## Where things stand
Phases 1 to 7 of the plan are built on branch `round2`. Nothing is pushed or deployed.

- Every phase was written test-first and had one review at the end.
- The fixes from every review are committed.
- `go vet`, `gofmt` and the full test suite pass. The suite was run several times in a row to rule out flaky tests.
- Every commit has Ashwani Yadav as the only author. The old Claude co-author lines were removed from all unpushed commits. The code is unchanged, and backup branches were kept.

## What was built

| Area | What it does now |
|---|---|
| Joiner readiness (A) | A Darwinbox "joiner pending" event opens a `JOIN-<id>` case, with tasks from T-10 working days and a holiday flag. It creates an IT ticket and an Entra account, which is enabled only on the joining day. A seat/card row goes into the Admin sheet. The case has an escalation ladder and a readiness board. If the joining date changes, the same ticket is updated. |
| E-signature (B) | HR Ops writes the offer and a different HR Admin approves it. The approval is tied to the document's hash. The envelope is sent with no duplicates. Webhooks are checked with an HMAC signature and read back. A sweep runs every 20 minutes. The signed PDF is stored with its hash. The write-back to Darwinbox opens Journey A. Declined, expired, bounced, withdrawn and revised offers each go to a named owner. |
| Milestones (C) | Birthdays and work anniversaries. There is one send per person, per event, per year. Inactive, pending and opted-out people are skipped. There is a daily digest. |
| Exit clearance (D) | Access goes off at 18:00 on the last working day, or at once on termination. Sessions are revoked, and a Revoke row goes into the Admin sheet. Laptop return is tracked on its own and does not hold up the full and final settlement (F&F). The MYND payroll stand-in releases pay only with the RSV-6 approval. There is a clearance board. |
| Change control | An HR rule editor covers holidays, kit rules, templates, escalation timings, approvers and the mail allowlist. Every change gets a dry-run diff, needs a second person to activate it, and can be rolled back. |
| Access by role | Pages deny by default. A field filter per role is checked by a leak test that walks every page as every role. |
| Real adapters | Zoho Desk, Entra, Outlook, Teams, DocuSign and the Admin Excel sheet on SharePoint, plus a token manager, an adapter health page and `cfoil seed-entra`. They are built from public docs and tested against mock servers. |

## Proof numbers (from `cfoil drills` / `cfoil metrics`, method in docs/METRICS.md)
- **Drills:** 80 of 80 edge-case drills pass (139 tests).
- **Fault injection:** 1,040 runs produced 0 duplicates, and all 260 "lying success" replies were caught. With the protections switched off, the same test makes 20 duplicates in 20 runs.
- **Consistency:** 10 of 10 inputs gave identical results over 20 runs each.
- **Resignation detection:** precision 0.74, recall 0.85, on a 40-line test set.
- **Demo runs on the real TBO dummy workbook (1,951 associates):**
  - JOIN cases open from the HR feed.
  - The full e-signature flow runs and ends by opening the JOIN case.
  - 7 milestone mails were sent, and a second run sent 0.
  - An exit case ran to clearance, with MYND showing "Paid".

## How it happened (short)
The plan was split into batches.
- For each batch I wrote the brief and an agent built it test-first.
- I re-ran vet and the tests myself before accepting each batch.
- An automatic security review checked every commit. It flagged about 40 real issues (identity mix-ups, self-approval, a webhook flood, formula injection, a stale approval being reused, and so on), and each one was fixed with a test.
- One flaky test came from a real race (two background jobs creating the same task). It was fixed with a lock, not by retrying the test.

## What the team still has to do
1. **Phase 0 accounts:** DocuSign sandbox, Zoho Desk, an M365 tenant with the Admin sheet on SharePoint, and the Render env vars. Then:
   - Run the spike tests with `go test -tags integration ./...` and `CFOIL_SPIKE=1`. The checklist is in `docs/superpowers/notes/2026-12-16-spikes.md`.
   - Switch the bindings using `integrations/bindings.real.example.json`.
   - Until then the demo runs on stand-ins, and every screen says so.
2. **Approval to push** `round2` (and the unpushed commit on `main`), deploy to Render, sync the frontend mirror, and submit (task 7.7).
3. **Deck:** update the numbers from the figures above. There is no deck source in the repo.

## Known limits (honest list)
- The real adapters have not run against real accounts yet. A few Zoho search shapes are unconfirmed until the spikes run.
- MYND and Darwinbox stay as stand-ins, because there is no public API to build against.
- The joiner calendar uses fixed-date holidays only. HR must add festivals whose date moves each year.
- F&F on a termination is still computed to the original last working day. That is a payroll policy decision for the team.
