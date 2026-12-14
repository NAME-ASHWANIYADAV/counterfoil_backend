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
	edit, msg := s.app.EditOffer, "Offer re-rendered. An approval given for the earlier document no longer releases anything."
	if c, ok := s.app.Case(id); ok && c.Facts["envelope_id"] != nil && c.Facts["envelope_id"] != "" {
		edit, msg = s.app.ReviseOffer, "Revised offer rendered. HR Admin first approves voiding the envelope that is out, then the new document."
	}
	if err := edit(id, u.ID, draftFrom(r)); err != nil {
		s.setFlash(r, err.Error())
		http.Redirect(w, r, "/offers/"+id+"/edit", http.StatusSeeOther)
		return
	}
	s.setFlash(r, msg)
	http.Redirect(w, r, "/cases/"+id, http.StatusSeeOther)
}

// offerWithdraw is HR Ops requesting a withdrawal (B8); HR Admin decides.
func (s *Server) offerWithdraw(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r, offerMakerRoles...)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := s.app.WithdrawOffer(id, u.ID, r.FormValue("reason")); err != nil {
		s.setFlash(r, err.Error())
	} else {
		s.setFlash(r, "Withdrawal requested. A live envelope is voided only once HR Admin approves (RSV-2).")
	}
	http.Redirect(w, r, "/cases/"+id, http.StatusSeeOther)
}

// offerCorrect is HR Ops correcting the signer's address after a bounce
// (B6); HR Admin decides, and the same envelope is corrected.
func (s *Server) offerCorrect(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r, offerMakerRoles...)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := s.app.CorrectOfferAddress(id, u.ID, r.FormValue("email")); err != nil {
		s.setFlash(r, err.Error())
	} else {
		s.setFlash(r, "Correction requested. HR Admin approves it (RSV-2); the same envelope is then corrected and resent.")
	}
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
// A post with no signature header is refused (401) before its body is
// read. A signed post is never refused before its HMAC is checked, so
// forged traffic from a shared address (a proxy) cannot starve real
// webhooks from it; the body is capped at hookMaxBody, which bounds the
// cost of checking. Only a post whose HMAC fails counts against its
// source's budget: 401 within it, 429 once over.
func (s *Server) docusignHook(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-DocuSign-Signature-1") == "" {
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
		http.Error(w, "webhook body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !s.app.ConnectVerified(body, r.Header) && !s.hookLimiter.allow(hookSource(r), time.Now()) {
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
