package hris

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// NewServer serves the Darwinbox stand-in under /darwinbox/. The /api/
// routes are POST-only, need an api_key header, and report errors inside
// HTTP 200 as {"status":0,"message":…}, as Darwinbox's public docs describe.
// /api/demo/{mutation} and /_standin/quality exist only in the stand-in.
func NewServer(store *Store, apiKey string, quality []Issue) http.Handler {
	if quality == nil {
		quality = []Issue{}
	}
	mux := http.NewServeMux()
	authed := func(r *http.Request) bool {
		return subtle.ConstantTimeCompare([]byte(r.Header.Get("api_key")), []byte(apiKey)) == 1
	}
	api := func(h func(w http.ResponseWriter, r *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if !authed(r) {
				fail(w, "invalid api_key")
				return
			}
			h(w, r)
		}
	}

	mux.HandleFunc("/darwinbox/api/employees/delta", api(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			UpdatedSince string `json:"updated_since"`
		}
		if !decode(w, r, &body) {
			return
		}
		since, err := time.Parse(time.RFC3339, body.UpdatedSince)
		if err != nil {
			fail(w, "updated_since must be RFC3339")
			return
		}
		ok(w, store.Delta(since), nil)
	}))
	mux.HandleFunc("/darwinbox/api/employee", api(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID string `json:"associate_id"`
		}
		if !decode(w, r, &body) {
			return
		}
		a, found := store.Get(body.ID)
		if !found {
			fail(w, fmt.Sprintf("no employee with associate_id %q", body.ID))
			return
		}
		ok(w, a, nil)
	}))
	// The offer write-back (Journey B step 6). Darwinbox's public docs
	// describe no such endpoint; this is the stand-in's own.
	mux.HandleFunc("/darwinbox/api/offers/update", api(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID             string `json:"associate_id"`
			OfferRef       string `json:"offer_ref"`
			OfferStatus    string `json:"offer_status"`
			Name           string `json:"name"`
			DOJ            string `json:"doj"`
			Location       string `json:"location"`
			ManagerID      string `json:"manager_id"`
			PersonalEmail  string `json:"personal_email"`
			DocumentSHA256 string `json:"document_sha256"`
		}
		if !decode(w, r, &body) {
			return
		}
		doj, err := time.Parse(time.DateOnly, body.DOJ)
		switch {
		case body.ID == "" || body.OfferRef == "" || body.Name == "" || body.DocumentSHA256 == "":
			fail(w, "associate_id, offer_ref, name and document_sha256 are required")
			return
		case body.OfferStatus != "accepted":
			fail(w, "offer_status must be accepted")
			return
		case err != nil:
			fail(w, "doj must be yyyy-mm-dd")
			return
		}
		if err := store.AcceptOffer(OfferUpdate{ID: body.ID, OfferRef: body.OfferRef, OfferStatus: body.OfferStatus,
			Name: body.Name, Location: body.Location, ManagerID: body.ManagerID, PersonalEmail: body.PersonalEmail,
			DocumentSHA256: body.DocumentSHA256, DOJ: doj}); err != nil {
			fail(w, err.Error())
			return
		}
		a, _ := store.Get(body.ID)
		ok(w, a, map[string]any{"stand_in": true, "note": "stand-in only: offer write-back, not a documented Darwinbox API"})
	}))
	mux.HandleFunc("/darwinbox/api/demo/{mutation}", api(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID         string `json:"associate_id"`
			Date       string `json:"date"`
			ApprovedOn string `json:"approved_on"`
			Exit       string `json:"exit"`
			Reason     string `json:"reason"`
		}
		if !decode(w, r, &body) {
			return
		}
		date := func(name, v string) (time.Time, error) {
			t, err := time.Parse(time.DateOnly, v)
			if err != nil {
				return t, fmt.Errorf("%s must be yyyy-mm-dd", name)
			}
			return t, nil
		}
		var err error
		switch m := r.PathValue("mutation"); m {
		case "set_doj":
			var d time.Time
			if d, err = date("date", body.Date); err == nil {
				err = store.SetDOJ(body.ID, d)
			}
		case "withdraw":
			err = store.Withdraw(body.ID)
		case "approve_separation":
			var on, exit time.Time
			if on, err = date("approved_on", body.ApprovedOn); err == nil {
				if exit, err = date("exit", body.Exit); err == nil {
					err = store.ApproveSeparation(body.ID, on, exit)
				}
			}
		case "revoke_separation":
			err = store.RevokeSeparation(body.ID, body.Reason)
		case "terminate":
			var d time.Time
			if d, err = date("date", body.Date); err == nil {
				err = store.Terminate(body.ID, d)
			}
		default:
			err = fmt.Errorf("unknown demo mutation %q", m)
		}
		if err != nil {
			fail(w, err.Error())
			return
		}
		a, _ := store.Get(body.ID)
		ok(w, a, map[string]any{"stand_in": true, "note": "stand-in only: demo mutation, not a Darwinbox API"})
	}))
	mux.HandleFunc("/darwinbox/api/", api(func(w http.ResponseWriter, r *http.Request) {
		fail(w, "unknown endpoint")
	}))
	mux.HandleFunc("GET /darwinbox/_standin/quality", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			fail(w, "invalid api_key")
			return
		}
		ok(w, quality, map[string]any{"stand_in": true})
	})
	return mux
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		fail(w, "bad request body: "+err.Error())
		return false
	}
	return true
}

func ok(w http.ResponseWriter, data any, extra map[string]any) {
	out := map[string]any{"status": 1, "data": data}
	for k, v := range extra {
		out[k] = v
	}
	writeJSON(w, out)
}

func fail(w http.ResponseWriter, msg string) {
	writeJSON(w, map[string]any{"status": 0, "message": msg})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
