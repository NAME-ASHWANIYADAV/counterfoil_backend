package mocksrv

import (
	"fmt"
	"net/http"
	"sort"
	"time"
)

// The MYND payroll stand-in (spec D-10). MYND publishes no API, so this
// shape is ours, not MYND's, and is labelled a stand-in everywhere: an F&F
// input carrying the sender's reference, refused when that reference is
// already on file, and its status (Received, Processed, Paid or Rejected)
// with a statement number. A real binding needs only MYND's API or file
// spec, shared through TBO.

// MYND statuses.
const (
	MyndReceived  = "Received"
	MyndProcessed = "Processed"
	MyndPaid      = "Paid"
	MyndRejected  = "Rejected"
)

func (s *Server) myndRoutes() {
	s.mux.HandleFunc("POST /mynd/v1/ff-inputs", s.myndSubmit)
	s.mux.HandleFunc("GET /mynd/v1/ff-inputs", s.myndList)
	s.mux.HandleFunc("GET /mynd/v1/ff-inputs/{id}", s.myndGet)
	s.mux.HandleFunc("POST /mynd/v1/ff-inputs/{id}/release", s.myndRelease)
	s.mux.HandleFunc("GET /mynd/v1/health", func(w http.ResponseWriter, r *http.Request) {
		jsonOut(w, 200, Record{"ok": true, "mode": "standin"})
	})
	// Drills and the demo: a person at MYND moves an input's status.
	s.mux.HandleFunc("POST /mynd/admin/ff-inputs/{id}/status", s.myndSetStatus)
}

// myndSubmit takes one F&F input. A second input with the same ref is
// refused (409), never stored twice.
func (s *Server) myndSubmit(w http.ResponseWriter, r *http.Request) {
	b, _ := body(r)
	ref, _ := b["ref"].(string)
	if ref == "" {
		jsonOut(w, 400, Record{"error": "ref is required"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	svc := s.services["mynd"]
	for _, rec := range svc.Records {
		if rec["ref"] == ref {
			jsonOut(w, 409, Record{"error": "an F&F input with this ref is already on file", "id": rec["id"]})
			return
		}
	}
	svc.Counter++
	id := fmt.Sprintf("FFI-%04d", svc.Counter)
	rec := Record{"id": id, "status": MyndReceived, "received_at": time.Now().UTC(), "statement_no": "", "reason": ""}
	for _, k := range []string{"ref", "employee_id", "payroll_id", "amount_inr", "period"} {
		if v, ok := b[k]; ok {
			rec[k] = v
		}
	}
	if svc.Lie {
		jsonOut(w, 201, Record{"id": id, "status": MyndReceived})
		return
	}
	svc.Records[id] = rec
	s.save()
	jsonOut(w, 201, rec)
}

func (s *Server) myndList(w http.ResponseWriter, r *http.Request) {
	ref := r.URL.Query().Get("ref")
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Record{}
	for _, rec := range s.services["mynd"].Records {
		if ref == "" || rec["ref"] == ref {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return fmt.Sprint(out[i]["id"]) < fmt.Sprint(out[j]["id"]) })
	jsonOut(w, 200, out)
}

func (s *Server) myndGet(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.services["mynd"].Records[r.PathValue("id")]; ok {
		jsonOut(w, 200, rec)
		return
	}
	jsonOut(w, 404, Record{"error": "no such F&F input"})
}

// myndRelease releases a received input for payment under the sender's
// release ref: it is Processed, with a statement number. The amount must
// be the one on file; a rejected input cannot be released.
func (s *Server) myndRelease(w http.ResponseWriter, r *http.Request) {
	b, _ := body(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	svc := s.services["mynd"]
	rec, ok := svc.Records[r.PathValue("id")]
	if !ok {
		jsonOut(w, 404, Record{"error": "no such F&F input"})
		return
	}
	rel, _ := b["release_ref"].(string)
	switch {
	case rel == "":
		jsonOut(w, 400, Record{"error": "release_ref is required"})
		return
	case rec["release_ref"] == rel:
		jsonOut(w, 200, rec)
		return
	case rec["release_ref"] != nil && rec["release_ref"] != "":
		jsonOut(w, 409, Record{"error": "this input was released under another ref"})
		return
	case rec["status"] == MyndRejected:
		jsonOut(w, 409, Record{"error": "this input is Rejected: " + fmt.Sprint(rec["reason"])})
		return
	case fmt.Sprint(rec["amount_inr"]) != fmt.Sprint(b["amount_inr"]):
		jsonOut(w, 409, Record{"error": "the amount differs from the input on file"})
		return
	}
	if svc.Lie {
		jsonOut(w, 200, Record{"id": rec["id"], "status": MyndProcessed})
		return
	}
	svc.Counter++
	rec["release_ref"] = rel
	rec["status"] = MyndProcessed
	rec["statement_no"] = fmt.Sprintf("STM-%05d", svc.Counter)
	rec["processed_at"] = time.Now().UTC()
	s.save()
	jsonOut(w, 200, rec)
}

// myndSetStatus is a person at MYND marking an input Paid, Rejected (with
// a reason) or Received again (after a correction).
func (s *Server) myndSetStatus(w http.ResponseWriter, r *http.Request) {
	b, form := body(r)
	st, _ := b["status"].(string)
	if st != MyndReceived && st != MyndProcessed && st != MyndPaid && st != MyndRejected {
		jsonOut(w, 400, Record{"error": "status must be Received, Processed, Paid or Rejected"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.services["mynd"].Records[r.PathValue("id")]
	if !ok {
		jsonOut(w, 404, Record{"error": "no such F&F input"})
		return
	}
	rec["status"] = st
	rec["reason"], _ = b["reason"].(string)
	rec["status_at"] = time.Now().UTC()
	s.save()
	if form {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	jsonOut(w, 200, rec)
}
