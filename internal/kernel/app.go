package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/core"
	"counterfoil/internal/hris"
	"counterfoil/internal/intake"
)

// Config wires one cfoil instance.
type Config struct {
	DataDir         string
	MocksURL        string // base URL of the target stand-ins
	SignerURL       string
	ExtDir          string // extensions/
	PolicyPath      string
	RulesPath       string
	UsersPath       string
	EmployeesPath   string
	CheckpointEvery int64
	DispatchTimeout time.Duration
	SettleWait      time.Duration // out-of-model grace before in-doubt
	// QueueWindow bounds how long a rate-limited intent may wait for the
	// target (I3), from when it was first queued; past it, a person
	// decides. Zero means 15 minutes.
	QueueWindow time.Duration
	// IntegrationsDir holds bindings.json and contracts/. Empty means the
	// "integrations" directory beside ExtDir.
	IntegrationsDir string
	// Registry, when set, is used instead of building one from
	// IntegrationsDir. Tests use it to inject adapters.
	Registry *adapters.Registry
	// HRISURL is the HRIS API root (for the stand-in, its host followed
	// by /darwinbox). Empty means no HRIS polling.
	HRISURL       string
	HRISKey       string
	HRISPollEvery time.Duration // default 5 min
	// HRISSource reads one associate record. Empty means the HRIS client
	// at HRISURL (or none when HRISURL is empty). Tests inject a fake.
	HRISSource HRISSource
	// ConnectHMAC is the key DocuSign Connect webhooks are signed with.
	// Empty means CFOIL_DOCUSIGN_CONNECT_HMAC; with neither, every webhook
	// is refused.
	ConnectHMAC string
	// Now is the clock for intervals (the e-signature sweep) and the time
	// of day of the milestone scan. Nil means time.Now; tests drive it.
	Now func() time.Time
	// Sleep paces milestone mails (C9). Nil means time.Sleep; tests record.
	Sleep func(time.Duration)
}

// HRISSource reads one associate record by id (hris.Client satisfies it).
type HRISSource interface {
	Get(ctx context.Context, id string) (hris.Associate, error)
}

