// Package esign is the adapter for an e-signature system that speaks the
// shape of DocuSign's public eSignature REST API (v2.1): envelopes with
// text custom fields, envelope get and list, void and recipient
// correction. It is bound to the stand-in in internal/mocksrv; with a
// token (NewAuthed) the docusign package points it at a real account.
//
// Our reference goes in the envelope's text custom field cfoil_ref, and
// Find searches by it before any create, so a create whose reply was lost
// is found rather than sent twice (spec B4).
package esign

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/core"
)

// Custom field names written on every envelope we create.
const (
	FieldRef      = "cfoil_ref"      // core.Short of the intent key
	FieldOffer    = "cfoil_offer"    // the case id, for people
	FieldDocument = "cfoil_document" // the SHA-256 of the document sent
)

// Actions this adapter serves.
const (
	ActCreate  = "esign.envelope.create"
	ActVoid    = "esign.envelope.void"
	ActCorrect = "esign.envelope.correct"
)

// DocSource returns a document's bytes by their SHA-256.
type DocSource func(hash string) ([]byte, error)

// Adapter talks to one account of an eSignature-shaped API.
type Adapter struct {
	base     string // up to and including /restapi
	account  string
	contract adapters.Contract
	client   *http.Client
	docs     DocSource
	auth     oauth.Doer // nil for the stand-in
	maxWait  time.Duration
}

var (
	_ adapters.Adapter = (*Adapter)(nil)
	_ adapters.Lister  = (*Adapter)(nil)
	_ adapters.Getter  = (*Adapter)(nil)

	_ adapters.Documenter = (*Adapter)(nil)
)

// maxDocument bounds a combined-document download.
const maxDocument = 16 << 20

// send sends one request built by newReq: with a token through
// oauth.DoLimited (Authorization set there, refreshed once on a 401, a 429
// returned as *oauth.RateLimited), else plainly.
func (a *Adapter) send(ctx context.Context, newReq func() (*http.Request, error)) (*http.Response, error) {
	if a.auth == nil {
		req, err := newReq()
		if err != nil {
			return nil, err
		}
		return a.client.Do(req.WithContext(ctx))
	}
	return oauth.DoLimited(ctx, a.auth, a.client, newReq, a.maxWait)
}

