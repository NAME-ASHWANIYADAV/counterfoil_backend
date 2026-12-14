// Journey B pages: HR Ops drafts and edits an offer; HR Ops and HR Admin
// read the rendered document. HR Admin approves it on the ordinary
// approval page (RSV-2).
package webapp

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"counterfoil/internal/core"
	"counterfoil/internal/kernel"
)

// Roles named in spec §6 for offers: HR Ops is the maker; HR Admin, the
// checker, reads the document it approves. Everyone else is refused.
var (
	offerMakerRoles  = []string{"hrops"}
	offerReaderRoles = []string{"hrops", "hradmin"}
)

type offerFormVM struct {
	Managers []core.Employee
	Active   bool
	CaseID   string // set when editing
	D        kernel.OfferDraft
}

func (s *Server) offerVM(caseID string) offerFormVM {
	v := offerFormVM{Managers: s.app.Employees(), CaseID: caseID}
	if p, ok := s.app.PackageByName("offers"); ok {
		v.Active = p.Active
	}
	return v
}

func draftFrom(r *http.Request) kernel.OfferDraft {
	gross, _ := strconv.ParseFloat(strings.TrimSpace(r.FormValue("monthly_gross")), 64)
	return kernel.OfferDraft{
		AssociateID: r.FormValue("associate_id"), Name: r.FormValue("name"), PersonalEmail: r.FormValue("email"),
		Title: r.FormValue("title"), Location: r.FormValue("location"), ManagerID: r.FormValue("manager_id"),
		JoiningDate: r.FormValue("joining_date"), MonthlyGross: gross, TemplateVersion: r.FormValue("template_version"),
	}
}

func (s *Server) offerNewPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireUser(w, r, offerMakerRoles...); !ok {
		return
	}
	s.render(w, r, "offer_form", "people", "Draft an offer", s.offerVM(""))
}

func (s *Server) offerStart(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r, offerMakerRoles...)
	if !ok {
		return
	}
	id, err := s.app.StartOffer(u.ID, draftFrom(r))
	if err != nil {
		s.setFlash(r, err.Error())
		http.Redirect(w, r, "/offers/new", http.StatusSeeOther)
		return
	}
	s.setFlash(r, "Offer rendered. HR Admin approves this exact document under RSV-2 before any envelope is sent.")
	http.Redirect(w, r, "/cases/"+id, http.StatusSeeOther)
}

func (s *Server) offerEditPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireUser(w, r, offerMakerRoles...); !ok {
		return
	}
	id := r.PathValue("id")
	d, ok := s.app.OfferDraftOf(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	v := s.offerVM(id)
	v.D = d
	s.render(w, r, "offer_form", "people", "Edit offer "+id, v)
}

func (s *Server) offerEdit(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r, offerMakerRoles...)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := s.app.EditOffer(id, u.ID, draftFrom(r)); err != nil {
		s.setFlash(r, err.Error())
		http.Redirect(w, r, "/offers/"+id+"/edit", http.StatusSeeOther)
		return
	}
	s.setFlash(r, "Offer re-rendered. An approval given for the earlier document no longer releases anything.")
	http.Redirect(w, r, "/cases/"+id, http.StatusSeeOther)
}

// offerDocument serves the rendered offer, checked against its hash. It
// is the candidate's letter, so it is shown sandboxed: no script runs.
func (s *Server) offerDocument(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireUser(w, r, offerReaderRoles...); !ok {
		return
	}
	doc, err := s.app.OfferDocument(r.PathValue("id"))
	if err != nil {
		http.Error(w, "the document cannot be shown: "+err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(doc)
}

// docusignHook receives DocuSign Connect webhooks. It takes no session and
// names no role: the sender is a system, authenticated only by the
// Connect HMAC, which is checked before anything in the body is read.
// What a verified message says is only a hint to read the envelope back.
//
// Refusals are kept cheap. A post with no signature header is refused
// before its body is read. A source that has already used its budget of
// unverified posts is refused before its body is read (a signed webhook
// from it too: DocuSign retries, and the sweep covers it). The body is
// capped at hookMaxBody. Only a post whose HMAC fails counts against its
// source, so signed webhooks never use up a budget.
func (s *Server) docusignHook(w http.ResponseWriter, r *http.Request) {
	src, now := hookSource(r), time.Now()
	if s.hookLimiter.over(src, now) {
		tooMany(w)
		return
	}
	if r.Header.Get("X-DocuSign-Signature-1") == "" {
		if !s.hookLimiter.allow(src, now) {
			tooMany(w)
			return
		}
		code, msg := s.app.ESignHook(nil, r.Header)
		hookReply(w, code, msg)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, hookMaxBody+1))
	if err != nil {
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return
	}
	if len(body) > hookMaxBody {
		s.hookLimiter.allow(src, now)
		http.Error(w, "webhook body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !s.app.ConnectVerified(body, r.Header) && !s.hookLimiter.allow(src, now) {
		tooMany(w)
		return
	}
	code, msg := s.app.ESignHook(body, r.Header)
	hookReply(w, code, msg)
}

func hookReply(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, msg+"\n")
}
