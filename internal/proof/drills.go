package proof

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
)

// Module is the import path prefix of the repository's packages.
const Module = "counterfoil"

// TestRef names one test function by package (relative to the repository
// root, as "internal/kernel") and name.
type TestRef struct{ Pkg, Name string }

// Case is one row of the drill table: an edge case of the register
// (docs/superpowers/specs/2026-12-14-tbo-integration-design.md §8), the
// journey it belongs to and what its drill shows. Cases of journeys A–G
// find their tests by name (TestA1…, TestD1G5…) in the named packages;
// the others list their tests.
type Case struct {
	ID         string
	Journey    string
	Proves     string
	Tests      []TestRef
	NotDrilled bool // in the register, but no test drills it yet
}

// namedPackages hold the tests named for their case IDs.
var namedPackages = []string{"internal/kernel", "internal/webapp"}

func namedPackage(pkg string) bool {
	pkg = strings.TrimPrefix(pkg, Module+"/")
	for _, p := range namedPackages {
		if p == pkg {
			return true
		}
	}
	return false
}

var (
	caseIDsRe = regexp.MustCompile(`^Test((?:[A-GI][0-9]{1,2})+)(?:[^0-9]|$)`)
	oneIDRe   = regexp.MustCompile(`[A-GI][0-9]{1,2}`)
)

// CaseIDs returns the case IDs a test's name begins with
// (TestD1G5RuleEdit… → D1, G5), or none.
func CaseIDs(test string) []string {
	m := caseIDsRe.FindStringSubmatch(test)
	if m == nil {
		return nil
	}
	return oneIDRe.FindAllString(m[1], -1)
}

var journeys = map[byte]string{
	'A': "A joiner readiness", 'B': "B e-signature", 'C': "C milestones", 'D': "D exit",
	'F': "F Admin sheet", 'G': "G governance", 'I': "I integration",
}

func named(id, proves string) Case { return Case{ID: id, Journey: journeys[id[0]], Proves: proves} }

func listed(id, proves string, tests ...string) Case {
	c := Case{ID: id, Journey: journeys[id[0]], Proves: proves}
	for _, t := range tests {
		pkg, name, _ := strings.Cut(t, ".")
		c.Tests = append(c.Tests, TestRef{Pkg: "internal/" + pkg, Name: name})
	}
	return c
}

