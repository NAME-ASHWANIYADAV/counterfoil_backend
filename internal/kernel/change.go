package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"counterfoil/internal/core"
)

// Change control (spec §7): HR edits a rule set or a package without code.
// Each edit is a new version. It is checked before it can be proposed,
// carries a dry-run diff, and goes live only when a second person (HR
// Admin, never the maker) confirms the exact hash with their PIN. New
// cases take the new version; a case keeps the versions stamped when it
// opened. Rollback is a new version carrying an earlier one's content, by
// the same two-person rule. Everything is receipted, so a restart rebuilds
// every version, proposal and activation from the chain.

// Change is one proposed or activated edit. Kind is rules, package or
// greeting (a milestone greeting, target its event key).
type Change struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`   // rules | package
	Target     string    `json:"target"` // a rule set (RuleSets) or a package name
	Version    int       `json:"version"`
	Base       int       `json:"base"`             // the version in force when proposed; it must still be in force when confirmed
	Hash       string    `json:"hash"`             // what the checker confirms
	Doc        string    `json:"doc,omitempty"`    // the full new document
	Retire     bool      `json:"retire,omitempty"` // a new package's rollback: no earlier version, so it stops
	RollbackTo int       `json:"rollback_to,omitempty"`
	Maker      string    `json:"maker"`
	Checker    string    `json:"checker,omitempty"`
	Status     string    `json:"status"` // proposed | active | superseded
	Diff       []string  `json:"diff"`
	DryRun     []string  `json:"dry_run"`
	At         time.Time `json:"at"`
}

type docVersion struct {
	Version int
	Hash    string
	Doc     string
	parsed  any
}

// ruleSet is one rule file HR edits. perCase: a case keeps the version
// stamped when it opened.
type ruleSet struct {
	file    string
	perCase bool
	parse   func(a *App, b []byte) (any, error) // must not take a.mu: apply calls it
	check   func(a *App, v any) error           // more checks before a proposal, nil if none
	install func(a *App, v any)
	dryRun  func(a *App, old, new any) []string
}

var ruleSets = map[string]ruleSet{
	"milestones": {file: "milestones.json",
		parse: func(_ *App, b []byte) (any, error) { return parseMilestoneRules(b, "milestones") },
		check: func(a *App, v any) error {
			have := a.activeTemplateVersions()
			for _, e := range v.(*MilestoneRules).Events {
				if have[e.Key()] == 0 {
					return fmt.Errorf("milestones: event %s has no greeting; publish one first", e.Key())
				}
			}
			return nil
		},
		install: func(a *App, v any) { a.milestones.Store(v.(*MilestoneRules)) },
		dryRun:  msDryRun},
	"escalation": {file: "escalation.json", perCase: true,
		parse:   func(_ *App, b []byte) (any, error) { return parseEscalation(b, "escalation") },
		install: func(a *App, v any) { a.esc.Store(v.(*EscalationRules)) },
		dryRun:  escDryRun},
	"kits": {file: "joiners.json", perCase: true,
		parse:   func(_ *App, b []byte) (any, error) { return parseJoinerRules(b, "joiners") },
		install: func(a *App, v any) { a.joiners.Store(v.(*JoinerRules)) },
		dryRun:  kitsDryRun},
	"calendar": {file: "calendar.json",
		parse:   func(_ *App, b []byte) (any, error) { return parseCalendar(b, "calendar") },
		install: func(a *App, v any) { a.calendar.Store(v.(*Calendar)) },
		dryRun:  calDryRun},
	// Absences are today's facts: every open case reads the version in
	// force, and open decisions move too (G2).
	"approvers": {file: "approvers.json",
		parse:   parseApprovers,
		install: func(a *App, v any) { a.approvers.Store(v.(*ApproverRules)) },
		dryRun:  approversDryRun},
	"allowlist": {file: "allowlist.json",
		parse:   parseAllowlist,
		install: func(a *App, v any) { a.allowlist.Store(v.(*Allowlist)) },
		dryRun: func(_ *App, _, nv any) []string {
			n := nv.(*Allowlist)
			return []string{fmt.Sprintf("%d mailboxes, %d domains and %d chat channels on the demo recipient allowlist; every send to anyone else is refused", len(n.Mailboxes), len(n.Domains), len(n.Channels))}
		}},
}

// RuleSets names the rule sets HR edits, sorted.
func RuleSets() []string {
	out := make([]string, 0, len(ruleSets))
	for k := range ruleSets {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func verKey(kind, target string) string { return kind + ":" + target }

// loadVersions records version 1 of every rule set and package from disk.
// Called from loadStatics, before replay.
func (a *App) loadVersions() error {
	for name, rs := range ruleSets {
		b, err := os.ReadFile(a.rulesFile(rs.file))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		v, err := rs.parse(a, b)
		if err != nil {
			return fmt.Errorf("%s: %w", rs.file, err)
		}
		h, err := docHash(b)
		if err != nil {
			return fmt.Errorf("%s: %w", rs.file, err)
		}
		a.versions[verKey("rules", name)] = []docVersion{{Version: 1, Hash: h, Doc: string(b), parsed: v}}
		a.activeVer[verKey("rules", name)] = 1
		rs.install(a, v)
	}
	for _, vs := range a.msTemplates {
		for _, t := range vs {
			a.noteGreetingLocked(t, false)
		}
	}
	for name, p := range a.packages {
		b, _ := json.MarshalIndent(p.Manifest, "", "  ")
		m := p.Manifest
		a.versions[verKey("package", name)] = []docVersion{{Version: 1, Hash: core.MustHashCanon(&m), Doc: string(b), parsed: &m}}
	}
	return nil
}

// docHash is the canonical hash of a JSON document.
func docHash(b []byte) (string, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return "", err
	}
	return core.HashCanon(v)
}

// ActiveRuleVersion is the version of a rule set in force (0 if none).
func (a *App) ActiveRuleVersion(name string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeVer[verKey("rules", name)]
}

// RuleDoc is the text of the rule set's version in force.
func (a *App) RuleDoc(name string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if v, ok := a.versionLocked(verKey("rules", name), a.activeVer[verKey("rules", name)]); ok {
		return v.Doc
	}
	return ""
}

// Versions lists every version of a rule set or package, oldest first.
func (a *App) Versions(kind, target string) []int {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []int
	for _, v := range a.versions[verKey(kind, target)] {
		out = append(out, v.Version)
	}
	return out
}

func (a *App) versionLocked(key string, n int) (docVersion, bool) {
	for _, v := range a.versions[key] {
		if v.Version == n {
			return v, true
		}
	}
	return docVersion{}, false
}

// Changes lists every change, newest first.
func (a *App) Changes() []*Change {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]*Change, 0, len(a.changes))
	for _, c := range a.changes {
		cp := *c
		cp.Diff, cp.DryRun = slices.Clone(c.Diff), slices.Clone(c.DryRun)
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out
}

// Change returns one change.
func (a *App) Change(id string) (*Change, bool) {
	for _, c := range a.Changes() {
		if c.ID == id {
			return c, true
		}
	}
	return nil, false
}

func (a *App) refuseChange(by, what, why string) error {
	_ = a.emit(core.Receipt{Action: "change.refused", ActorType: "human", ActorID: by,
		Data: map[string]any{"change": what, "reason": why}})
	return fmt.Errorf("REFUSED: %s", why)
}

// ProposeChange checks an edit and, if it passes, receipts it as a
// proposal with its dry-run diff. Only HR Ops or HR Admin propose.
func (a *App) ProposeChange(maker, kind, target string, doc []byte) (*Change, error) {
	what := verKey(kind, target)
	if u, ok := a.User(maker); !ok || (u.Role != "hrops" && u.Role != "hradmin") {
		return nil, a.refuseChange(maker, what, "only HR Ops or HR Admin propose a change")
	}
	ch, err := a.buildChange(kind, target, doc)
	if err != nil {
		return nil, a.refuseChange(maker, what, err.Error())
	}
	ch.Maker = maker
	return ch, a.emitProposal(ch)
}

// ProposeRollback proposes activating the version in force before the
// current one, as a new version. A package with no earlier version is
// retired instead: no new case opens, running cases finish on their own.
func (a *App) ProposeRollback(maker, kind, target string) (*Change, error) {
	what := verKey(kind, target)
	if u, ok := a.User(maker); !ok || (u.Role != "hrops" && u.Role != "hradmin") {
		return nil, a.refuseChange(maker, what, "only HR Ops or HR Admin propose a change")
	}
	a.mu.Lock()
	cur := a.activeVer[what]
	prev := a.prevActive[what]
	var prevDoc docVersion
	if len(prev) > 0 {
		prevDoc, _ = a.versionLocked(what, prev[len(prev)-1])
	}
	a.mu.Unlock()
	if cur == 0 {
		return nil, a.refuseChange(maker, what, "nothing is in force to roll back")
	}
	if prevDoc.Version == 0 {
		if kind != "package" {
			return nil, a.refuseChange(maker, what, "no earlier version to roll back to")
		}
		ch := &Change{Kind: kind, Target: target, Retire: true, RollbackTo: 0, Base: cur,
			Hash: core.MustHashCanon(map[string]any{"retire": what, "from_version": cur}),
			Diff: []string{fmt.Sprintf("retire %s version %d: no new case opens; running cases keep their version", target, cur)}}
		ch.Maker = maker
		return ch, a.emitProposal(ch)
	}
	ch, err := a.buildChange(kind, target, []byte(prevDoc.Doc))
	if err != nil {
		return nil, a.refuseChange(maker, what, err.Error())
	}
	ch.RollbackTo, ch.Maker = prevDoc.Version, maker
	return ch, a.emitProposal(ch)
}

func (a *App) emitProposal(ch *Change) error {
	ch.ID = fmt.Sprintf("CHG-%04d", a.next("change"))
	ch.Status = "proposed"
	ch.At = a.now().UTC()
	return a.emit(core.Receipt{Action: "change.proposed", ActorType: "human", ActorID: ch.Maker,
		Data: map[string]any{"change": ch}})
}

// buildChange checks the document and computes its version, hash, diff and
// dry run. It changes nothing.
func (a *App) buildChange(kind, target string, doc []byte) (*Change, error) {
	key := verKey(kind, target)
	a.mu.Lock()
	cur, _ := a.versionLocked(key, a.activeVer[key])
	base := a.activeVer[key]
	next := len(a.versions[key]) + 1
	for _, v := range a.versions[key] {
		if v.Version >= next {
			next = v.Version + 1
		}
	}
	for _, c := range a.changes {
		if verKey(c.Kind, c.Target) == key && c.Version >= next {
			next = c.Version + 1
		}
	}
	a.mu.Unlock()
	ch := &Change{Kind: kind, Target: target, Version: next, Base: base, Doc: string(doc)}
	switch kind {
	case "rules":
		rs, ok := ruleSets[target]
		if !ok {
			return nil, fmt.Errorf("unknown rule set %q", target)
		}
		v, err := rs.parse(a, doc)
		if err != nil {
			return nil, err
		}
		if rs.check != nil {
			if err := rs.check(a, v); err != nil {
				return nil, err
			}
		}
		if ch.Hash, err = docHash(doc); err != nil {
			return nil, err
		}
		ch.Diff = jsonDiff(cur.Doc, string(doc))
		if cur.parsed != nil {
			ch.DryRun = rs.dryRun(a, cur.parsed, v)
		}
	case "package":
		var m Manifest
		if err := json.Unmarshal(doc, &m); err != nil {
			return nil, fmt.Errorf("package: %w", err)
		}
		if m.Name != target {
			return nil, fmt.Errorf("package name %q does not match %q", m.Name, target)
		}
		res := CheckManifestWith(&m, func(action string) (ReservedDef, bool) { return a.Reserved(action) },
			registryResolver(a.adapters))
		if res.Errors > 0 {
			var msgs []string
			for _, f := range res.Findings {
				if f.Severity == "error" {
					msgs = append(msgs, f.Rule+" "+f.Where+": "+f.Message)
				}
			}
			return nil, fmt.Errorf("cfoil check: %d errors: %s", res.Errors, strings.Join(msgs, "; "))
		}
		if err := a.checkSchedule(m.Schedule); err != nil {
			return nil, err
		}
		ch.Hash = res.Cert
		var old *Manifest
		if cur.parsed != nil {
			old = cur.parsed.(*Manifest)
		}
		ch.Diff = manifestDiff(old, &m)
		ch.DryRun = a.packageDryRun(&m)
	case "greeting":
		if base == 0 {
			return nil, fmt.Errorf("unknown greeting %q", target)
		}
		var g struct {
			Subject string `json:"subject"`
			Line    string `json:"line"`
		}
		if err := json.Unmarshal(doc, &g); err != nil {
			return nil, fmt.Errorf("greeting: %w", err)
		}
		if err := checkTemplate(target, g.Subject, g.Line); err != nil {
			return nil, err
		}
		b, _ := json.Marshal(g)
		ch.Doc = string(b)
		ch.Hash, _ = docHash(b)
		ch.Diff = jsonDiff(cur.Doc, ch.Doc)
		ch.DryRun = []string{fmt.Sprintf("the next milestone run uses %s version %d; a run already started keeps the version it started with", target, ch.Version)}
	default:
		return nil, fmt.Errorf("unknown change kind %q", kind)
	}
	if cur.Hash == ch.Hash {
		a.mu.Lock()
		active := a.activeVer[key] > 0
		a.mu.Unlock()
		if active {
			return nil, fmt.Errorf("this is the version already in force")
		}
	}
	return ch, nil
}

// ConfirmChange activates a proposal: the checker is HR Admin, not the
// maker, re-enters their PIN, and confirms the exact hash proposed.
func (a *App) ConfirmChange(id, checker, pin, hash string) error {
	// One confirmation at a time, so two cannot both pass the base check.
	a.changeMu.Lock()
	defer a.changeMu.Unlock()
	ch, ok := a.Change(id)
	if !ok {
		return fmt.Errorf("unknown change %s", id)
	}
	what := id + " " + verKey(ch.Kind, ch.Target)
	u, ok := a.User(checker)
	switch {
	case ch.Status != "proposed":
		return a.refuseChange(checker, what, "this change is "+ch.Status+", not proposed")
	case !ok || u.Role != "hradmin":
		return a.refuseChange(checker, what, "only HR Admin confirms a change")
	case checker == ch.Maker:
		return a.refuseChange(checker, what, "the maker cannot also be the checker (G1)")
	case u.PIN != pin:
		return a.refuseChange(checker, what, "PIN does not match")
	case hash != ch.Hash:
		return a.refuseChange(checker, what, "the hash confirmed is not the hash proposed")
	}
	a.mu.Lock()
	now := a.activeVer[verKey(ch.Kind, ch.Target)]
	a.mu.Unlock()
	if now != ch.Base {
		return a.refuseChange(checker, what, fmt.Sprintf("proposed on version %d, but version %d is now in force: propose it again", ch.Base, now))
	}
	return a.emit(core.Receipt{Action: "change.activated", ActorType: "human", ActorID: checker,
		Data: map[string]any{"change_id": id, "kind": ch.Kind, "target": ch.Target, "version": ch.Version,
			"hash": ch.Hash, "maker": ch.Maker, "checker": checker, "retire": ch.Retire}})
}

// applyChange folds change receipts into state. Called with a.mu held.
func (a *App) applyChange(r core.Receipt) {
	d := r.Data
	switch r.Action {
	case "change.proposed":
		ch, ok := asJSON[Change](d["change"])
		if !ok {
			return
		}
		a.changes[ch.ID] = &ch
		a.noteID("change", ch.ID)
	case "change.activated":
		ch := a.changes[str(d, "change_id")]
		if ch == nil || ch.Status != "proposed" {
			return
		}
		key := verKey(ch.Kind, ch.Target)
		if a.activeVer[key] != ch.Base {
			return // based on a version no longer in force (ConfirmChange refuses this)
		}
		for _, c := range a.changes {
			if c != ch && verKey(c.Kind, c.Target) == key && (c.Status == "active" || c.Status == "proposed") {
				c.Status = "superseded"
			}
		}
		ch.Status, ch.Checker = "active", str(d, "checker")
		// prevActive is the stack of versions to roll back to. A
		// rollback consumes the version it restores; any other change
		// pushes the one it replaces.
		switch p := a.prevActive[key]; {
		case ch.RollbackTo > 0 && len(p) > 0:
			a.prevActive[key] = p[:len(p)-1]
		case !ch.Retire && a.activeVer[key] > 0:
			a.prevActive[key] = append(p, a.activeVer[key])
		}
		if ch.Kind == "greeting" {
			var g struct{ Subject, Line string }
			if json.Unmarshal([]byte(ch.Doc), &g) == nil {
				a.noteGreetingLocked(MilestoneTemplate{Key: ch.Target, Version: ch.Version, Subject: g.Subject, Line: g.Line}, true)
			}
			return
		}
		if ch.Retire {
			a.activeVer[key] = 0
			if p := a.packages[ch.Target]; p != nil {
				p.Active = false
			}
			return
		}
		var parsed any
		switch ch.Kind {
		case "rules":
			v, err := ruleSets[ch.Target].parse(a, []byte(ch.Doc))
			if err != nil {
				return
			}
			parsed = v
			ruleSets[ch.Target].install(a, v)
		case "package":
			var m Manifest
			if json.Unmarshal([]byte(ch.Doc), &m) != nil {
				return
			}
			parsed = &m
			a.packages[ch.Target] = &Package{Manifest: m, Cert: ch.Hash, Active: true,
				ActivatedBy: []string{ch.Maker, ch.Checker}}
		}
		a.versions[key] = append(a.versions[key], docVersion{Version: ch.Version, Hash: ch.Hash, Doc: ch.Doc, parsed: parsed})
		a.activeVer[key] = ch.Version
	case "package.activated":
		// The built-in activation path (bootstrap, the admin page): the
		// package's version 1 is in force.
		key := verKey("package", str(d, "package"))
		if a.activeVer[key] == 0 {
			a.activeVer[key] = 1
		}
	}
}

// stampVersions records, on a case being opened, the versions it keeps.
// Called with a.mu held.
func (a *App) stampVersions(c *core.Case) {
	c.Versions = map[string]int{}
	for name, rs := range ruleSets {
		if rs.perCase {
			if v := a.activeVer[verKey("rules", name)]; v > 0 {
				c.Versions[name] = v
			}
		}
	}
	if p := a.packages[c.Package]; p != nil && p.Active {
		if v := a.activeVer[verKey("package", c.Package)]; v > 0 {
			c.Versions["package"] = v
		}
	}
}

// ruleFor is the parsed rule set a case keeps, else the one in force.
func (a *App) ruleFor(name, caseID string) any {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := verKey("rules", name)
	n := a.activeVer[key]
	if c := a.cases[caseID]; c != nil && c.Versions[name] > 0 {
		n = c.Versions[name]
	}
	if v, ok := a.versionLocked(key, n); ok {
		return v.parsed
	}
	return nil
}

// escFor is the ladder a case keeps.
func (a *App) escFor(caseID string) *EscalationRules {
	if v, ok := a.ruleFor("escalation", caseID).(*EscalationRules); ok {
		return v
	}
	return a.ladder()
}

// joinersFor is the kit rules a case keeps.
func (a *App) joinersFor(caseID string) *JoinerRules {
	if v, ok := a.ruleFor("kits", caseID).(*JoinerRules); ok {
		return v
	}
	return a.joinerRules()
}

// approversFor is the approver mapping a case keeps.
func (a *App) approversFor(caseID string) *ApproverRules {
	if v, ok := a.ruleFor("approvers", caseID).(*ApproverRules); ok {
		return v
	}
	return a.approvers.Load()
}

// caseManifest is the package version a case keeps, else the one in
// force. kept is true when the case holds a stamped version.
func (a *App) caseManifest(c *core.Case) (m Manifest, kept, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n := c.Versions["package"]; n > 0 {
		if v, found := a.versionLocked(verKey("package", c.Package), n); found {
			return *v.parsed.(*Manifest), true, true
		}
	}
	p := a.packages[c.Package]
	if p == nil {
		return Manifest{}, false, false
	}
	return p.Manifest, false, true
}

// ---------------------------------------------------------------- diff

// jsonDiff lists what changed between two JSON documents, by path.
func jsonDiff(oldDoc, newDoc string) []string {
	flat := func(doc string) map[string]string {
		out := map[string]string{}
		var v any
		if json.Unmarshal([]byte(doc), &v) != nil {
			return out
		}
		var walk func(p string, v any)
		walk = func(p string, v any) {
			switch x := v.(type) {
			case map[string]any:
				for k, vv := range x {
					walk(strings.TrimPrefix(p+"."+k, "."), vv)
				}
			case []any:
				for i, vv := range x {
					walk(fmt.Sprintf("%s[%d]", p, i), vv)
				}
			default:
				b, _ := json.Marshal(x)
				out[p] = string(b)
			}
		}
		walk("", v)
		return out
	}
	o, n := flat(oldDoc), flat(newDoc)
	var lines []string
	for k, nv := range n {
		ov, had := o[k]
		switch {
		case !had:
			lines = append(lines, fmt.Sprintf("+ %s: %s", k, nv))
		case ov != nv:
			lines = append(lines, fmt.Sprintf("%s: %s → %s", k, ov, nv))
		}
	}
	for k, ov := range o {
		if _, has := n[k]; !has {
			lines = append(lines, fmt.Sprintf("- %s: %s", k, ov))
		}
	}
	sort.Strings(lines)
	if len(lines) == 0 {
		lines = []string{"no change in content"}
	}
	return lines
}

// manifestDiff lists steps added, removed and changed.
func manifestDiff(old, m *Manifest) []string {
	byID := func(mm *Manifest) map[string]StepDef {
		out := map[string]StepDef{}
		if mm != nil {
			for _, s := range mm.Steps {
				out[s.ID] = s
			}
		}
		return out
	}
	o, n := byID(old), byID(m)
	var lines []string
	if old == nil {
		lines = append(lines, fmt.Sprintf("new package %s %s (%s)", m.Name, m.Version, m.ServiceLine))
	} else if old.Version != m.Version {
		lines = append(lines, fmt.Sprintf("version %s → %s", old.Version, m.Version))
	}
	for _, s := range m.Steps {
		if was, had := o[s.ID]; !had {
			lines = append(lines, fmt.Sprintf("+ step %s: %s (%s)", s.ID, s.Title, s.Kind))
		} else if core.MustHashCanon(was) != core.MustHashCanon(s) {
			lines = append(lines, fmt.Sprintf("~ step %s: %s", s.ID, s.Title))
		}
	}
	if old != nil {
		for _, s := range old.Steps {
			if _, has := n[s.ID]; !has {
				lines = append(lines, fmt.Sprintf("- step %s: %s", s.ID, s.Title))
			}
		}
	}
	if (old == nil || old.Schedule == nil) && m.Schedule != nil {
		lines = append(lines, fmt.Sprintf("+ schedule: %d days before %s + %s", m.Schedule.DaysBefore, m.Schedule.DateFrom, m.Schedule.AddMonthsRule))
	}
	return lines
}

// ---------------------------------------------------------------- dry runs

func escDryRun(a *App, ov, nv any) []string {
	o, n := ov.(*EscalationRules), nv.(*EscalationRules)
	t := a.today()
	at := func(e *EscalationRules) string {
		c := a.cal()
		return fmt.Sprintf("reminded on %s, to the head on %s, on the HR Ops board on %s",
			fdate(c.AddWorkingDays(t, e.ReminderAfter)), fdate(c.AddWorkingDays(t, e.HeadAfter)), fdate(c.AddWorkingDays(t, e.BoardAfter)))
	}
	return []string{
		"a task assigned today (" + fdate(t) + ") in a new case is " + at(n),
		"now: " + at(o),
		"running cases keep the ladder stamped when they opened",
	}
}

func calDryRun(a *App, ov, nv any) []string {
	o, n := ov.(*Calendar), nv.(*Calendar)
	var out []string
	for d, name := range n.Holidays {
		if _, had := o.Holidays[d]; !had {
			out = append(out, fmt.Sprintf("%s becomes a holiday (%s)", d, name))
		}
	}
	for d, name := range o.Holidays {
		if _, has := n.Holidays[d]; !has {
			out = append(out, fmt.Sprintf("%s becomes a working day (was %s)", d, name))
		}
	}
	sort.Strings(out)
	tm := a.today().Add(day)
	ow, _ := o.IsWorkingDay(tm)
	nw, _ := n.IsWorkingDay(tm)
	out = append(out, fmt.Sprintf("tomorrow (%s): working day %v (now %v); dates already fixed (clocks, timers) keep theirs", fdate(tm), nw, ow))
	return out
}

func kitsDryRun(a *App, ov, nv any) []string {
	o, n := ov.(*JoinerRules), nv.(*JoinerRules)
	var out []string
	for _, c := range a.Cases() {
		if c.Package != "onboarding" || c.Status != core.CaseOpen {
			continue
		}
		ok_, _ := o.MatchKit(factStr(c, "band"), factStr(c, "l1_unit"), factStr(c, "contract_type"))
		nk, _ := n.MatchKit(factStr(c, "band"), factStr(c, "l1_unit"), factStr(c, "contract_type"))
		if ok_.ID != nk.ID {
			out = append(out, fmt.Sprintf("%s: kit %s → %s for a new case like it (this running case keeps %s)", c.ID, orNone(ok_.ID), orNone(nk.ID), orNone(ok_.ID)))
		}
	}
	out = append(out, fmt.Sprintf("%d kit rules (now %d); new joiner cases take them", len(n.Kits), len(o.Kits)))
	return out
}

func orNone(s string) string {
	if s == "" {
		return "none (HR Ops chooses)"
	}
	return s
}

func msDryRun(a *App, ov, nv any) []string {
	o, n := ov.(*MilestoneRules), nv.(*MilestoneRules)
	if a.roster == nil {
		return []string{fmt.Sprintf("%d event rules (now %d); no HRIS roster is loaded to count tomorrow's greetings", len(n.Events), len(o.Events))}
	}
	roster, err := a.fetchRoster()
	if err != nil {
		return []string{"the HRIS roster could not be read: " + err.Error()}
	}
	ix := newMSIndex(roster)
	tm := a.today().Add(day)
	return []string{fmt.Sprintf("tomorrow (%s): %d milestones under the new rules (now %d)", fdate(tm), len(n.eventsOn(ix, tm)), len(o.eventsOn(ix, tm)))}
}

// ---------------------------------------------------------------- approvers and the allowlist

// ApproverRules is rules/approvers.json: who stands in for an approver who
// is away (G2). A delegate decides only if they hold the decision's
// reserved role; otherwise the decision escalates to the approver's head.
type ApproverRules struct {
	Format string         `json:"format"`
	Note   string         `json:"note,omitempty"`
	Away   []ApproverAway `json:"away"`
}

// ApproverAway is one absence, dates inclusive.
type ApproverAway struct {
	User     string `json:"user"`
	From     string `json:"from"`
	To       string `json:"to"`
	Delegate string `json:"delegate,omitempty"`
}

func parseApprovers(a *App, b []byte) (any, error) {
	var r ApproverRules
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("approvers: %w", err)
	}
	if r.Format != "counterfoil.approvers/v1" {
		return nil, fmt.Errorf("approvers: format must be counterfoil.approvers/v1")
	}
	for _, w := range r.Away {
		f, err1 := parseDate(w.From)
		t, err2 := parseDate(w.To)
		if err1 != nil || err2 != nil || t.Before(f) {
			return nil, fmt.Errorf("approvers: %s away from %q to %q: want two dates, from <= to", w.User, w.From, w.To)
		}
		if _, ok := a.users[w.User]; !ok {
			return nil, fmt.Errorf("approvers: unknown user %q", w.User)
		}
		if w.Delegate != "" {
			if _, ok := a.users[w.Delegate]; !ok || w.Delegate == w.User {
				return nil, fmt.Errorf("approvers: %s's delegate %q is not another known user", w.User, w.Delegate)
			}
		}
	}
	return &r, nil
}

// awayOn returns the absence covering user on day, if any.
func (r *ApproverRules) awayOn(user string, d time.Time) (ApproverAway, bool) {
	if r == nil {
		return ApproverAway{}, false
	}
	ds := fdate(d)
	for _, w := range r.Away {
		if w.User == user && w.From <= ds && ds <= w.To {
			return w, true
		}
	}
	return ApproverAway{}, false
}

func approversDryRun(a *App, _, nv any) []string {
	n := nv.(*ApproverRules)
	var out []string
	for _, w := range n.Away {
		to := "escalates to their head"
		if w.Delegate != "" {
			to = "delegate " + a.userName(w.Delegate)
		}
		out = append(out, fmt.Sprintf("%s away %s to %s: a new decision goes to %s", a.userName(w.User), w.From, w.To, to))
	}
	if len(out) == 0 {
		out = []string{"no approver away"}
	}
	return append(out, "open decisions held by an away approver move to the delegate too, under the same checks")
}

// Allowlist is rules/allowlist.json: the demo's recipient allowlist (O2).
type Allowlist struct {
	Format    string   `json:"format"`
	Note      string   `json:"note,omitempty"`
	Mailboxes []string `json:"mailboxes"`
	Domains   []string `json:"domains"`
	Channels  []string `json:"channels"` // chat channels a post may go to
}

// messageRecipient names, per sending action, the argument that says who
// receives it. Every other action sends no message.
var messageRecipient = map[string]string{
	"mail.send":              "email",
	"esign.envelope.create":  "signer_email",
	"esign.envelope.correct": "signer_email",
	"chat.post":              "channel",
}

// recipientRefusal checks a send's recipient against the allowlist in
// force (O2). It returns why the send is refused ("" when it may go) and
// the recipient's hash: a refusal is receipted with the hash, never the
// address. No allowlist in force refuses every send.
func recipientRefusal(al *Allowlist, action string, args map[string]any) (string, string) {
	field, ok := messageRecipient[action]
	if !ok {
		return "", ""
	}
	to, _ := args[field].(string)
	to = strings.TrimSpace(to)
	h := core.Hash([]byte(to))
	switch {
	case to == "":
		return action + " has no recipient: nothing is sent", h
	case al == nil:
		return "no recipient allowlist is in force: nothing is sent (rules/allowlist.json)", h
	}
	if field == "channel" {
		for _, c := range al.Channels {
			if c == to {
				return "", h
			}
		}
		return fmt.Sprintf("the chat channel (sha256 %s) is not on the recipient allowlist in force: nothing is sent", core.Short(h)), h
	}
	// One plain address only: a list, a display name or a stray
	// character could send the mail somewhere its last domain hides.
	addr, err := strictEmail(to)
	if err != nil {
		return fmt.Sprintf("the recipient (sha256 %s) is not one plain email address: nothing is sent", core.Short(h)), h
	}
	for _, m := range al.Mailboxes {
		if strings.ToLower(strings.TrimSpace(m)) == addr {
			return "", h
		}
	}
	if at := strings.LastIndexByte(addr, '@'); at > 0 {
		dom := addr[at+1:]
		for _, d := range al.Domains {
			if strings.ToLower(strings.TrimSpace(d)) == dom {
				return "", h
			}
		}
	}
	return fmt.Sprintf("the recipient (sha256 %s) is not on the recipient allowlist in force: nothing is sent", core.Short(h)), h
}

func parseAllowlist(_ *App, b []byte) (any, error) {
	var l Allowlist
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("allowlist: %w", err)
	}
	if l.Format != "counterfoil.allowlist/v1" {
		return nil, fmt.Errorf("allowlist: format must be counterfoil.allowlist/v1")
	}
	for _, m := range l.Mailboxes {
		if _, err := strictEmail(m); err != nil {
			return nil, fmt.Errorf("allowlist: %q is not a mailbox", m)
		}
	}
	for _, d := range l.Domains {
		if d == "" || strings.ContainsAny(d, "@ ") {
			return nil, fmt.Errorf("allowlist: %q is not a domain", d)
		}
	}
	for _, c := range l.Channels {
		if strings.TrimSpace(c) == "" {
			return nil, fmt.Errorf("allowlist: an empty chat channel")
		}
	}
	return &l, nil
}

// Allowlist is the demo recipient allowlist in force (nil if none).
func (a *App) Allowlist() *Allowlist { return a.allowlist.Load() }

// PackageDoc is the text of a package's version in force (version 1 when
// none has been activated yet).
func (a *App) PackageDoc(name string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := verKey("package", name)
	n := a.activeVer[key]
	if n == 0 {
		n = 1
	}
	if v, ok := a.versionLocked(key, n); ok {
		return v.Doc
	}
	return ""
}

// ActivePackageVersion is the package version in force (0 if none).
func (a *App) ActivePackageVersion(name string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeVer[verKey("package", name)]
}

// noteGreetingLocked records a greeting version as a change-control
// version (and, when add is set, as the greeting in force). Called with
// a.mu held, or before replay.
func (a *App) noteGreetingLocked(t MilestoneTemplate, add bool) {
	if add {
		a.msTemplates[t.Key] = append(a.msTemplates[t.Key], t)
	}
	key := verKey("greeting", t.Key)
	b, _ := json.Marshal(struct {
		Subject string `json:"subject"`
		Line    string `json:"line"`
	}{t.Subject, t.Line})
	h, _ := docHash(b)
	a.versions[key] = append(a.versions[key], docVersion{Version: t.Version, Hash: h, Doc: string(b), parsed: t})
	if t.Version > a.activeVer[key] {
		a.activeVer[key] = t.Version
	}
}