// App is the kernel: all state is rebuilt by replaying the receipt chain,
// so the receipts are not beside the system of record — they are it.
type App struct {
	cfg    Config
	chain  *core.Chain
	ledger *core.Ledger
	rules  *RulePack

	adapters *adapters.Registry
	faults   map[string]*fault.Injector // by adapter name

	mu        sync.Mutex
	users     map[string]core.User
	employees map[string]core.Employee
	reserved  []ReservedDef
	fields    *FieldPolicy      // policy/fields.json, beside the reserved floor
	personas  map[string]string // user id -> HRIS associate id (rules/personas.json)

	// Change control (change.go): every version of each rule set and
	// package, the one in force, the stack to roll back to, and the
	// proposals. Rebuilt from change receipts on replay.
	versions    map[string][]docVersion
	activeVer   map[string]int
	prevActive  map[string][]int
	changes     map[string]*Change
	changeMu    sync.Mutex                    // one confirmation at a time
	approvers   atomic.Pointer[ApproverRules] // rules/approvers.json (G2)
	allowlist   atomic.Pointer[Allowlist]     // rules/allowlist.json (O2)
	schedDone   map[string]bool               // package|date schedules scanned (memory)
	packages    map[string]*Package
	cases       map[string]*core.Case
	approvals   map[string]*core.Approval
	mandates    map[string]*core.Mandate
	indoubt     map[string]*core.InDoubtItem
	tasks       map[string]*core.Task
	obligations map[string]*core.Obligation
	kill        KillSwitch
	canary      map[string]map[string]any
	modelCalls  int
	modelTokens int64
	tamperNext  bool // demo: tamper the next reserved dispatch by one rupee
	counters    map[string]int

	chat    *core.Log // personal text lives here, NOT in receipts
	svy     *core.Log // survey answers: same rule — the receipt carries a hash
	chatMu  sync.Mutex
	chatLog map[string][]ChatMsg // case id -> transcript (memory)

	router *Router

	calendar        atomic.Pointer[Calendar]        // working days (rules/calendar.json); swapped by a rule change
	timers          map[string]*Timer               // rebuilt from timer receipts on replay
	timerMu         sync.Mutex                      // serialises firing
	esc             atomic.Pointer[EscalationRules] // ladder timings in force (rules/escalation.json)
	acked           map[string]bool                 // task ids acknowledged by their owner
	joiners         atomic.Pointer[JoinerRules]     // kit rules and eligibility (rules/joiners.json); nil if absent
	exits           *ExitRules                      // exit timings (rules/exits.json; defaults when absent)
	contacts        *core.Log                       // personal contact details: kept out of receipts
	pendingContacts *core.Log                       // requested address corrections, on file only once granted
	offers          *OfferTemplates                 // offer letter templates (rules/offers.json); nil if absent
	docs            DocStore                        // rendered documents by hash (out of the receipts)
	signed          DocStore                        // signed combined PDFs by hash (out of the receipts)

	hrisSrc     HRISSource      // associate lookups for joiner intake; nil when none
	joinerQueue []joinerEvent   // joiner events in receipt order (rebuilt on replay)
	hrisApplied map[string]bool // event keys whose effect on a case is receipted
	hrisSeen    map[string]bool // event keys already receipted (rebuilt on replay)
	hrisHeld    []intake.Event  // held by the circuit breaker (memory; guarded by mu)
	ingestMu    sync.Mutex
	hrisPoller  *intake.Poller

	// Intents a goroutine is dispatching or reconciling right now, so the
	// tick reconciler never works on an intent beside its own dispatch.
	inflightMu sync.Mutex
	inflight   map[string]bool
	reconTried map[string]time.Time // last tick reconciliation per intent key

	esignMu   sync.Mutex // serialises webhook handling and envelope reads
	docMu     sync.Mutex // one signed-document download at a time
	contactMu sync.Mutex // an address's owner check and its append to the contacts store, together
	// workMu serialises creating a case's open work (tasks, approvals) with
	// a revoke's sweep of it: the engine starts steps from several
	// goroutines (the tick, an effect's own Evaluate), so a check-then-create
	// must not interleave with another or with the sweep.
	workMu      sync.Mutex
	stopping    map[string]bool      // cases whose open work is being cancelled; no new work starts (under workMu)
	esignSeen   map[string]bool      // webhook keys already receipted (rebuilt on replay)
	refusedWin  time.Time            // start of the current refusal window (memory)
	refusedLeft int                  // refusals in that window not yet receipted
	esignSwept  time.Time            // last sweep (rebuilt from esign.sweep receipts)
	esignRead   map[string]time.Time // last read per envelope id (rebuilt from esign.envelope.read)

	// beforeDecideLock, when set (tests only), runs in DecideApproval after
	// its first checks and before it takes workMu.
	beforeDecideLock func()

	milestones atomic.Pointer[MilestoneRules] // rules/milestones.json; nil if absent
	roster     HRISRoster                     // the whole HRIS roster; nil when the HRIS source cannot list it
	msMu       sync.Mutex                     // one milestone run at a time
	msDays     map[string]*msDay              // run state by date (rebuilt from milestone receipts)
	msKeys     map[string]string              // MS ids already handled: sent or skipped (rebuilt)
	msOptOut   map[string]bool                // "<associate id>|<event type>" opted out (rebuilt)
	// msTemplates holds every version of every greeting, oldest first:
	// version 1 from rules/milestone_templates.json, later ones from
	// milestone.template.published receipts.
	msTemplates map[string][]MilestoneTemplate
	msOut       *core.Log      // rendered greetings and digests, by case: kept out of receipts
	msDigest    []msDigestItem // milestones for the digest, by send date (rebuilt from case.opened)
}

type ChatMsg struct {
	CaseID string    `json:"case_id"`
	From   string    `json:"from"` // user id or "counterfoil"
	Text   string    `json:"text"`
	Kind   string    `json:"kind,omitempty"` // "" | card | system
	TS     time.Time `json:"ts"`
}