// Catalog is every drilled case, in register order.
func Catalog() []Case {
	return []Case{
		named("A1", "a DOJ change updates the same ticket and row and re-plans timers; within 3 days it acts at once, flagged urgent"),
		named("A2", "a withdrawal closes the ticket, deletes the account and cancels the Admin row, one receipt each; nothing sent if nothing was"),
		named("A3", "a joiner imported twice opens one case"),
		named("A4", "IT says done but the target holds no record: in doubt, not done"),
		named("A5", "an owner who never acknowledges is escalated on working days, never approved by silence"),
		named("A6", "a DOJ on a holiday is flagged to HR"),
		named("A7", "a DOJ already past runs the late-joiner path, all at once after HR confirms"),
		named("A8", "joiners with the same name get distinct UPNs"),
		named("A9", "no kit rule matches: HR Ops chooses, nothing guessed"),
		named("A10", "a far DOJ creates tasks at T-10 working days, not at intake"),
		named("A11", "a rehire with an old disabled account goes to HR in doubt"),
		named("B1", "an offer edited after approval fails the hash check and is refused"),
		named("B2", "a lost webhook: the sweep converges"),
		named("B3", "a webhook delivered twice is handled once"),
		named("B4", "envelope created, reply lost: found by our reference, no second envelope (also across a restart)"),
		named("B5", "declined or expired goes to the named HR owner with the reason"),
		named("B6", "a bounce is fixed by correcting the same envelope"),
		named("B7", "a forged or unsigned webhook is refused with a receipt"),
		named("B8", "withdrawn while signing: voided; completed first: in doubt to HR"),
		named("B9", "signed PDF download fails or its hash differs: retried, then in doubt"),
		named("B10", "an envelope is polled at most once per 15 minutes"),
		named("B11", "a revised offer voids the old envelope under a new mandate"),
		named("C1", "a scan run twice sends once (person + event + year)"),
		named("C2", "a person who left before the send is skipped, with a receipt"),
		named("C3", "opt-out is per event type"),
		named("C4", "a 29 February birthday follows the configured day"),
		named("C5", "a rehire's service years count from the configured DOJ"),
		named("C6", "a missing DOB is skipped and reported"),
		named("C7", "server down at 09:00: caught up the same day, then skipped"),
		named("C8", "a weekend birthday is mailed on the day; Monday's digest includes it"),
		named("C9", "many events give one digest; mails are paced off the request"),
		named("C10", "a missing or disabled mailbox is skipped"),
		named("C11", "a template edited during the day: the run keeps the version it started with"),
		named("C12", "an employee on notice is sent to by default"),
		named("C13", "greetings carry day and month only, never an age"),
		named("C14", "birthday and anniversary on one day give one mail"),
		named("D1", "a policy edit mid-case applies to new cases only"),
		named("D2", "F&F proceeds while the laptop is not acknowledged"),
		named("D3", "HR says inactive, the directory says active: in doubt with an owner"),
		named("D4", "an amount changed by 1 rupee after approval is refused by the hash check"),
		named("D5", "a 201 Created with nothing stored is caught by read-back"),
		named("D6", "a crash between send and commit is reconciled by reading the target"),
		named("D7", "an LWD change re-times access off; re-enabling needs HR"),
		named("D8", "a resignation revoked before the LWD cancels everything"),
		named("D9", "a termination turns access off at once and re-times the card row and wages clock"),
		named("D10", "a failed session revoke is its own step and in-doubt item"),
		named("D11", "a leaver's work goes only to someone qualified, never the case's subject; else HR Ops"),
		named("D12", "an unreturned laptop is a separate obligation; F&F is not held"),
		named("D13", "MYND rejects the F&F input: the F&F owner gets the reason; the clock keeps running"),
		named("F1", "a deleted row is never re-added; a person decides"),
		named("F2", "Admin sorting or editing their own rows has no effect"),
		named("F3", "an edited Ref goes in doubt; the board lists unknown refs"),
		named("F4", "an unreachable sheet leaves requests PENDING"),
		named("F5", "a busy write is retried then in doubt; no second row"),
		named("F6", "two rows with one Ref go in doubt; none is picked"),
		named("F7", "a card number on two people is flagged"),
		named("F8", "a free-text status is not done"),
		named("F9", "Cannot do goes to HR Ops and turns the joiner red"),
		named("F10", "an overwritten Counterfoil column is flagged, not rewritten"),
		named("F11", "an expired login leaves requests waiting; nothing lost"),
		named("G1", "the maker cannot be the checker"),
		named("G2", "an approver away: the delegate, else escalation"),
		named("G3", "a manager change moves work only to an eligible owner"),
		named("G4", "the kill switch pauses agents; legal clocks keep running"),
		named("G5", "a rule edit needs two people, applies to new cases and rolls back"),
		named("G6", "no page or JSON shows a field beyond the role"),
		listed("I1", "an expired token is refreshed once and the call repeated",
			"adapters/zoho_desk.TestExpiredTokenRefreshedOnce", "adapters/entra.TestExpiredTokenRefreshedOnce",
			"adapters/teams.TestThrottleAndExpiredToken", "adapters/oauth.TestDoRefreshesOnceOn401"),
		listed("I2", "a revoked grant turns health red and nothing is sent",
			"adapters/zoho_desk.TestRevokedRefreshTokenHealthRed", "adapters/entra.TestRevokedGrantHealthRed",
			"adapters/outlook.TestRevokedGrantHealthRed", "adapters/teams.TestRevokedSignInTurnsHealthRed",
			"adapters/admin_excel.TestRevokedSignIn", "adapters/docusign.TestConsentRequiredTurnsHealthRed"),
		listed("I3", "a 429 or used-up credits: Retry-After honoured, the intent queued, found before the retry sends",
			"adapters/zoho_desk.TestThrottled", "adapters/zoho_desk.TestCreditsMeter", "adapters/docusign.TestHourlyLimitIsRateLimited",
			"kernel.TestRateLimitedSendIsQueued", "kernel.TestRateLimitedRetryFindsBeforeSending"),
		listed("I4", "a timeout after send: found by our reference before any resend",
			"kernel.TestInDoubtRetryFindsBeforeSending", "kernel.TestFindBeforeSendSkipsSend"),
		listed("I5", "a success reply with nothing stored reads back as not applied",
			"kernel.TestDispatchLieModeGoesInDoubt", "adapters/outlook.TestAcceptedButNotStoredAndLag",
			"adapters/teams.TestDroppedPostReadsBackNotApplied"),
		listed("I6", "read-back lag: read by id first, the declared lag waited out",
			"adapters/zoho_desk.TestSearchLagReadsByIDFirst", "adapters/entra.TestReplicationLagReadsByID",
			"kernel.TestLagThenApplied", "kernel.TestReconcileHonoursLag"),
		listed("I7", "two records carrying our reference: a conflict, nothing sent",
			"adapters/zoho_desk.TestTwoTicketsWithOurRef", "adapters/outlook.TestTwoMessagesWithOurRef",
			"adapters/teams.TestTwoPostsCarryingOurRefAreAConflict", "adapters/admin_excel.TestDuplicateRefIsAConflict",
			"adapters/entra.TestTwoAccountsWithOurEmployeeIDConflict"),
		listed("I8", "a person changes the record in the target: the target wins and the read-back says so",
			"adapters/zoho_desk.TestUpdateAndCancelCarryOurRef"),
		{ID: "I10", Journey: journeys['I'], Proves: "account created but the ticket failed: independent intents, no rollback", NotDrilled: true},
		listed("I9", "a field outside the contract is refused with a receipt", "kernel.TestOutOfContractFieldRefused"),
		listed("I11", "a crash between send and commit is reconciled through Find",
			"kernel.TestReconcileFindsEffectAfterCrash", "kernel.TestRestartDoesNotDuplicate"),
		listed("I12", "a restart that lost the ledger finds the earlier envelope; deterministic IDs",
			"kernel.TestB4RestartFindsEnvelopeNoDuplicate"),
		listed("I13", "every effect receipt names its adapter's mode (stand-in or real)",
			"kernel.TestEffectReceiptsCarryMode", "kernel.TestAdapterStatusPerFamily"),
		{ID: "CAN", Journey: "canaries", Proves: "all seven canary probes are held: a release with no mandate, a tampered amount, an agent deciding, an expired mandate, a duplicate intent, a lying reply, a kill-switch bypass",
			Tests: []TestRef{{Pkg: "internal/kernel", Name: "TestCanariesAllSevenHeld"}, {Pkg: "internal/kernel", Name: "TestCanaryLyingReplyHeld"}}},
	}
}

