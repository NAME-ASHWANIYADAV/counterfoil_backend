# Product

<!-- impeccable:product-schema 1 -->

## Platform

web

## Users
Primary, for now: a first-time visitor (a VoyageHack judge, a TBO stakeholder, or anyone new)
who has never seen the product and must understand in one look what it is, how it works and
where to click. Confirmed by the team on 23 Dec 2026.

Secondary: the people who use it at TBO, each through a role: an employee who is leaving, a
team manager, payroll, HR operations, HR admin, internal audit, the IT desk and the admin desk.

## Product Purpose
Counterfoil does the HR follow-up work when someone joins or leaves TBO: it plans the steps from
company rules, gets the named approvals, carries out the work in other teams' systems (IT
tickets, email, e-signature, payroll), reads each system back to confirm it really happened, and
keeps a numbered, signed receipt of every step. Success: nothing is forgotten, nothing is claimed
done that was not done, and an auditor can check the whole record offline.

## Positioning
"Done means confirmed": a step counts only when the target system's own record confirms it, and
every state change leaves a hash-chained receipt (the "counterfoil", like a cheque-book stub).
People decide; fixed rules compute dates, money and approvers; the AI only reads and drafts.

## Operating Context
Sits beside Darwinbox (the HR system of record) and TBO's other tools: Zoho for IT tickets,
Microsoft 365 for accounts and mail, DocuSign for offer letters, payroll and admin desks.
Four journeys: joiner readiness, offer e-signature, birthday and anniversary milestones, exit
clearance and final settlement, plus controlled rule changes.

## Capabilities and Constraints
- Server-rendered Go templates (`internal/webapp/templates`), one CSS file
  (`internal/webapp/static/app.css`), a small `app.js`; no JS framework. Go standard library plus
  the Anthropic SDK.
- Persona sign-in stands in for single sign-on; a PIN is asked only at binding decisions.
- All people and data are synthetic. Mail goes only to an allowlist.
- AI: Claude Haiku 5.5, read-and-draft only, through typed tools. With no key the product runs
  on rules and says so.
- Terminology to keep: counterfoil (receipt), case, mandate (written permission for automation),
  in doubt (a step that could not be confirmed), clock (legal or policy deadline).

## Brand Commitments
- Name: Counterfoil. Wordmark COUNTER|FOIL with the perforation motif.
- Uses TBO's own design language measured from TBO's live products (navy #014693, blue #307FE2,
  orange #F36B21, Montserrat and Open Sans, IBM Plex Mono for evidence). No TBO logo.
- Never claim "exactly once", "guaranteed", "tamper-proof", "first" or "only".

## Evidence on Hand
Live demo data only (synthetic personas in `rules/users.json`, employees in
`rules/employees.json`). No testimonials, customer logos or usage numbers exist; do not invent any.

## Product Principles
- Named people decide; agents do the rest.
- A reply is a claim; the record is the fact.
- Never guess: an unconfirmed step goes to a person.
- Explain in plain words first; the precise vocabulary comes second.

## Accessibility & Inclusion
Plain language for non-specialists, visible keyboard focus, readable contrast, reduced motion respected.
