package mocksrv

// The e-signature stand-in. Its routes follow the shape of DocuSign's
// public eSignature REST API (v2.1), lightly: envelope create with text
// custom fields, envelope get, list by custom field and status change
// date, combined document download, void and recipient correction, and
// Connect-style webhooks signed with HMAC-SHA256 in X-DocuSign-Signature-1.
// It is built from the public documentation only and is not DocuSign.
// Admin knobs move an envelope to completed, declined, voided or expired
// (with or without a webhook) and send duplicate, forged or unsigned
// webhooks, for drills.

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const esignBase = "/esign/restapi/v2.1/accounts/{acct}/envelopes"

type esTextField struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Show  string `json:"show,omitempty"`
}

type esSigner struct {
	Email        string `json:"email"`
	Name         string `json:"name"`
	RecipientID  string `json:"recipientId"`
	RoutingOrder string `json:"routingOrder,omitempty"`
	Status       string `json:"status,omitempty"`
	// DeclinedReason is what the signer typed when declining.
	DeclinedReason string `json:"declinedReason,omitempty"`
}

type esDocument struct {
	DocumentID     string `json:"documentId"`
	Name           string `json:"name"`
	FileExtension  string `json:"fileExtension,omitempty"`
	DocumentBase64 string `json:"documentBase64,omitempty"`
}

type esEnvelope struct {
	EnvelopeID            string        `json:"envelopeId"`
	Status                string        `json:"status"`
	EmailSubject          string        `json:"emailSubject"`
	CreatedDateTime       string        `json:"createdDateTime"`
	SentDateTime          string        `json:"sentDateTime,omitempty"`
	StatusChangedDateTime string        `json:"statusChangedDateTime"`
	VoidedReason          string        `json:"voidedReason,omitempty"`
	TextCustomFields      []esTextField `json:"textCustomFields"`
	Signers               []esSigner    `json:"signers"`
	Documents             []esDocument  `json:"documents"`
	LastEvent             string        `json:"last_event,omitempty"` // the Connect event the next webhook names
	DocMode               string        `json:"doc_mode,omitempty"`   // stand-in drill: "" | fail | unstable
	DocReads              int           `json:"doc_reads,omitempty"`  // downloads while unstable
}

// view is the envelope as the API returns it (documents are fetched on
// their own route).
func (e *esEnvelope) view(acct string) map[string]any {
	return map[string]any{
		"envelopeId": e.EnvelopeID, "status": e.Status, "emailSubject": e.EmailSubject,
		"createdDateTime": e.CreatedDateTime, "sentDateTime": e.SentDateTime,
		"statusChangedDateTime": e.StatusChangedDateTime, "voidedReason": e.VoidedReason,
		"uri":          "/envelopes/" + e.EnvelopeID,
		"customFields": map[string]any{"textCustomFields": e.TextCustomFields},
		"recipients":   map[string]any{"signers": e.Signers},
		"accountId":    acct,
	}
}

func (e *esEnvelope) field(name string) string {
	for _, f := range e.TextCustomFields {
		if f.Name == name {
			return f.Value
		}
	}
	return ""
}

// esignState is the stand-in's own record, kept beside the other services.
type esignState struct {
	Envelopes   map[string]*esEnvelope `json:"envelopes"`
	Seq         int                    `json:"seq"`
	StatusReads map[string]int         `json:"status_reads"` // GET of one envelope, by id
	ListReads   int                    `json:"list_reads"`
}

func (s *Server) esignPath() string { return filepath.Join(s.dir, "esign_state.json") }

func (s *Server) loadESign() {
	s.es = &esignState{Envelopes: map[string]*esEnvelope{}, StatusReads: map[string]int{}}
	b, err := os.ReadFile(s.esignPath())
	if err != nil {
		return
	}
	var st esignState
	if json.Unmarshal(b, &st) == nil {
		if st.Envelopes == nil {
			st.Envelopes = map[string]*esEnvelope{}
		}
		if st.StatusReads == nil {
			st.StatusReads = map[string]int{}
		}
		s.es = &st
	}
}