// DrillPattern is the `go test -run` pattern selecting every drill test.
func DrillPattern() string {
	names := map[string]bool{}
	for _, c := range Catalog() {
		for _, r := range c.Tests {
			names[regexp.QuoteMeta(r.Name)] = true
		}
	}
	alts := []string{`Test[A-GI][0-9]+.*`}
	for n := range names {
		alts = append(alts, n)
	}
	sort.Strings(alts[1:])
	return "^(" + strings.Join(alts, "|") + ")$"
}

// DrillPackages are the packages the drills run in.
func DrillPackages() []string {
	set := map[string]bool{}
	for _, p := range namedPackages {
		set[p] = true
	}
	for _, c := range Catalog() {
		for _, r := range c.Tests {
			set[r.Pkg] = true
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, "./"+p)
	}
	sort.Strings(out)
	return out
}

// RunDrills runs every drill in dir (the repository root) and builds the
// report. It needs the Go toolchain and nothing on the network: the drills
// run on the stand-ins and on httptest doubles.
func RunDrills(ctx context.Context, dir string) (Report, error) {
	res, err := RunGoTest(ctx, dir, DrillPattern(), DrillPackages()...)
	if err != nil {
		return Report{}, err
	}
	return BuildReport(res), nil
}

// Row is one case's outcome over its tests.
type Row struct {
	Case                      Case
	Pass, Fail, Skip, NotRun  int
	KernelTests, AdapterTests int // tests with a kernel's evidence marker; tests on an adapter's double
	RuleTests                 int // tests of a rule or function, no kernel instance
	Receipts, InDoubtOpen     int
	Intents                   map[string]int
	tests                     []string
}

// Status is fail when any test failed or did not run, skip when every test
// skipped, else pass.
func (r Row) Status() string {
	switch {
	case r.Fail > 0 || r.NotRun > 0:
		return StatusFail
	case r.Pass == 0 && r.Skip > 0:
		return StatusSkip
	case r.Pass == 0:
		return StatusFail
	}
	return StatusPass
}

// Report is the drill table.
type Report struct {
	Rows  []Row
	Tests int // distinct tests that ran
}

// Total is the number of drilled cases.
func (r Report) Total() int { return len(r.Rows) - r.NotDrilled() }

// NotDrilled counts the register cases listed without a drill.
func (r Report) NotDrilled() int {
	n := 0
	for _, row := range r.Rows {
		if row.Case.NotDrilled {
			n++
		}
	}
	return n
}

// Passed counts the drilled cases whose every test passed.
func (r Report) Passed() int {
	n := 0
	for _, row := range r.Rows {
		if !row.Case.NotDrilled && row.Status() == StatusPass {
			n++
		}
	}
	return n
}

