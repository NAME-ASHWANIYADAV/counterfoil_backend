// Package darwinbox is the adapter for the Darwinbox stand-in's API
// (internal/hris/server.go): POST-only, an api_key header, and errors
// reported inside HTTP 200 as {"status":0,"message":…}. It serves the
// offer write-back of Journey B step 6, hris.offer.update: an accepted
// offer with its signed document's hash. The record is keyed by Associate
// ID and carries our reference (the offer's case id) and the document
// hash, so read-back is attributed and a write that already landed is
// found before anything is sent again.
package darwinbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
)

// ActOfferUpdate is the action this adapter serves.
const ActOfferUpdate = "hris.offer.update"

// Adapter talks to the stand-in at base (its host followed by /darwinbox).
type Adapter struct {
	base     string
	apiKey   string
	contract adapters.Contract
	client   *http.Client
}

var _ adapters.Adapter = (*Adapter)(nil)

// New builds the adapter. A nil client gets one with a short timeout.
func New(base, apiKey string, c adapters.Contract, client *http.Client) *Adapter {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &Adapter{base: strings.TrimRight(base, "/"), apiKey: apiKey, contract: c, client: client}
}

func (a *Adapter) Name() string                { return a.contract.Adapter }
func (a *Adapter) Contract() adapters.Contract { return a.contract }

// remoteError is a failure the server reported inside HTTP 200.
type remoteError struct{ msg string }

func (e *remoteError) Error() string { return "darwinbox: " + e.msg }

// call POSTs body to path and decodes the data of a {"status":1} reply.
func (a *Adapter) call(ctx context.Context, path string, body any) (map[string]any, error) {
	if a.base == "" {
		return nil, fmt.Errorf("darwinbox: no HRIS URL is configured")
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("api_key", a.apiKey)
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("darwinbox: %s: HTTP %d", path, resp.StatusCode)
	}
	var env struct {
		Status  *int           `json:"status"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&env); err != nil {
		return nil, fmt.Errorf("darwinbox: %s: bad response: %w", path, err)
	}
	if env.Status == nil {
		return nil, fmt.Errorf("darwinbox: %s: response has no status", path)
	}
	if *env.Status != 1 {
		return nil, &remoteError{env.Message}
	}
	return env.Data, nil
}

func arg(in core.Intent, k string) string {
	s, _ := in.Args[k].(string)
	return s
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// get reads the associate; found is false when the stand-in reports no
// such associate.
func (a *Adapter) get(ctx context.Context, id string) (map[string]any, bool, error) {
	rec, err := a.call(ctx, "/api/employee", map[string]string{"associate_id": id})
	if re, ok := err.(*remoteError); ok && strings.Contains(re.msg, "no employee") {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return rec, true, nil
}

// Find reports a record already carrying our offer reference. A record
// for the associate without it (another offer's, or a workbook row) is a
// conflict: nothing is sent and a person looks.
func (a *Adapter) Find(ctx context.Context, in core.Intent) (adapters.Record, bool, error) {
	if in.Action != ActOfferUpdate {
		return nil, false, nil
	}
	rec, found, err := a.get(ctx, arg(in, "employee_id"))
	if err != nil || !found {
		return nil, false, err
	}
	if str(rec, "offer_ref") != arg(in, "offer_ref") {
		return nil, false, fmt.Errorf("darwinbox: associate %s already has a record that does not carry offer %s: %w",
			arg(in, "employee_id"), arg(in, "offer_ref"), adapters.ErrConflict)
	}
	rec["id"] = str(rec, "associate_id")
	return adapters.Record(rec), true, nil
}

// Send writes the accepted offer once.
func (a *Adapter) Send(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	if in.Action != ActOfferUpdate {
		return adapters.Reply{}, fmt.Errorf("darwinbox: action %q is not in the contract", in.Action)
	}
	body := map[string]any{"associate_id": arg(in, "employee_id")}
	for _, k := range []string{"offer_ref", "offer_status", "name", "doj", "location", "manager_id", "personal_email"} {
		body[k] = arg(in, k)
	}
	body["document_sha256"] = arg(in, "document_sha256")
	// Fail closed on a record that is not ours, even if Send is reached
	// without a Find (the stand-in refuses it too).
	if rec, found, err := a.get(ctx, arg(in, "employee_id")); err == nil && found && str(rec, "offer_ref") != arg(in, "offer_ref") {
		return adapters.Reply{}, fmt.Errorf("darwinbox: nothing sent: associate %s has a record that is not ours: %w", arg(in, "employee_id"), adapters.ErrConflict)
	}
	rec, err := a.call(ctx, "/api/offers/update", body)
	if err != nil {
		return adapters.Reply{}, err
	}
	return adapters.Reply{Status: 200, ID: str(rec, "associate_id"), Body: rec}, nil
}

// ReadBack reads the associate by id: applied and attributed when the
// record carries our offer reference, the accepted status and the signed
// document's hash.
func (a *Adapter) ReadBack(ctx context.Context, in core.Intent, _ adapters.Reply) (adapters.Verdict, error) {
	if in.Action != ActOfferUpdate {
		return adapters.Verdict{}, fmt.Errorf("darwinbox: no read-back for %q", in.Action)
	}
	rec, found, err := a.get(ctx, arg(in, "employee_id"))
	switch {
	case err != nil:
		return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
	case !found:
		return adapters.Verdict{State: adapters.StateNotApplied, Note: "the HRIS has no record for the associate"}, nil
	case str(rec, "offer_ref") != arg(in, "offer_ref"):
		return adapters.Verdict{State: adapters.StateNotApplied, Note: "the HRIS record does not carry our offer reference"}, nil
	case str(rec, "offer_status") != "accepted" || str(rec, "offer_document_sha256") != arg(in, "document_sha256"):
		return adapters.Verdict{State: adapters.StateNotApplied, Note: "the HRIS record carries our reference but not the accepted offer and signed document"}, nil
	}
	return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: str(rec, "associate_id"),
		Note: "the HRIS record carries our offer reference, the accepted status and the signed document's hash (service status " + str(rec, "service_status") + ")"}, nil
}

// Health asks for an associate no record has; a reachable stand-in with a
// valid key answers "no employee" inside 200.
func (a *Adapter) Health(ctx context.Context) adapters.Health {
	h := adapters.Health{Mode: a.contract.Mode, CheckedAt: time.Now().UTC()}
	if _, _, err := a.get(ctx, "health-probe"); err != nil {
		h.Detail = err.Error()
		return h
	}
	h.OK = true
	return h
}
