package webapp

import (
	"encoding/json"
	"net/http"

	"counterfoil/internal/kernel"
)

// Journey C for HR: the day's milestone report (sent, skipped and why,
// reported data problems) and a manual run. Deny by default: HR Ops, HR
// Admin and the Auditor see the report; only HR Ops and HR Admin run.

func wantsJSON(r *http.Request) bool {
	return r.URL.Query().Get("format") == "json" || r.Header.Get("Accept") == "application/json"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

type milestonesVM struct {
	Today string
	Rep   kernel.MilestoneDay
}

func (s *Server) milestonesPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireUser(w, r, "hrops", "hradmin", "auditor"); !ok {
		return
	}
	today := s.app.Today()
	d := r.URL.Query().Get("date")
	if d == "" {
		d = today
	}
	rep := s.app.MilestoneReport(d)
	if wantsJSON(r) {
		s.writeJSON(w, r, http.StatusOK, rep)
		return
	}
	s.render(w, r, "milestones", "milestones", "Milestones", milestonesVM{Today: today, Rep: rep})
}

func (s *Server) milestonesRun(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r, "hrops", "hradmin")
	if !ok {
		return
	}
	// The run paces its mails (C9), so it goes on in the background; the
	// page's report fills in as it does.
	err := s.app.StartMilestoneRun(u.ID)
	if wantsJSON(r) {
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"started": s.app.Today()})
		return
	}
	if err != nil {
		s.setFlash(r, err.Error())
	} else {
		s.setFlash(r, "milestone run for "+s.app.Today()+" started; reload this page for what was sent, skipped and why")
	}
	http.Redirect(w, r, "/milestones", http.StatusSeeOther)
}