// saveESign persists the stand-in. Called with s.mu held.
func (s *Server) saveESign() {
	b, _ := json.MarshalIndent(s.es, "", " ")
	_ = os.WriteFile(s.esignPath(), b, 0o644)
}

// SetConnect points Connect webhooks at url, signed with secret. An empty
// url sends none.
func (s *Server) SetConnect(url, secret string) {
	s.mu.Lock()
	s.connectURL, s.connectSecret = url, secret
	s.mu.Unlock()
}

func (s *Server) esignRoutes() {
	s.mux.HandleFunc("POST "+esignBase, s.esCreate)
	s.mux.HandleFunc("GET "+esignBase, s.esList)
	s.mux.HandleFunc("GET "+esignBase+"/{id}", s.esGet)
	s.mux.HandleFunc("PUT "+esignBase+"/{id}", s.esVoid)
	s.mux.HandleFunc("PUT "+esignBase+"/{id}/recipients", s.esCorrect)
	s.mux.HandleFunc("GET "+esignBase+"/{id}/documents/combined", s.esCombined)
	s.mux.HandleFunc("POST /admin/esign/envelopes/{id}/status", s.esAdminStatus)
	s.mux.HandleFunc("POST /admin/esign/envelopes/{id}/webhook", s.esAdminWebhook)
	s.mux.HandleFunc("POST /admin/esign/envelopes/{id}/document", s.esAdminDocument)
	s.mux.HandleFunc("GET /admin/esign/stats", s.esStats)
}

func esError(w http.ResponseWriter, code int, errCode, msg string) {
	jsonOut(w, code, map[string]any{"errorCode": errCode, "message": msg})
}

func nowStamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s *Server) esCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EmailSubject string       `json:"emailSubject"`
		Status       string       `json:"status"`
		Documents    []esDocument `json:"documents"`
		Recipients   struct {
			Signers []esSigner `json:"signers"`
		} `json:"recipients"`
		CustomFields struct {
			TextCustomFields []esTextField `json:"textCustomFields"`
		} `json:"customFields"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&in); err != nil {
		esError(w, 400, "INVALID_REQUEST_BODY", err.Error())
		return
	}
	if len(in.Documents) == 0 || len(in.Recipients.Signers) == 0 {
		esError(w, 400, "ENVELOPE_IS_INCOMPLETE", "an envelope needs a document and a signer")
		return
	}
	for _, sg := range in.Recipients.Signers {
		if !strings.Contains(sg.Email, "@") {
			esError(w, 400, "INVALID_EMAIL_ADDRESS_FOR_RECIPIENT", "signer email is not valid")
			return
		}
	}
	s.mu.Lock()
	s.es.Seq++
	now := nowStamp()
	e := &esEnvelope{
		EnvelopeID: fmt.Sprintf("5e1f0000-0000-4000-8000-%012d", s.es.Seq), Status: "sent",
		EmailSubject: in.EmailSubject, CreatedDateTime: now, SentDateTime: now, StatusChangedDateTime: now,
		TextCustomFields: in.CustomFields.TextCustomFields, Documents: in.Documents,
	}
	for _, sg := range in.Recipients.Signers {
		sg.Status = "sent"
		e.Signers = append(e.Signers, sg)
	}
	if in.Status == "created" {
		e.Status = "created"
		e.SentDateTime = ""
	}
	s.es.Envelopes[e.EnvelopeID] = e
	s.saveESign()
	s.mu.Unlock()
	jsonOut(w, 201, map[string]any{"envelopeId": e.EnvelopeID, "status": e.Status,
		"statusDateTime": e.StatusChangedDateTime, "uri": "/envelopes/" + e.EnvelopeID})
}

// esList lists envelopes, filtered as the public API describes:
// from_date (status changed on or after), status (comma list) and
// custom_field=<name>=<value>.
func (s *Server) esList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from := q.Get("from_date")
	if from == "" && q.Get("custom_field") == "" {
		esError(w, 400, "INVALID_REQUEST_PARAMETER", "from_date or custom_field is required")
		return
	}
	statuses := map[string]bool{}
	for _, st := range strings.Split(q.Get("status"), ",") {
		if st = strings.TrimSpace(st); st != "" {
			statuses[st] = true
		}
	}
	cfName, cfValue, cf := strings.Cut(q.Get("custom_field"), "=")
	s.mu.Lock()
	s.es.ListReads++
	var ids []string
	for id, e := range s.es.Envelopes {
		if from != "" && e.StatusChangedDateTime < from {
			continue
		}
		if len(statuses) > 0 && !statuses[e.Status] {
			continue
		}
		if cf && e.field(cfName) != cfValue {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.es.Envelopes[id].view(r.PathValue("acct")))
	}
	s.saveESign()
	s.mu.Unlock()
	n := fmt.Sprint(len(out))
	jsonOut(w, 200, map[string]any{"resultSetSize": n, "totalSetSize": n, "startPosition": "0", "envelopes": out})
}

func (s *Server) esGet(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.es.Envelopes[r.PathValue("id")]
	if !ok {
		esError(w, 404, "ENVELOPE_DOES_NOT_EXIST", "the envelope does not exist")
		return
	}
	s.es.StatusReads[e.EnvelopeID]++
	s.saveESign()
	jsonOut(w, 200, e.view(r.PathValue("acct")))
}

// esVoid voids an envelope in flight. Voiding is the only change this
// route accepts; a completed envelope cannot be voided.
func (s *Server) esVoid(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Status       string `json:"status"`
		VoidedReason string `json:"voidedReason"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.es.Envelopes[r.PathValue("id")]
	switch {
	case !ok:
		esError(w, 404, "ENVELOPE_DOES_NOT_EXIST", "the envelope does not exist")
		return
	case in.Status != "voided" || strings.TrimSpace(in.VoidedReason) == "":
		esError(w, 400, "INVALID_REQUEST_BODY", "only status voided with a voidedReason is accepted")
		return
	case e.Status == "voided":
	case e.Status == "completed" || e.Status == "declined":
		esError(w, 400, "ENVELOPE_CANNOT_VOID", "an envelope that is "+e.Status+" cannot be voided")
		return
	default:
		e.Status, e.VoidedReason, e.StatusChangedDateTime = "voided", in.VoidedReason, nowStamp()
		s.saveESign()
	}
	jsonOut(w, 200, map[string]any{"envelopeId": e.EnvelopeID})
}

