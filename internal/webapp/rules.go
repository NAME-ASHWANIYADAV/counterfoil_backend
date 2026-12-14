package webapp

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"counterfoil/internal/kernel"
)

// The HR rule editor (spec §7): milestone events, greetings, escalation
// timings, kit rules, holidays, approvers, the demo recipient allowlist and
// packages. An edit is a new version: checked, dry-run with a diff,
// proposed by HR Ops or HR Admin and confirmed by HR Admin (never the
// maker) with their PIN; rollback is a new version by the same rule. HR
// Ops, HR Admin and the Auditor (read-only) open it.

type ruleSetVM struct {
	Kind, Target, Doc string
	Version           int
	Versions          []int
}

type rulesVM struct {
	Sets      []ruleSetVM
	Packages  []ruleSetVM
	Changes   []*kernel.Change
	Templates []kernel.MilestoneTemplate
}

var (
	editorView = []string{"hrops", "hradmin", "auditor"}
	editorEdit = []string{"hrops", "hradmin"}
)

func (s *Server) rulesPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireUser(w, r, editorView...); !ok {
		return
	}
	v := rulesVM{Changes: s.app.Changes(), Templates: s.app.MilestoneTemplates()}
	for _, k := range kernel.RuleSets() {
		v.Sets = append(v.Sets, ruleSetVM{Kind: "rules", Target: k, Doc: s.app.RuleDoc(k),
			Version: s.app.ActiveRuleVersion(k), Versions: s.app.Versions("rules", k)})
	}
	for _, p := range s.app.Packages() {
		n := p.Manifest.Name
		v.Packages = append(v.Packages, ruleSetVM{Kind: "package", Target: n, Doc: s.app.PackageDoc(n),
			Version: s.app.ActivePackageVersion(n), Versions: s.app.Versions("package", n)})
	}
	if wantsJSON(r) {
		s.writeJSON(w, r, http.StatusOK, v)
		return
	}
	s.render(w, r, "rules", "rules", "Rule editor", v)
}

func (s *Server) rulesPropose(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r, editorEdit...)
	if !ok {
		return
	}
	kind, target, doc := r.FormValue("kind"), r.FormValue("target"), r.FormValue("doc")
	if kind == "package" && target == "" {
		var m struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal([]byte(doc), &m)
		target = m.Name
	}
	if ch, err := s.app.ProposeChange(u.ID, kind, target, []byte(doc)); err != nil {
		s.setFlash(r, err.Error())
	} else {
		s.setFlash(r, ch.ID+" proposed: "+kind+" "+target+" version "+itoa(ch.Version)+". A second person (HR Admin) confirms its hash.")
	}
	http.Redirect(w, r, "/rules", http.StatusSeeOther)
}

func (s *Server) rulesConfirm(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r, editorEdit...)
	if !ok {
		return
	}
	id := r.FormValue("id")
	if err := s.app.ConfirmChange(id, u.ID, r.FormValue("pin"), r.FormValue("hash")); err != nil {
		s.setFlash(r, err.Error())
	} else {
		s.setFlash(r, id+" activated. New cases take it; running cases keep the version they opened with.")
	}
	http.Redirect(w, r, "/rules", http.StatusSeeOther)
}

func (s *Server) rulesRollback(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r, editorEdit...)
	if !ok {
		return
	}
	if ch, err := s.app.ProposeRollback(u.ID, r.FormValue("kind"), r.FormValue("target")); err != nil {
		s.setFlash(r, err.Error())
	} else {
		s.setFlash(r, ch.ID+" proposed as a rollback. A second person (HR Admin) confirms its hash.")
	}
	http.Redirect(w, r, "/rules", http.StatusSeeOther)
}

func (s *Server) rulesTemplate(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r, editorEdit...)
	if !ok {
		return
	}
	key := r.FormValue("key")
	doc, _ := json.Marshal(map[string]string{"subject": r.FormValue("subject"), "line": r.FormValue("line")})
	// A greeting edit is a change like any other: in force only once HR
	// Admin (not the maker) confirms its hash.
	if ch, err := s.app.ProposeChange(u.ID, "greeting", key, doc); err != nil {
		s.setFlash(r, err.Error())
	} else {
		s.setFlash(r, ch.ID+" proposed: greeting "+key+" version "+itoa(ch.Version)+". A second person (HR Admin) confirms its hash.")
	}
	http.Redirect(w, r, "/rules", http.StatusSeeOther)
}

func (s *Server) rulesOptOut(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r, editorEdit...)
	if !ok {
		return
	}
	id, ev := strings.TrimSpace(r.FormValue("associate_id")), r.FormValue("event_type")
	if err := s.app.SetMilestoneOptOut(u.ID, id, ev, r.FormValue("opt_out") == "1"); err != nil {
		s.setFlash(r, err.Error())
	} else {
		s.setFlash(r, "milestone preference for "+id+" ("+ev+") recorded")
	}
	http.Redirect(w, r, "/rules", http.StatusSeeOther)
}

func itoa(n int) string { return strconv.Itoa(n) }
