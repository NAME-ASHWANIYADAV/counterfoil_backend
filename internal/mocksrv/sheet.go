package mocksrv

import (
	"counterfoil/internal/core"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// The Admin sheet stand-in: one table, "Requests", that Admin works in for
// seats and access cards. It plays the Excel workbook of spec §3.5:
// Counterfoil's columns and Admin's columns, rows matched by Ref (never by
// position), no native idempotency beyond what the stand-in protocol adds.
// People can edit any cell, add their own rows or delete a row, as they
// can in Excel; those endpoints are for drills and the demo.

// CounterfoilColumns are the columns Counterfoil writes.
var CounterfoilColumns = []string{"ref", "type", "employee_id", "name", "date", "location", "unit", "requested_on", "request", "request_note"}

// AdminColumns are Admin's columns; Counterfoil never writes them.
var AdminColumns = []string{"status", "seat_no", "card_no", "done_by", "done_on", "admin_note"}

func (s *Server) sheetRoutes() {
	s.mux.HandleFunc("POST /cards/requests", s.sheetCreate)
	s.mux.HandleFunc("POST /cards/requests/update", s.sheetUpdate)
	s.mux.HandleFunc("GET /cards/requests", s.sheetList)
	s.mux.HandleFunc("GET /cards/requests/{id}", s.sheetGet)
	s.mux.HandleFunc("POST /sheet/edit", s.sheetEdit)
	s.mux.HandleFunc("POST /sheet/rows", s.sheetAddRow)
	s.mux.HandleFunc("POST /sheet/delete", s.sheetDelete)
	s.mux.HandleFunc("POST /admin/sheet/down", s.sheetSetDown)
}

// sheetDown answers for a sheet that cannot be reached (file moved, table
// renamed, delegated login expired). Called with s.mu held.
func (s *Server) sheetDown(w http.ResponseWriter) bool {
	if s.services["sheet"].Down {
		jsonOut(w, 503, Record{"error": "the Admin workbook cannot be opened (file moved, table renamed or login expired)"})
		return true
	}
	return false
}

// body reads a JSON body or, from the stand-in page, a form.
func body(r *http.Request) (map[string]any, bool) {
	out := map[string]any{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		_ = r.ParseForm()
		for k, v := range r.PostForm {
			if len(v) > 0 {
				out[k] = v[0]
			}
		}
		return out, true
	}
	_ = json.NewDecoder(r.Body).Decode(&out)
	return out, false
}

// rowsByRef returns the ids of rows whose Ref cell holds ref. Called with
// s.mu held.
func (s *Server) rowsByRef(ref string) []string {
	var ids []string
	for id, rec := range s.services["sheet"].Records {
		if rec["ref"] == ref {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func (s *Server) newRowID() string {
	svc := s.services["sheet"]
	svc.Counter++
	return fmt.Sprintf("R-%04d", svc.Counter)
}

// sheetCreate adds a row with Counterfoil's columns; Admin's start empty.
// The Ref cell is our reference (X-Client-Ref).
func (s *Server) sheetCreate(w http.ResponseWriter, r *http.Request) {
	b, _ := body(r)
	key := r.Header.Get("Idempotency-Key")
	ref := r.Header.Get("X-Client-Ref")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sheetDown(w) {
		return
	}
	svc := s.services["sheet"]
	if key != "" {
		if id, ok := svc.Seen[key]; ok {
			jsonOut(w, 200, readView(svc.Records[id]))
			return
		}
	}
	rec := Record{"id": s.newRowID(), "ref": ref, "created": time.Now().UTC()}
	for _, c := range AdminColumns {
		rec[c] = ""
	}
	for _, c := range CounterfoilColumns {
		if v, ok := b[c]; ok && c != "ref" {
			rec[c] = asText(v)
		}
	}
	if svc.Lie {
		jsonOut(w, 201, Record{"id": rec["id"]})
		return
	}
	svc.Records[rec["id"].(string)] = rec
	if key != "" {
		svc.Seen[key] = rec["id"].(string)
	}
	s.save()
	jsonOut(w, 201, readView(rec))
}

// asText stores a value as the real workbook does: one that would start a
// formula keeps Excel's apostrophe text marker (core.SheetText).
func asText(v any) any {
	if s, ok := v.(string); ok {
		return core.SheetText(s)
	}
	return v
}

// readView is a row as the workbook API reads it: the text marker is not
// part of a cell's value.
func readView(rec Record) Record {
	out := Record{}
	for k, v := range rec {
		if s, ok := v.(string); ok {
			v = core.SheetUntext(s)
		}
		out[k] = v
	}
	return out
}

// sheetUpdate changes Counterfoil's columns of the row whose Ref is given
// (a DOJ change, a cancellation). Zero rows: 404; several: 409 (a copy-
// pasted Ref). Admin's columns are never touched.
func (s *Server) sheetUpdate(w http.ResponseWriter, r *http.Request) {
	b, _ := body(r)
	ref, _ := b["ref"].(string)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sheetDown(w) {
		return
	}
	svc := s.services["sheet"]
	ids := s.rowsByRef(ref)
	switch {
	case len(ids) == 0:
		jsonOut(w, 404, Record{"error": "no row carries this Ref", "ref": ref})
		return
	case len(ids) > 1:
		jsonOut(w, 409, Record{"error": "several rows carry this Ref", "ref": ref})
		return
	}
	rec := svc.Records[ids[0]]
	if want, _ := b["employee_id"].(string); want != "" && rec["employee_id"] != want {
		jsonOut(w, 409, Record{"error": "the row belongs to another associate", "ref": ref})
		return
	}
	if svc.Lie {
		jsonOut(w, 200, Record{"id": rec["id"]})
		return
	}
	for _, c := range CounterfoilColumns {
		if v, ok := b[c]; ok && c != "ref" && c != "employee_id" {
			rec[c] = asText(v)
		}
	}
	rec["last_action_ref"] = r.Header.Get("X-Client-Ref")
	rec["updated"] = time.Now().UTC()
	s.save()
	jsonOut(w, 200, readView(rec))
}

// sheetList lists rows whose Ref (or last update reference) is client_ref;
// every row when it is empty.
func (s *Server) sheetList(w http.ResponseWriter, r *http.Request) {
	ref := r.URL.Query().Get("client_ref")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sheetDown(w) {
		return
	}
	out := []Record{}
	for _, rec := range s.services["sheet"].Records {
		if ref != "" && rec["ref"] != ref && rec["last_action_ref"] != ref {
			continue
		}
		out = append(out, readView(rec))
	}
	sort.Slice(out, func(i, j int) bool { return fmt.Sprint(out[i]["id"]) < fmt.Sprint(out[j]["id"]) })
	jsonOut(w, 200, out)
}

func (s *Server) sheetGet(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sheetDown(w) {
		return
	}
	if rec, ok := s.services["sheet"].Records[r.PathValue("id")]; ok {
		jsonOut(w, 200, readView(rec))
		return
	}
	jsonOut(w, 404, Record{"error": "not found"})
}

func (s *Server) sheetDone(w http.ResponseWriter, r *http.Request, form bool, code int, v Record) {
	if form {
		http.Redirect(w, r, "/#sheet", http.StatusSeeOther)
		return
	}
	jsonOut(w, code, readView(v))
}

// sheetEdit is a person editing cells of one row: any column, as in Excel.
func (s *Server) sheetEdit(w http.ResponseWriter, r *http.Request) {
	b, form := body(r)
	id, _ := b["id"].(string)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.services["sheet"].Records[id]
	if !ok {
		s.sheetDone(w, r, form, 404, Record{"error": "no such row", "id": id})
		return
	}
	for k, v := range b {
		if k != "id" {
			rec[k] = v
		}
	}
	s.save()
	s.sheetDone(w, r, form, 200, rec)
}

// sheetAddRow is a person adding a row of their own.
func (s *Server) sheetAddRow(w http.ResponseWriter, r *http.Request) {
	b, form := body(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := Record{"id": s.newRowID()}
	for _, c := range append(append([]string{}, CounterfoilColumns...), AdminColumns...) {
		rec[c] = ""
	}
	for k, v := range b {
		if k != "id" {
			rec[k] = v
		}
	}
	s.services["sheet"].Records[rec["id"].(string)] = rec
	s.save()
	s.sheetDone(w, r, form, 201, rec)
}

// sheetDelete is a person deleting a row.
func (s *Server) sheetDelete(w http.ResponseWriter, r *http.Request) {
	b, form := body(r)
	id, _ := b["id"].(string)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.services["sheet"].Records, id)
	s.save()
	s.sheetDone(w, r, form, 200, Record{"deleted": id})
}

// sheetSetDown makes the workbook unreachable (on=1) or reachable again.
func (s *Server) sheetSetDown(w http.ResponseWriter, r *http.Request) {
	on := r.URL.Query().Get("on") == "1" || r.FormValue("on") == "1"
	s.mu.Lock()
	s.services["sheet"].Down = on
	s.save()
	s.mu.Unlock()
	if r.Header.Get("Accept") == "application/json" {
		jsonOut(w, 200, Record{"sheet_down": on})
		return
	}
	http.Redirect(w, r, "/#sheet", http.StatusSeeOther)
}

// sheetUIRows returns the rows for the stand-in page. Called with s.mu held.
func (s *Server) sheetUIRows() []Record {
	var out []Record
	for _, rec := range s.services["sheet"].Records {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return fmt.Sprint(out[i]["id"]) < fmt.Sprint(out[j]["id"]) })
	return out
}