func New(cfg Config) (*App, error) {
	if cfg.CheckpointEvery == 0 {
		cfg.CheckpointEvery = 10
	}
	if cfg.DispatchTimeout == 0 {
		cfg.DispatchTimeout = 1500 * time.Millisecond
	}
	if cfg.SettleWait == 0 {
		cfg.SettleWait = 3 * time.Second
	}
	if cfg.HRISPollEvery == 0 {
		cfg.HRISPollEvery = 5 * time.Minute
	}
	// The outlook adapter checks the allowlist in force again before it
	// sends; it reads it through the App built below.
	var appRef atomic.Pointer[App]
	reg, faults := cfg.Registry, map[string]*fault.Injector{}
	if reg == nil {
		var err error
		reg, faults, err = buildRegistry(cfg, func(addr string) bool {
			app := appRef.Load()
			if app == nil {
				return false
			}
			why, _ := recipientRefusal(app.Allowlist(), "mail.send", map[string]any{"email": addr})
			return why == ""
		})
		if err != nil {
			return nil, fmt.Errorf("integrations: %w", err)
		}
	}
	if err := reg.Validate(); err != nil {
		return nil, fmt.Errorf("integrations: %w", err)
	}
	chain, err := core.OpenChain(cfg.DataDir, cfg.SignerURL, cfg.CheckpointEvery)
	if err != nil {
		return nil, err
	}
	led, err := core.OpenLedger(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	chat, err := core.OpenLog(filepath.Join(cfg.DataDir, "chat.jsonl"))
	if err != nil {
		return nil, err
	}
	svy, err := core.OpenLog(filepath.Join(cfg.DataDir, "surveys.jsonl"))
	if err != nil {
		return nil, err
	}
	contacts, err := core.OpenLog(filepath.Join(cfg.DataDir, "contacts.jsonl"))
	if err != nil {
		return nil, err
	}
	pendingContacts, err := core.OpenLog(filepath.Join(cfg.DataDir, "contacts_pending.jsonl"))
	if err != nil {
		return nil, err
	}
	msOut, err := core.OpenLog(filepath.Join(cfg.DataDir, "milestones_out.jsonl"))
	if err != nil {
		return nil, err
	}
	a := &App{
		cfg: cfg, chain: chain, ledger: led, chat: chat, svy: svy, contacts: contacts, pendingContacts: pendingContacts, msOut: msOut,
		adapters: reg, faults: faults,
		users: map[string]core.User{}, employees: map[string]core.Employee{},
		packages: map[string]*Package{}, cases: map[string]*core.Case{},
		approvals: map[string]*core.Approval{}, mandates: map[string]*core.Mandate{},
		indoubt: map[string]*core.InDoubtItem{}, tasks: map[string]*core.Task{},
		obligations: map[string]*core.Obligation{}, canary: map[string]map[string]any{},
		counters: map[string]int{}, chatLog: map[string][]ChatMsg{},
		hrisSeen: map[string]bool{}, timers: map[string]*Timer{},
		acked: map[string]bool{}, hrisApplied: map[string]bool{},
		esignSeen: map[string]bool{}, esignRead: map[string]time.Time{},
		msDays: map[string]*msDay{}, msKeys: map[string]string{}, msOptOut: map[string]bool{},
		msTemplates: map[string][]MilestoneTemplate{}, stopping: map[string]bool{},
		versions: map[string][]docVersion{}, activeVer: map[string]int{}, prevActive: map[string][]int{},
		changes: map[string]*Change{}, schedDone: map[string]bool{},
	}
	appRef.Store(a)
	a.docs = DocStore{Dir: filepath.Join(cfg.DataDir, "documents")}
	a.signed = DocStore{Dir: filepath.Join(cfg.DataDir, "documents", "signed"), Ext: ".pdf"}
	a.router = NewRouter(a)
	switch {
	case cfg.HRISSource != nil:
		a.hrisSrc = cfg.HRISSource
	case cfg.HRISURL != "":
		a.hrisSrc = hris.NewClient(cfg.HRISURL, cfg.HRISKey, nil)
	}
	if r, ok := a.hrisSrc.(HRISRoster); ok {
		a.roster = r
	}

	if err := a.loadStatics(); err != nil {
		return nil, err
	}
	// Replay the chain to rebuild state.
	rs, err := core.ReadAll[core.Receipt](filepath.Join(cfg.DataDir, "receipts.jsonl"))
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	for _, r := range rs {
		a.apply(r)
	}
	a.mu.Unlock()
	// Replay chat transcripts (demo convenience; personal text, not receipts).
	msgs, _ := core.ReadAll[ChatMsg](chat.Path())
	for _, m := range msgs {
		a.chatLog[m.CaseID] = append(a.chatLog[m.CaseID], m)
	}
	// First boot: receipt the floor and the built-in package activation.
	if len(rs) == 0 {
		if err := a.bootstrap(); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// Close releases the open log files.
func (a *App) Close() error {
	return errors.Join(a.chain.Close(), a.ledger.Close(), a.chat.Close(), a.svy.Close(), a.contacts.Close(), a.pendingContacts.Close(), a.msOut.Close())
}

func (a *App) loadStatics() error {
	read := func(path string, v any) error {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return json.Unmarshal(b, v)
	}
	var users []core.User
	if err := read(a.cfg.UsersPath, &users); err != nil {
		return fmt.Errorf("users: %w", err)
	}
	for _, u := range users {
		a.users[u.ID] = u
	}
	var emps []core.Employee
	if err := read(a.cfg.EmployeesPath, &emps); err != nil {
		return fmt.Errorf("employees: %w", err)
	}
	for _, e := range emps {
		a.employees[e.ID] = e
	}
	rsv, err := LoadReserved(a.cfg.PolicyPath)
	if err != nil {
		return fmt.Errorf("reserved: %w", err)
	}
	a.reserved = rsv
	fp, err := LoadFieldPolicy(filepath.Join(filepath.Dir(a.cfg.PolicyPath), "fields.json"))
	if err != nil {
		return err
	}
	a.fields = fp
	if a.personas, err = loadPersonas(a.rulesFile("personas.json")); err != nil {
		return err
	}
	rp, err := LoadRules(a.cfg.RulesPath)
	if err != nil {
		return fmt.Errorf("rules: %w", err)
	}
	a.rules = rp
	cal, err := LoadCalendar(a.rulesFile("calendar.json"))
	if err != nil {
		return fmt.Errorf("calendar: %w", err)
	}
	a.calendar.Store(cal)
	esc, err := LoadEscalation(a.rulesFile("escalation.json"))
	if err != nil {
		return fmt.Errorf("escalation: %w", err)
	}
	a.esc.Store(esc)
	ex, err := LoadExitRules(a.rulesFile("exits.json"))
	if err != nil {
		return err
	}
	a.exits = ex
	if _, err := os.Stat(a.rulesFile("offers.json")); err == nil {
		ot, err := LoadOfferTemplates(a.rulesFile("offers.json"))
		if err != nil {
			return fmt.Errorf("offers: %w", err)
		}
		a.offers = ot
	}
	if _, err := os.Stat(a.rulesFile("milestones.json")); err == nil {
		mr, err := LoadMilestoneRules(a.rulesFile("milestones.json"))
		if err != nil {
			return err
		}
		a.milestones.Store(mr)
		tm, err := LoadMilestoneTemplates(a.rulesFile("milestone_templates.json"))
		if err != nil {
			return err
		}
		for _, e := range mr.Events {
			if len(tm[e.Key()]) == 0 {
				return fmt.Errorf("milestones: event %s has no greeting in milestone_templates.json", e.Key())
			}
		}
		a.msTemplates = tm
	}
	if _, err := os.Stat(a.rulesFile("joiners.json")); err == nil {
		jr, err := LoadJoinerRules(a.rulesFile("joiners.json"))
		if err != nil {
			return fmt.Errorf("joiners: %w", err)
		}
		a.joiners.Store(jr)
	}
	dirs, err := os.ReadDir(a.cfg.ExtDir)
	if err != nil {
		return fmt.Errorf("extensions: %w", err)
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		m, err := LoadManifest(filepath.Join(a.cfg.ExtDir, d.Name()))
		if err != nil {
			return fmt.Errorf("package %s: %w", d.Name(), err)
		}
		a.packages[m.Name] = &Package{Manifest: *m, Dir: filepath.Join(a.cfg.ExtDir, d.Name())}
	}
	return a.loadVersions()
}

// rulesFile is the path of a rule file kept beside the rule pack.
func (a *App) rulesFile(name string) string {
	return filepath.Join(filepath.Dir(a.cfg.RulesPath), name)
}

func (a *App) bootstrap() error {
	if err := a.emit(core.Receipt{
		Action: "platform.initialised", ActorType: "system",
		Data: map[string]any{
			"product": "Counterfoil", "note": "reserved floor loaded from policy/reserved.json",
			"floor_count": len(a.reserved)},
	}); err != nil {
		return err
	}
	// The exits package ships pre-activated so the demo opens on a working
	// journey; the activation is still receipted, with its certificate.
	if p, ok := a.packages["exits"]; ok {
		res := CheckManifest(&p.Manifest, func(action string) (ReservedDef, bool) { return a.Reserved(action) })
		if res.Errors > 0 {
			return fmt.Errorf("built-in exits package fails its own admission check: %+v", res.Findings)
		}
		if err := a.emit(core.Receipt{
			Action: "package.checked", ActorType: "system", ActorID: "bootstrap",
			Data: map[string]any{"package": "exits", "errors": 0, "warnings": res.Warnings,
				"certificate": res.Cert, "stages": "schema + lint only (crash test, Cedar and SymCC stages: design, not built)"},
		}); err != nil {
			return err
		}
		if err := a.emit(core.Receipt{
			Action: "package.activated", ActorType: "system", ActorID: "bootstrap",
			Data: map[string]any{"package": "exits", "certificate": res.Cert,
				"proposed_by": "bootstrap", "confirmed_by": "bootstrap",
				"note": "built-in demo package; team activation shown live with the onboarding package"},
		}); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- emit / apply

// emit appends a receipt to the chain and applies it to state. Callers
// must NOT hold a.mu.
func (a *App) emit(r core.Receipt) error {
	a.stampMode(&r)
	done, err := a.chain.Append(r)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.apply(done)
	a.mu.Unlock()
	a.tryCloseClocks(done)
	return nil
}

// stampMode records on every effect receipt whether the system it is about
// is a stand-in or the real one (I13): the adapter bound to the effect's
// action and its contract's mode, as they were when the receipt was made.
func (a *App) stampMode(r *core.Receipt) {
	if !strings.HasPrefix(r.Action, "effect.") || a.adapters == nil {
		return
	}
	if _, has := r.Data["mode"]; has {
		return
	}
	action := str(r.Data, "action")
	if action == "" {
		if k := str(r.Data, "intent_key"); k != "" {
			for _, in := range a.ledger.All() {
				if core.Short(in.Key) == k {
					action = in.Action
					break
				}
			}
		}
	}
	if action == "" {
		return
	}
	ad, _, err := a.adapters.Resolve(action)
	if err != nil {
		return
	}
	if r.Data == nil {
		r.Data = map[string]any{}
	}
	r.Data["mode"] = ad.Contract().Mode
	if _, has := r.Data["adapter"]; !has {
		r.Data["adapter"] = ad.Name()
	}
}

func asJSON[T any](v any) (T, bool) {
	var out T
	b, err := json.Marshal(v)
	if err != nil {
		return out, false
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return out, false
	}
	return out, true
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// apply folds one receipt into state. It must be deterministic: replaying
// the chain from zero rebuilds exactly this state. Called with a.mu held.
func (a *App) apply(r core.Receipt) {
	d := r.Data
	switch r.Action {
	case "employee.created":
		if e, ok := asJSON[core.Employee](d["employee"]); ok {
			a.employees[e.ID] = e
			a.noteID("employee", e.ID)
		}
	case "case.opened":
		c, ok := asJSON[core.Case](d["case"])
		if !ok {
			return
		}
		cc := c
		if cc.Steps == nil {
			cc.Steps = map[string]*core.StepState{}
		}
		a.stampVersions(&cc)
		a.cases[cc.ID] = &cc
		a.noteID("case", cc.ID)
		if cc.Package == "milestones" {
			a.applyMilestoneCase(&cc)
		}
	case "case.updated":
		if c := a.cases[r.CaseID]; c != nil {
			if facts, ok := d["facts"].(map[string]any); ok {
				if c.Facts == nil {
					c.Facts = map[string]any{}
				}
				for k, v := range facts {
					c.Facts[k] = v
				}
			}
			if v := str(d, "bound_lwd"); v != "" {
				c.BoundLWD = v
			}
			if v, ok := d["buyout"].(bool); ok {
				c.Buyout = v
			}
			if v, ok := d["sealed"].(bool); ok {
				c.Sealed = v
			}
		}
	case "case.closed":
		if c := a.cases[r.CaseID]; c != nil {
			c.Status = core.CaseClosed
			c.ClosedAt = r.TS
		}
	case "step.status":
		if c := a.cases[r.CaseID]; c != nil {
			st := c.Steps[r.StepID]
			if st == nil {
				st = &core.StepState{ID: r.StepID}
				c.Steps[r.StepID] = st
			}
			st.Status = core.StepStatus(str(d, "status"))
			if v := str(d, "actor"); v != "" {
				st.Actor = v
			}
			if v, ok := d["human_touch"].(bool); ok {
				st.HumanTouch = v
			}
			if v := r.Evidence; v != "" {
				st.Evidence = v
			}
			if v := str(d, "note"); v != "" {
				st.Note = v
			}
			if st.Status == core.StepDone {
				st.DoneAt = r.TS
			}
		}
	case "approval.created":
		ap, ok := asJSON[core.Approval](d["approval"])
		if ok {
			cp := ap
			a.approvals[cp.ID] = &cp
			a.noteID("approval", cp.ID)
		}
	case "approval.decided":
		if ap := a.approvals[str(d, "approval_id")]; ap != nil {
			ap.Status = core.ApprovalStatus(str(d, "status"))
			ap.Decided = r.TS
			ap.Reason = str(d, "reason")
			if req, ok := d["request"].(map[string]any); ok {
				ap.Request = req
			}
		}
	case "approval.withdrawn":
		if ap := a.approvals[str(d, "approval_id")]; ap != nil {
			ap.Status = core.ApprovalWithdrawn
			ap.Decided = r.TS
			ap.Reason = str(d, "reason")
		}
	case "mandate.issued":
		m, ok := asJSON[core.Mandate](d["mandate"])
		if ok {
			cp := m
			a.mandates[cp.ID] = &cp
			a.noteID("mandate", cp.ID)
		}
	case "mandate.used", "mandate.revoked":
		if m := a.mandates[str(d, "mandate_id")]; m != nil {
			if m.UsedAt.IsZero() {
				m.UsedAt = r.TS
			}
			if r.Action == "mandate.revoked" {
				m.RevokedAt = r.TS
			}
		}
	case "indoubt.opened":
		it, ok := asJSON[core.InDoubtItem](d["item"])
		if ok {
			cp := it
			a.indoubt[cp.ID] = &cp
			a.noteID("indoubt", cp.ID)
		}
	case "indoubt.resolved":
		if it := a.indoubt[str(d, "item_id")]; it != nil {
			it.Open = false
			it.Resolved = r.TS
			it.Resolution = str(d, "resolution")
			it.ResolvedBy = r.ActorID
		}
	case "task.created":
		t, ok := asJSON[core.Task](d["task"])
		if ok {
			cp := t
			a.tasks[cp.ID] = &cp
			a.noteID("task", cp.ID)
		}
	case "employee.manager.changed":
		if e, ok := a.employees[str(d, "employee_id")]; ok {
			e.ManagerID = str(d, "to")
			a.employees[e.ID] = e
		}
	case "task.reassigned":
		if t := a.tasks[str(d, "task_id")]; t != nil {
			t.UserID = str(d, "to")
		}
	case "approval.reassigned", "approval.delegated":
		if ap := a.approvals[str(d, "approval_id")]; ap != nil {
			ap.ApproverID = str(d, "to")
		}
	case "task.acknowledged":
		a.acked[str(d, "task_id")] = true
	case "task.done":
		if t := a.tasks[str(d, "task_id")]; t != nil {
			t.Open = false
			t.DoneBy = r.ActorID
			t.DoneAt = r.TS
		}
	case "obligation.started":
		ob, ok := asJSON[core.Obligation](d["obligation"])
		if ok {
			cp := ob
			a.obligations[cp.ID] = &cp
		}
	case "obligation.status":
		if ob := a.obligations[str(d, "obligation_id")]; ob != nil {
			ob.Status = core.ClockStatus(str(d, "status"))
		}
	case "obligation.closed":
		if ob := a.obligations[str(d, "obligation_id")]; ob != nil {
			ob.Status = core.ClockClosed
			if seq, ok := d["closed_by_receipt"].(float64); ok {
				ob.ClosedBy = int64(seq)
			}
			ob.ClosedAt = r.TS
		}
	case "timer.set", "timer.fired", "timer.cancelled":
		a.applyTimer(r)
	case "hris.event":
		a.hrisSeen[str(d, "key")] = true
		if t := str(d, "type"); strings.HasPrefix(t, "joiner.") || separationChange[t] {
			a.joinerQueue = append(a.joinerQueue, joinerEvent{
				Key: str(d, "key"), Type: str(d, "type"), AssociateID: str(d, "associate_id"),
				CaseID: str(d, "case_id"), Data: asMap(d["data"]),
			})
		}
	case "hris.event.applied":
		a.hrisApplied[str(d, "key")] = true
	case "hris.events.released":
		a.applyReleased(d)
	case "esign.webhook.received":
		a.esignSeen[str(d, "key")] = true
		if d["read_back"] == true {
			if t, err := time.Parse(time.RFC3339Nano, str(d, "at")); err == nil {
				a.esignRead[str(d, "envelope_id")] = t
			}
		}
	case "esign.sweep":
		if t, err := time.Parse(time.RFC3339Nano, str(d, "at")); err == nil {
			a.esignSwept = t
			read, _ := d["read"].([]any)
			for _, x := range read {
				if env, ok := x.(string); ok {
					a.esignRead[env] = t
				}
			}
			ss, _ := d["read"].([]string)
			for _, env := range ss {
				a.esignRead[env] = t
			}
		}
	case "esign.envelope.read":
		if t, err := time.Parse(time.RFC3339Nano, str(d, "at")); err == nil {
			a.esignRead[str(d, "envelope_id")] = t
		}
	case "killswitch.set":
		on, _ := d["on"].(bool)
		a.kill = KillSwitch{On: on, Scope: str(d, "scope"), By: r.ActorID, At: r.TS}
	case "reserved.added":
		a.reserved = append(a.reserved, ReservedDef{
			ID: str(d, "id"), Action: str(d, "action"), Title: str(d, "title"),
			ApproverRole: str(d, "approver_role"), Floor: false,
		})
	case "change.proposed", "change.activated":
		a.applyChange(r)
	case "package.activated":
		a.applyChange(r)
		if p := a.packages[str(d, "package")]; p != nil {
			p.Active = true
			p.Cert = str(d, "certificate")
			p.ActivatedBy = []string{str(d, "proposed_by"), str(d, "confirmed_by")}
		}
	case "package.checked":
		if p := a.packages[str(d, "package")]; p != nil {
			p.Cert = str(d, "certificate")
		}
	case "canary.run":
		id := str(d, "id")
		a.canary[id] = d
	case "milestone.run.started", "milestone.run.completed", "milestone.run.deferred", "milestone.day.closed",
		"milestone.skipped", "milestone.optout.set", "milestone.template.published", "milestone.noted":
		a.applyMilestone(r)
	case "model.call":
		a.modelCalls++
		if t, ok := d["tokens"].(float64); ok {
			a.modelTokens += int64(t)
		}
	}
}

// next returns a replay-stable sequence number for an id class.
func (a *App) next(kind string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.counters[kind]++
	return a.counters[kind]
}

// noteID re-seeds a counter from an id seen during replay, so a restart
// can never mint an id the chain already holds. Called from apply only
// (the caller holds the lock). The numeric tail of "XX-0042" is 42.
func (a *App) noteID(kind, id string) {
	i := strings.LastIndexByte(id, '-')
	if i < 0 {
		return
	}
	n, err := strconv.Atoi(id[i+1:])
	if err != nil {
		return
	}
	if kind == "employee" {
		// Employee records minted by onboarding are numbered 2000+n.
		if n < 2000 {
			return
		}
		n -= 2000
	}
	if n > a.counters[kind] {
		a.counters[kind] = n
	}
}

// ---------------------------------------------------------------- queries

func (a *App) User(id string) (core.User, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	u, ok := a.users[id]
	return u, ok
}

func (a *App) Users() []core.User {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]core.User, 0, len(a.users))
	for _, u := range a.users {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (a *App) Employee(id string) (core.Employee, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.employees[id]
	return e, ok
}

func (a *App) Case(id string) (*core.Case, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.cases[id]
	if !ok {
		return nil, false
	}
	return cloneCase(c), true
}

func (a *App) Cases() []*core.Case {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]*core.Case, 0, len(a.cases))
	for _, c := range a.cases {
		if strings.HasPrefix(c.ID, "CANARY") {
			continue
		}
		out = append(out, cloneCase(c))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OpenedAt.After(out[j].OpenedAt) })
	return out
}

func (a *App) CaseForEmployee(empID string) (*core.Case, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, c := range a.cases {
		if c.EmployeeID == empID && c.Status == core.CaseOpen {
			return cloneCase(c), true
		}
	}
	for _, c := range a.cases {
		if c.EmployeeID == empID {
			return cloneCase(c), true
		}
	}
	return nil, false
}

func (a *App) ApprovalsFor(userID string) []*core.Approval {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*core.Approval
	for _, ap := range a.approvals {
		if ap.ApproverID == userID {
			out = append(out, cloneApproval(ap))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

func (a *App) Approval(id string) (*core.Approval, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ap, ok := a.approvals[id]
	if !ok {
		return nil, false
	}
	return cloneApproval(ap), true
}

func (a *App) InDoubt(openOnly bool) []*core.InDoubtItem {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*core.InDoubtItem
	for _, it := range a.indoubt {
		if openOnly && !it.Open {
			continue
		}
		cp := *it
		cp.Evidence = slices.Clone(it.Evidence)
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

func (a *App) TasksFor(role, userID string) []*core.Task {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*core.Task
	for _, t := range a.tasks {
		if !t.Open {
			continue
		}
		if (t.UserID != "" && t.UserID == userID) || (t.UserID == "" && t.Role == role) {
			cp := *t
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

func (a *App) ObligationsFor(caseID string) []*core.Obligation {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*core.Obligation
	for _, ob := range a.obligations {
		if caseID == "" || ob.CaseID == caseID {
			cp := *ob
			cp.SkippedDays = slices.Clone(ob.SkippedDays)
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (a *App) Kill() KillSwitch {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.kill
}

func (a *App) Rules() *RulePack { return a.rules }

func (a *App) Receipts(limit int, caseID string) []core.Receipt {
	rs, err := core.ReadAll[core.Receipt](filepath.Join(a.cfg.DataDir, "receipts.jsonl"))
	if err != nil {
		return nil
	}
	var out []core.Receipt
	for i := len(rs) - 1; i >= 0; i-- {
		if caseID != "" && rs[i].CaseID != caseID {
			continue
		}
		out = append(out, rs[i])
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (a *App) Chain() *core.Chain   { return a.chain }
func (a *App) Ledger() *core.Ledger { return a.ledger }
func (a *App) Config() Config       { return a.cfg }
func (a *App) Router() *Router      { return a.router }

func (a *App) CanaryResults() map[string]map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]map[string]any{}
	for k, v := range a.canary {
		out[k] = cloneMap(v)
	}
	return out
}

func (a *App) ModelSpend() (calls int, tokens int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.modelCalls, a.modelTokens
}

func (a *App) SetTamperNext(on bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tamperNext = on
}

func (a *App) TamperNext() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tamperNext
}

// cloneCase is a deep copy of a case: the copy shares no map, slice or
// step with the live case, which the engine keeps changing under a.mu.
// Call it with a.mu held.
func cloneCase(c *core.Case) *core.Case {
	cp := *c
	cp.Facts = cloneMap(c.Facts)
	cp.Versions = maps.Clone(c.Versions)
	if c.Steps != nil {
		cp.Steps = make(map[string]*core.StepState, len(c.Steps))
		for k, st := range c.Steps {
			if st != nil {
				s := *st
				st = &s
			}
			cp.Steps[k] = st
		}
	}
	return &cp
}

// cloneApproval is a deep copy of an approval. Call it with a.mu held.
func cloneApproval(ap *core.Approval) *core.Approval {
	cp := *ap
	cp.Request = cloneMap(ap.Request)
	cp.Facts = slices.Clone(ap.Facts)
	return &cp
}

// cloneMap copies a JSON-shaped map, its nested maps and slices included.
func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneValue(v)
	}
	return out
}

func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneMap(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cloneValue(e)
		}
		return out
	case []string:
		return slices.Clone(x)
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, e := range x {
			out[i] = cloneMap(e)
		}
		return out
	case map[string]string:
		return maps.Clone(x)
	}
	return v
}

// ---------------------------------------------------------------- chat

func (a *App) AddChat(m ChatMsg) {
	m.TS = time.Now().UTC()
	a.chatMu.Lock()
	a.chatLog[m.CaseID] = append(a.chatLog[m.CaseID], m)
	a.chatMu.Unlock()
	_ = a.chat.Append(m)
}

func (a *App) ChatFor(caseID string) []ChatMsg {
	a.chatMu.Lock()
	defer a.chatMu.Unlock()
	out := make([]ChatMsg, len(a.chatLog[caseID]))
	copy(out, a.chatLog[caseID])
	return out
}