// Document downloads an envelope's combined document (the signed PDF).
func (a *Adapter) Document(ctx context.Context, id string) ([]byte, error) {
	resp, err := a.send(ctx, func() (*http.Request, error) {
		req, err := http.NewRequest("GET", a.envelopes("/"+url.PathEscape(id)+"/documents/combined"), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/pdf")
		return req, nil
	})
	if err != nil {
		return nil, fmt.Errorf("esign: download %s: %w", id, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxDocument+1))
	if err != nil {
		return nil, fmt.Errorf("esign: download %s: %w", id, err)
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("esign: download %s returned %d", id, resp.StatusCode)
	}
	if len(b) > maxDocument {
		return nil, fmt.Errorf("esign: document %s is larger than %d bytes", id, maxDocument)
	}
	return b, nil
}

// New builds the adapter. base is the API root (for the stand-in, the mock
// server followed by /esign/restapi).
func New(base, account string, c adapters.Contract, client *http.Client, docs DocSource) *Adapter {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &Adapter{base: strings.TrimRight(base, "/"), account: account, contract: c, client: client, docs: docs}
}

// NewAuthed is New for a real account: every request carries a token from
// auth, and a 429 within maxWait is waited out once.
func NewAuthed(base, account string, c adapters.Contract, client *http.Client, docs DocSource, auth oauth.Doer, maxWait time.Duration) *Adapter {
	a := New(base, account, c, client, docs)
	a.auth, a.maxWait = auth, maxWait
	if a.maxWait == 0 {
		a.maxWait = 5 * time.Second
	}
	return a
}

func (a *Adapter) Name() string                { return a.contract.Adapter }
func (a *Adapter) Contract() adapters.Contract { return a.contract }

func (a *Adapter) envelopes(path string) string {
	return a.base + "/v2.1/accounts/" + url.PathEscape(a.account) + "/envelopes" + path
}

func (a *Adapter) do(ctx context.Context, method, u string, body any) (int, map[string]any, error) {
	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		payload = b
	}
	resp, err := a.send(ctx, func() (*http.Request, error) {
		var rd io.Reader
		if payload != nil {
			rd = bytes.NewReader(payload)
		}
		req, err := http.NewRequest(method, u, rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, nil
	})
	if err != nil {
		return 0, nil, fmt.Errorf("esign: %s %s: %w", method, strings.SplitN(strings.TrimPrefix(u, a.base), "?", 2)[0], err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return resp.StatusCode, nil, fmt.Errorf("esign: decode %s %s: %w", method, u, err)
	}
	return resp.StatusCode, out, nil
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// CustomField reads a text custom field from an envelope record.
func CustomField(rec map[string]any, name string) string {
	cf, _ := rec["customFields"].(map[string]any)
	list, _ := cf["textCustomFields"].([]any)
	for _, x := range list {
		f, _ := x.(map[string]any)
		if str(f, "name") == name {
			return str(f, "value")
		}
	}
	return ""
}

// SignerEmail reads the first signer's address from an envelope record.
func SignerEmail(rec map[string]any) string {
	rc, _ := rec["recipients"].(map[string]any)
	list, _ := rc["signers"].([]any)
	if len(list) == 0 {
		return ""
	}
	sg, _ := list[0].(map[string]any)
	return str(sg, "email")
}

// List returns the envelopes whose cfoil_ref custom field holds ref.
func (a *Adapter) List(ctx context.Context, _ string, ref string) ([]adapters.Record, error) {
	// DocuSign needs from_date alongside custom_field, and lists custom
	// fields and recipients only when asked (include).
	q := url.Values{"custom_field": {FieldRef + "=" + ref}, "from_date": {"2000-01-01T00:00:00Z"},
		"include": {"custom_fields,recipients"}}
	code, body, err := a.do(ctx, "GET", a.envelopes("?"+q.Encode()), nil)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("esign: list by %s returned %d: %s", FieldRef, code, str(body, "message"))
	}
	list, _ := body["envelopes"].([]any)
	out := make([]adapters.Record, 0, len(list))
	for _, x := range list {
		if m, ok := x.(map[string]any); ok {
			out = append(out, adapters.Record(m))
		}
	}
	return out, nil
}

// Get reads one envelope by its id: its status as the e-signature system
// records it.
func (a *Adapter) Get(ctx context.Context, _ string, id string) (adapters.Record, error) {
	code, body, err := a.do(ctx, "GET", a.envelopes("/"+url.PathEscape(id)), nil)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("esign: envelope %s returned %d: %s", id, code, str(body, "message"))
	}
	return adapters.Record(body), nil
}

// Find looks, before a create, for an envelope carrying our reference.
// Several envelopes with it are an error: a person must look.
func (a *Adapter) Find(ctx context.Context, in core.Intent) (adapters.Record, bool, error) {
	if in.Action != ActCreate {
		return nil, false, nil
	}
	recs, err := a.List(ctx, in.Action, core.Short(in.Key))
	if err != nil {
		return nil, false, err
	}
	switch len(recs) {
	case 0:
		return nil, false, nil
	case 1:
		r := recs[0]
		r["id"] = str(r, "envelopeId")
		return r, true, nil
	default:
		return nil, false, fmt.Errorf("esign: %d envelopes carry our reference %s", len(recs), core.Short(in.Key))
	}
}

func arg(in core.Intent, k string) string {
	s, _ := in.Args[k].(string)
	return s
}

// Send performs the write once.
func (a *Adapter) Send(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	if _, ok := a.contract.Spec(in.Action); !ok {
		return adapters.Reply{}, fmt.Errorf("esign: action %q is not in the contract", in.Action)
	}
	var code int
	var body map[string]any
	var err error
	switch in.Action {
	case ActCreate:
		hash := arg(in, "document_hash")
		if a.docs == nil {
			return adapters.Reply{}, fmt.Errorf("esign: no document store")
		}
		doc, derr := a.docs(hash)
		if derr != nil {
			return adapters.Reply{}, fmt.Errorf("esign: nothing sent: the approved document %s cannot be read: %w", core.Short(hash), derr)
		}
		if core.Hash(doc) != hash {
			return adapters.Reply{}, fmt.Errorf("esign: nothing sent: the document bytes do not hash to the approved %s", core.Short(hash))
		}
		code, body, err = a.do(ctx, "POST", a.envelopes(""), map[string]any{
			"emailSubject": arg(in, "subject"),
			"status":       "sent",
			"documents": []map[string]any{{
				"documentId": "1", "name": "Offer " + arg(in, "offer_ref"), "fileExtension": "html",
				"documentBase64": base64.StdEncoding.EncodeToString(doc),
			}},
			"recipients": map[string]any{"signers": []map[string]any{{
				"email": arg(in, "signer_email"), "name": arg(in, "signer_name"), "recipientId": "1", "routingOrder": "1",
			}}},
			"customFields": map[string]any{"textCustomFields": []map[string]any{
				{"name": FieldRef, "value": core.Short(in.Key), "show": "false"},
				{"name": FieldOffer, "value": arg(in, "offer_ref"), "show": "false"},
				{"name": FieldDocument, "value": hash, "show": "false"},
			}},
		})
	case ActVoid:
		code, body, err = a.do(ctx, "PUT", a.envelopes("/"+url.PathEscape(arg(in, "envelope_id"))), map[string]any{
			"status": "voided", "voidedReason": arg(in, "reason") + " [" + FieldRef + ":" + core.Short(in.Key) + "]",
		})
	case ActCorrect:
		q := url.Values{"resend_envelope": {"true"}}
		code, body, err = a.do(ctx, "PUT", a.envelopes("/"+url.PathEscape(arg(in, "envelope_id"))+"/recipients?"+q.Encode()),
			map[string]any{"signers": []map[string]any{{"recipientId": "1", "email": arg(in, "signer_email"), "name": arg(in, "signer_name")}}})
	default:
		return adapters.Reply{}, fmt.Errorf("esign: no send for %q", in.Action)
	}
	if err != nil {
		return adapters.Reply{Status: code}, err
	}
	return adapters.Reply{Status: code, ID: str(body, "envelopeId"), Body: body}, nil
}

// ReadBack asks the e-signature system what stands.
//   - create: one envelope carries our reference and the document hash we
//     sent: applied, attributed.
//   - void: the envelope is voided and its reason carries our reference:
//     attributed; voided without it: observed.
//   - correct: the signer's address is the one we sent: observed (the
//     record does not carry our reference).
func (a *Adapter) ReadBack(ctx context.Context, in core.Intent, _ adapters.Reply) (adapters.Verdict, error) {
	switch in.Action {
	case ActCreate:
		recs, err := a.List(ctx, in.Action, core.Short(in.Key))
		if err != nil {
			return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
		}
		switch {
		case len(recs) == 0:
			return adapters.Verdict{State: adapters.StateNotApplied, Note: "no envelope carries our reference"}, nil
		case len(recs) > 1:
			return adapters.Verdict{State: adapters.StateUnknown, Note: fmt.Sprintf("%d envelopes carry our reference", len(recs))}, nil
		case CustomField(recs[0], FieldDocument) != arg(in, "document_hash"):
			return adapters.Verdict{State: adapters.StateNotApplied,
				Note: "an envelope carries our reference but holds a different document"}, nil
		}
		return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: str(recs[0], "envelopeId"),
			Note: "the envelope carries our reference and the approved document's hash (status " + str(recs[0], "status") + ")"}, nil
	case ActVoid, ActCorrect:
		rec, err := a.Get(ctx, in.Action, arg(in, "envelope_id"))
		if err != nil {
			return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
		}
		id := str(rec, "envelopeId")
		if in.Action == ActVoid {
			if str(rec, "status") != "voided" {
				return adapters.Verdict{State: adapters.StateNotApplied, Note: "the envelope is " + str(rec, "status")}, nil
			}
			if strings.Contains(str(rec, "voidedReason"), FieldRef+":"+core.Short(in.Key)) {
				return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: id,
					Note: "voided, and the reason carries our reference"}, nil
			}
			return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvObserved, ExternalRef: id,
				Note: "voided, but not by our request"}, nil
		}
		if strings.EqualFold(SignerEmail(rec), arg(in, "signer_email")) {
			return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvObserved, ExternalRef: id,
				Note: "the signer's address is the corrected one"}, nil
		}
		return adapters.Verdict{State: adapters.StateNotApplied, Note: "the signer's address is not the corrected one"}, nil
	}
	return adapters.Verdict{}, fmt.Errorf("esign: no read-back for %q", in.Action)
}

// Health lists envelopes for a reference no envelope carries; it is OK
// only on a 200.
func (a *Adapter) Health(ctx context.Context) adapters.Health {
	h := adapters.Health{Mode: a.contract.Mode, CheckedAt: time.Now().UTC()}
	if _, err := a.List(ctx, ActCreate, "health-probe"); err != nil {
		h.Detail = err.Error()
		return h
	}
	h.OK = true
	return h
}
