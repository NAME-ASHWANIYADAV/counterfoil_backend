package docusign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/esign"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/adapters/oauth/oauthtest"
	"counterfoil/internal/core"
)

const account = "a1b2c3d4-0000-4000-8000-000000000001"

// fakeDocuSign mimics the documented userinfo answer and the envelope
// endpoints the adapter uses: create, listStatusChanges (from_date
// required; custom fields and recipients only with include), get, void,
// recipient correction and the combined document.
type fakeDocuSign struct {
	*httptest.Server
	mu       sync.Mutex
	tok      *oauthtest.Server
	envs     []map[string]any
	creates  int
	lists    []string
	pdf      []byte
	throttle bool
}

func newFake(t *testing.T) *fakeDocuSign {
	f := &fakeDocuSign{tok: oauthtest.New(t), pdf: []byte("%PDF-1.7 signed")}
	root := "/restapi/v2.1/accounts/" + account + "/envelopes"
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+f.tok.Current() {
			w.WriteHeader(401)
			_ = json.NewEncoder(w).Encode(map[string]any{"errorCode": "AUTHORIZATION_INVALID_TOKEN", "message": "The access token provided is expired, revoked or malformed."})
			return
		}
		if f.throttle {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
			_ = json.NewEncoder(w).Encode(map[string]any{"errorCode": "HOURLY_APIINVOCATION_LIMIT_EXCEEDED", "message": "limit"})
			return
		}
		p := r.URL.Path
		switch {
		case p == "/oauth/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "user-guid", "accounts": []any{
				map[string]any{"account_id": "other", "is_default": false, "base_uri": "https://na1.docusign.example"},
				map[string]any{"account_id": account, "is_default": true, "base_uri": f.URL},
			}})
		case r.Method == "POST" && p == root:
			f.creates++
			var env map[string]any
			_ = json.NewDecoder(r.Body).Decode(&env)
			env["envelopeId"] = fmt.Sprintf("env-%d", len(f.envs)+1)
			env["status"] = "sent"
			f.envs = append(f.envs, env)
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(map[string]any{"envelopeId": env["envelopeId"], "status": "sent"})
		case r.Method == "GET" && p == root:
			q := r.URL.Query()
			f.lists = append(f.lists, r.URL.RawQuery)
			if q.Get("from_date") == "" {
				w.WriteHeader(400)
				_ = json.NewEncoder(w).Encode(map[string]any{"errorCode": "INVALID_REQUEST_PARAMETER", "message": "from_date is required"})
				return
			}
			name, val, _ := strings.Cut(q.Get("custom_field"), "=")
			out := []any{}
			for _, e := range f.envs {
				if esign.CustomField(e, name) == val {
					cp := map[string]any{"envelopeId": e["envelopeId"], "status": e["status"]}
					if strings.Contains(q.Get("include"), "custom_fields") {
						cp["customFields"] = e["customFields"]
					}
					if strings.Contains(q.Get("include"), "recipients") {
						cp["recipients"] = e["recipients"]
					}
					out = append(out, cp)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"envelopes": out, "resultSetSize": fmt.Sprint(len(out))})
		case strings.HasPrefix(p, root+"/"):
			rest := strings.TrimPrefix(p, root+"/")
			id, sub, _ := strings.Cut(rest, "/")
			var env map[string]any
			for _, e := range f.envs {
				if e["envelopeId"] == id {
					env = e
				}
			}
			if env == nil {
				w.WriteHeader(404)
				_ = json.NewEncoder(w).Encode(map[string]any{"errorCode": "ENVELOPE_DOES_NOT_EXIST", "message": "no envelope"})
				return
			}
			switch {
			case r.Method == "GET" && sub == "":
				_ = json.NewEncoder(w).Encode(env)
			case r.Method == "PUT" && sub == "":
				var b map[string]any
				_ = json.NewDecoder(r.Body).Decode(&b)
				env["status"], env["voidedReason"] = b["status"], b["voidedReason"]
				_ = json.NewEncoder(w).Encode(map[string]any{"envelopeId": id})
			case r.Method == "PUT" && sub == "recipients" && r.URL.Query().Get("resend_envelope") == "true":
				var b map[string]any
				_ = json.NewDecoder(r.Body).Decode(&b)
				env["recipients"] = map[string]any{"signers": b["signers"]}
				_ = json.NewEncoder(w).Encode(map[string]any{"recipientUpdateResults": []any{}})
			case r.Method == "GET" && sub == "documents/combined":
				w.Header().Set("Content-Type", "application/pdf")
				_, _ = w.Write(f.pdf)
			default:
				w.WriteHeader(400)
			}
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

var ctx = context.Background()