// esCorrect changes a signer's address or name on an envelope in flight
// (recipient correction); the envelope is resent to the new address.
func (s *Server) esCorrect(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Signers []esSigner `json:"signers"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.es.Envelopes[r.PathValue("id")]
	if !ok {
		esError(w, 404, "ENVELOPE_DOES_NOT_EXIST", "the envelope does not exist")
		return
	}
	if e.Status != "sent" && e.Status != "delivered" {
		esError(w, 400, "ENVELOPE_INVALID_STATUS", "an envelope that is "+e.Status+" cannot be corrected")
		return
	}
	var results []map[string]any
	for _, in := range in.Signers {
		for i := range e.Signers {
			if e.Signers[i].RecipientID == in.RecipientID {
				if in.Email != "" && in.Email != e.Signers[i].Email {
					// Corrected and resent: the new address gets the envelope.
					e.Signers[i].Email = in.Email
					e.Signers[i].Status = "sent"
					e.StatusChangedDateTime = nowStamp()
				}
				if in.Name != "" {
					e.Signers[i].Name = in.Name
				}
				results = append(results, map[string]any{"recipientId": in.RecipientID})
			}
		}
	}
	s.saveESign()
	jsonOut(w, 200, map[string]any{"recipientUpdateResults": results})
}

// esCombined returns the envelope's documents as one PDF: a small real
// PDF the stand-in generates from the envelope's own record (its id,
// status, each document's SHA-256 and each signer's status), so the same
// envelope state always yields the same bytes. A document knob makes the
// download fail or differ on every call, for drills (B9).
func (s *Server) esCombined(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	e, ok := s.es.Envelopes[r.PathValue("id")]
	var lines []string
	mode := ""
	if ok {
		mode = e.DocMode
		lines = append(lines, "Combined document (e-signature stand-in, not DocuSign)",
			"Envelope "+e.EnvelopeID, "Status "+e.Status+" at "+e.StatusChangedDateTime)
		for _, d := range e.Documents {
			raw, _ := base64.StdEncoding.DecodeString(d.DocumentBase64)
			lines = append(lines, fmt.Sprintf("Document %s sha256 %x", d.DocumentID, sha256.Sum256(raw)))
		}
		for _, sg := range e.Signers {
			lines = append(lines, "Signer "+sg.RecipientID+" "+sg.Status)
		}
		if mode == "unstable" {
			e.DocReads++
			lines = append(lines, fmt.Sprintf("Rendition %d", e.DocReads))
		}
	}
	s.mu.Unlock()
	switch {
	case !ok:
		esError(w, 404, "ENVELOPE_DOES_NOT_EXIST", "the envelope does not exist")
		return
	case mode == "fail":
		esError(w, 500, "UNSPECIFIED_ERROR", "the combined document could not be generated (stand-in drill)")
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	_, _ = w.Write(simplePDF(lines))
}

// simplePDF renders lines of text as a one-page PDF 1.4 with a correct
// cross-reference table.
func simplePDF(lines []string) []byte {
	var content bytes.Buffer
	content.WriteString("BT /F1 11 Tf 56 780 Td 14 TL\n")
	for _, l := range lines {
		l = strings.NewReplacer("\\", "\\\\", "(", "\\(", ")", "\\)").Replace(l)
		fmt.Fprintf(&content, "(%s) Tj T*\n", l)
	}
	content.WriteString("ET\n")
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", content.Len(), content.String()),
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offs := make([]int, len(objs))
	for i, o := range objs {
		offs[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return b.Bytes()
}

// esAdminDocument sets how the envelope's combined document downloads:
// ok, fail (an error) or unstable (different bytes every call).
func (s *Server) esAdminDocument(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	switch mode {
	case "ok", "fail", "unstable":
	default:
		esError(w, 400, "INVALID_MODE", "mode must be ok, fail or unstable")
		return
	}
	s.mu.Lock()
	e, ok := s.es.Envelopes[r.PathValue("id")]
	if ok {
		e.DocMode = mode
		if mode == "ok" {
			e.DocMode = ""
		}
		s.saveESign()
	}
	s.mu.Unlock()
	if !ok {
		esError(w, 404, "ENVELOPE_DOES_NOT_EXIST", "the envelope does not exist")
		return
	}
	jsonOut(w, 200, map[string]any{"envelopeId": e.EnvelopeID, "document": mode})
}

func (s *Server) esStats(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reads := map[string]int{}
	for k, v := range s.es.StatusReads {
		reads[k] = v
	}
	jsonOut(w, 200, map[string]any{"envelopes": len(s.es.Envelopes), "status_reads": reads, "list_reads": s.es.ListReads})
}

// esAdminStatus moves an envelope to a final or interim status, as the
// signer (or the sender, or time) would, and sends the Connect webhook
// unless webhook=none (a lost webhook, B2). status=bounced marks the
// signer's email as bounced (DocuSign: recipient "autoresponded"); the
// envelope stays sent. reason= is the signer's decline reason.
func (s *Server) esAdminStatus(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	if status == "" {
		status = r.FormValue("status")
	}
	switch status {
	case "delivered", "completed", "declined", "voided", "expired", "bounced":
	default:
		esError(w, 400, "INVALID_STATUS", "status must be delivered, completed, declined, voided, expired or bounced")
		return
	}
	s.mu.Lock()
	e, ok := s.es.Envelopes[r.PathValue("id")]
	if ok && status == "bounced" {
		for i := range e.Signers {
			e.Signers[i].Status = "autoresponded"
		}
		e.LastEvent = "recipient-autoresponded"
		s.saveESign()
	} else if ok {
		e.LastEvent = ""
		e.Status, e.StatusChangedDateTime = status, nowStamp()
		for i := range e.Signers {
			e.Signers[i].Status = map[string]string{"completed": "completed", "declined": "declined", "delivered": "delivered"}[status]
			if e.Signers[i].Status == "" {
				e.Signers[i].Status = "sent"
			}
			if status == "declined" {
				e.Signers[i].DeclinedReason = r.URL.Query().Get("reason")
			}
		}
		if status == "voided" && e.VoidedReason == "" {
			e.VoidedReason = "voided in the stand-in"
		}
		s.saveESign()
	}
	s.mu.Unlock()
	if !ok {
		esError(w, 404, "ENVELOPE_DOES_NOT_EXIST", "the envelope does not exist")
		return
	}
	mode := "normal"
	if r.URL.Query().Get("webhook") == "none" {
		mode = "none"
	}
	codes, err := s.deliver(e.EnvelopeID, mode)
	out := map[string]any{"envelopeId": e.EnvelopeID, "status": status, "webhook": mode, "delivered": codes}
	if err != nil {
		out["delivery_error"] = err.Error()
	}
	jsonOut(w, 200, out)
}

// esAdminWebhook sends the envelope's current Connect message again:
// normal, duplicate (the same bytes twice), forged (signed with another
// key) or unsigned.
func (s *Server) esAdminWebhook(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	switch mode {
	case "":
		mode = "normal"
	case "normal", "duplicate", "forged", "unsigned":
	default:
		esError(w, 400, "INVALID_MODE", "mode must be normal, duplicate, forged or unsigned")
		return
	}
	codes, err := s.deliver(r.PathValue("id"), mode)
	out := map[string]any{"envelopeId": r.PathValue("id"), "webhook": mode, "delivered": codes}
	if err != nil {
		out["delivery_error"] = err.Error()
	}
	jsonOut(w, 200, out)
}

// connectMessage is the Connect JSON (SIM) message for an envelope's
// current status. Called with s.mu held.
func (s *Server) connectMessage(e *esEnvelope) []byte {
	event := "envelope-" + e.Status
	if e.LastEvent != "" {
		event = e.LastEvent
	}
	b, _ := json.Marshal(map[string]any{
		"event": event, "apiVersion": "v2.1", "uri": "/envelopes/" + e.EnvelopeID,
		"retryCount": 0, "configurationId": 10001, "generatedDateTime": nowStamp(),
		"data": map[string]any{
			"accountId": "standin-account", "envelopeId": e.EnvelopeID,
			"envelopeSummary": map[string]any{
				"status": e.Status, "statusChangedDateTime": e.StatusChangedDateTime, "emailSubject": e.EmailSubject,
				"customFields": map[string]any{"textCustomFields": e.TextCustomFields},
				"recipients":   map[string]any{"signers": e.Signers},
			},
		},
	})
	return b
}

// ConnectSignature is the X-DocuSign-Signature-1 value for body under
// secret: base64 of HMAC-SHA256.
func ConnectSignature(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// deliver posts the Connect message and returns the status codes seen.
func (s *Server) deliver(id, mode string) ([]int, error) {
	if mode == "none" {
		return nil, nil
	}
	s.mu.Lock()
	e, ok := s.es.Envelopes[id]
	url, secret := s.connectURL, s.connectSecret
	var body []byte
	if ok {
		body = s.connectMessage(e)
	}
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no envelope %s", id)
	}
	if url == "" {
		return nil, fmt.Errorf("no Connect URL configured")
	}
	sig := ""
	switch mode {
	case "forged":
		sig = ConnectSignature("not-the-shared-key", body)
	case "unsigned":
	default:
		sig = ConnectSignature(secret, body)
	}
	times := 1
	if mode == "duplicate" {
		times = 2
	}
	client := &http.Client{Timeout: 10 * time.Second}
	var codes []int
	for i := 0; i < times; i++ {
		req, err := http.NewRequest("POST", url, bytes.NewReader(body))
		if err != nil {
			return codes, err
		}
		req.Header.Set("Content-Type", "application/json")
		if sig != "" {
			req.Header.Set("X-DocuSign-Signature-1", sig)
		}
		resp, err := client.Do(req)
		if err != nil {
			return codes, err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		codes = append(codes, resp.StatusCode)
	}
	return codes, nil
}