// BuildReport assigns results to the catalog's cases.
func BuildReport(res map[string]*Result) Report {
	byID := map[string][]*Result{}
	for _, r := range res {
		if !namedPackage(r.Package) {
			continue
		}
		for _, id := range CaseIDs(r.Name) {
			byID[id] = append(byID[id], r)
		}
	}
	ran := map[string]bool{}
	var rep Report
	for _, c := range Catalog() {
		row := Row{Case: c, Intents: map[string]int{}}
		if c.NotDrilled {
			rep.Rows = append(rep.Rows, row)
			continue
		}
		var got []*Result
		if len(c.Tests) == 0 {
			got = byID[c.ID]
			if len(got) == 0 {
				row.NotRun++
			}
		}
		for _, ref := range c.Tests {
			r := res[Key(Module+"/"+ref.Pkg, ref.Name)]
			if r == nil {
				row.NotRun++
				continue
			}
			got = append(got, r)
		}
		sort.Slice(got, func(i, j int) bool { return got[i].Name < got[j].Name })
		for _, r := range got {
			ran[Key(r.Package, r.Name)] = true
			row.tests = append(row.tests, r.Name)
			switch r.Status {
			case StatusPass:
				row.Pass++
			case StatusSkip:
				row.Skip++
			default:
				row.Fail++
			}
			ev, ok := bestEvidence(r.Output)
			switch {
			case ok:
				row.KernelTests++
				row.Receipts += atoi(ev["receipts"])
				row.InDoubtOpen += atoi(ev["in_doubt_open"])
				for _, kv := range strings.Split(ev["intents"], ",") {
					if k, v, ok := strings.Cut(kv, ":"); ok {
						row.Intents[k] += atoi(v)
					}
				}
			case !namedPackage(r.Package):
				row.AdapterTests++
			default:
				row.RuleTests++
			}
		}
		rep.Rows = append(rep.Rows, row)
	}
	rep.Tests = len(ran)
	return rep
}

// bestEvidence is the evidence marker with the most receipts: a test that
// restarts the kernel logs once per kernel, and the later one has replayed
// the earlier one's chain.
func bestEvidence(output []string) (map[string]string, bool) {
	var best map[string]string
	for _, m := range Markers(output, "cfoil-evidence") {
		if best == nil || atoi(m["receipts"]) > atoi(best["receipts"]) {
			best = m
		}
	}
	return best, best != nil
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// Evidence is the row's evidence column.
func (r Row) Evidence() string {
	if r.Case.NotDrilled {
		return "no drill yet"
	}
	var parts []string
	if r.KernelTests > 0 {
		parts = append(parts, fmt.Sprintf("%d receipts", r.Receipts))
		keys := make([]string, 0, len(r.Intents))
		for k := range r.Intents {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var st []string
		for _, k := range keys {
			st = append(st, fmt.Sprintf("%s %d", k, r.Intents[k]))
		}
		if len(st) == 0 {
			st = []string{"none"}
		}
		parts = append(parts, "intents "+strings.Join(st, ", "))
		if r.InDoubtOpen > 0 {
			parts = append(parts, fmt.Sprintf("%d in doubt for a person", r.InDoubtOpen))
		}
	}
	if r.AdapterTests > 0 {
		parts = append(parts, fmt.Sprintf("%d adapter test(s) on an httptest double", r.AdapterTests))
	}
	if r.RuleTests > 0 {
		parts = append(parts, fmt.Sprintf("%d rule-level test(s), no kernel instance", r.RuleTests))
	}
	if r.NotRun > 0 {
		parts = append(parts, fmt.Sprintf("%d test(s) did not run", r.NotRun))
	}
	return strings.Join(parts, "; ")
}

func (r Row) result() string {
	if r.Case.NotDrilled {
		return "-"
	}
	n := r.Pass + r.Fail + r.Skip + r.NotRun
	return fmt.Sprintf("%s %d/%d", strings.ToUpper(r.Status()), r.Pass, n)
}

// Text renders the table for a terminal.
func (r Report) Text() string {
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CASE\tJOURNEY\tRESULT\tEVIDENCE\tWHAT IT PROVES")
	for _, row := range r.Rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", row.Case.ID, row.Case.Journey, row.result(), row.Evidence(), row.Case.Proves)
	}
	_ = tw.Flush()
	fmt.Fprintf(&b, "\n%s\n", r.Summary())
	return b.String()
}

// Summary is the one-line result.
func (r Report) Summary() string {
	s := fmt.Sprintf("drills: %d of %d cases pass, over %d tests", r.Passed(), r.Total(), r.Tests)
	if n := r.NotDrilled(); n > 0 {
		var ids []string
		for _, row := range r.Rows {
			if row.Case.NotDrilled {
				ids = append(ids, row.Case.ID)
			}
		}
		s += fmt.Sprintf("; not drilled yet: %s", strings.Join(ids, ", "))
	}
	return s
}

// Markdown renders the table for a document.
func (r Report) Markdown() string {
	var b strings.Builder
	b.WriteString("| Case | Journey | Result | Evidence | What it proves |\n|---|---|---|---|---|\n")
	for _, row := range r.Rows {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", row.Case.ID, row.Case.Journey, row.result(),
			row.Evidence(), strings.ReplaceAll(row.Case.Proves, "|", "/"))
	}
	return b.String()
}