func newAdapter(t *testing.T, f *fakeDocuSign, docs map[string][]byte) *Adapter {
	c, err := adapters.LoadContract(filepath.Join("..", "..", "..", "integrations", "contracts.real", "docusign.json"))
	if err != nil {
		t.Fatal(err)
	}
	ad, err := New(Config{UserInfoURL: f.URL + "/oauth/userinfo", AccountID: account}, c, f.tok.Manager(), nil,
		func(h string) ([]byte, error) {
			b, ok := docs[h]
			if !ok {
				return nil, errors.New("no document")
			}
			return b, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	return ad
}

// synthetic offer; the values are made up.
func offer(docs map[string][]byte) core.Intent {
	doc := []byte("<p>offer OFFER-59729-1</p>")
	h := core.Hash(doc)
	docs[h] = doc
	args := map[string]any{"employee_id": "59729", "offer_ref": "OFFER-59729-1", "signer_name": "Asha Verma",
		"signer_email": "asha.verma@mail.example", "document_hash": h, "template_version": "offer-v1", "subject": "Your offer"}
	return core.Intent{Key: core.IntentKey("OFFER-59729-1", "approve_send", esign.ActCreate, args), CaseID: "OFFER-59729-1",
		Action: esign.ActCreate, Args: args}
}

func TestCreateFindReadBackAndDocument(t *testing.T) {
	f := newFake(t)
	docs := map[string][]byte{}
	ad := newAdapter(t, f, docs)
	in := offer(docs)
	if _, found, err := ad.Find(ctx, in); err != nil || found {
		t.Fatalf("find before create: %v %v", found, err)
	}
	rep, err := ad.Send(ctx, in)
	if err != nil || rep.ID != "env-1" {
		t.Fatalf("send: %+v %v", rep, err)
	}
	if esign.CustomField(f.envs[0], esign.FieldRef) != core.Short(in.Key) {
		t.Fatal("the envelope does not carry our reference")
	}
	if _, found, _ := ad.Find(ctx, in); !found {
		t.Fatal("Find did not find the created envelope: a retry would send a second one")
	}
	v, err := ad.ReadBack(ctx, in, adapters.Reply{})
	if err != nil || v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Fatalf("readback = %+v %v", v, err)
	}
	last := f.lists[len(f.lists)-1]
	if !strings.Contains(last, "from_date=") || !strings.Contains(last, "include=custom_fields%2Crecipients") {
		t.Fatalf("list query %q: needs from_date and include", last)
	}
	rec, err := ad.Get(ctx, esign.ActCreate, "env-1")
	if err != nil || rec["status"] != "sent" {
		t.Fatalf("status read-back = %v %v", rec, err)
	}
	b, err := ad.Document(ctx, "env-1")
	if err != nil || core.Hash(b) != core.Hash([]byte("%PDF-1.7 signed")) {
		t.Fatalf("document = %q %v", b, err)
	}
	f.pdf = []byte("<html>not a pdf</html>")
	if _, err := ad.Document(ctx, "env-1"); err == nil {
		t.Fatal("a combined document that is not a PDF was accepted")
	}
}

func TestVoidAndCorrect(t *testing.T) {
	f := newFake(t)
	docs := map[string][]byte{}
	ad := newAdapter(t, f, docs)
	if _, err := ad.Send(ctx, offer(docs)); err != nil {
		t.Fatal(err)
	}
	void := core.Intent{Key: "void-key-0001", Action: esign.ActVoid,
		Args: map[string]any{"employee_id": "59729", "offer_ref": "OFFER-59729-1", "envelope_id": "env-1", "reason": "withdrawn"}}
	if _, err := ad.Send(ctx, void); err != nil {
		t.Fatal(err)
	}
	if v, _ := ad.ReadBack(ctx, void, adapters.Reply{}); v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Fatalf("void readback = %+v", v)
	}
	corr := core.Intent{Key: "corr-key-0001", Action: esign.ActCorrect,
		Args: map[string]any{"employee_id": "59729", "offer_ref": "OFFER-59729-1", "envelope_id": "env-1",
			"signer_name": "Asha Verma", "signer_email": "asha.v@mail.example"}}
	if _, err := ad.Send(ctx, corr); err != nil {
		t.Fatal(err)
	}
	if v, _ := ad.ReadBack(ctx, corr, adapters.Reply{}); v.State != adapters.StateApplied || v.Evidence != core.EvObserved {
		t.Fatalf("correct readback = %+v", v)
	}
}

// I2: consent withdrawn (consent_required) turns health red; nothing is sent.
func TestConsentRequiredTurnsHealthRed(t *testing.T) {
	f := newFake(t)
	docs := map[string][]byte{}
	ad := newAdapter(t, f, docs)
	f.tok.Fail("consent_required")
	if _, err := ad.Send(ctx, offer(docs)); !errors.Is(err, oauth.ErrGrantRevoked) {
		t.Fatalf("err = %v", err)
	}
	if h := ad.Health(ctx); h.OK || f.creates != 0 {
		t.Fatalf("health = %+v, creates = %d", h, f.creates)
	}
}

// I3: the hourly API limit (429) comes back as RateLimited for the queue.
func TestHourlyLimitIsRateLimited(t *testing.T) {
	f := newFake(t)
	docs := map[string][]byte{}
	ad := newAdapter(t, f, docs)
	in := offer(docs)
	if _, _, err := ad.Find(ctx, in); err != nil { // resolves the account first
		t.Fatal(err)
	}
	f.throttle = true
	_, err := ad.Send(ctx, in)
	var rl *oauth.RateLimited
	if !errors.As(err, &rl) || rl.RetryAfter.Seconds() != 60 || f.creates != 0 {
		t.Fatalf("err = %v, creates = %d", err, f.creates)
	}
}

// The account is the configured one; an unknown account sends nothing.
func TestUnknownAccountSendsNothing(t *testing.T) {
	f := newFake(t)
	docs := map[string][]byte{}
	ad := newAdapter(t, f, docs)
	ad.cfg.AccountID = "not-mine"
	if _, err := ad.Send(ctx, offer(docs)); err == nil || f.creates != 0 {
		t.Fatalf("err = %v, creates = %d", err, f.creates)
	}
}
