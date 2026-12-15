package zoho_desk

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
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/adapters/oauth/oauthtest"
	"counterfoil/internal/core"
)

// fakeDesk mimics the documented Zoho Desk v1 shapes: tickets under
// /api/v1/tickets, an orgId header, "Zoho-oauthtoken" authorization,
// {"errorCode","message"} error bodies, search answering 204 when nothing
// matches, and a search index that can lag behind creates.
type fakeDesk struct {
	*httptest.Server
	mu        sync.Mutex
	tok       *oauthtest.Server
	tickets   map[string]map[string]any
	order     []string
	comments  map[string][]string
	nextID    int
	indexLag  int  // searches that miss a new ticket before it is indexed
	noCF      bool // the plan ignores custom fields
	throttle  int  // answer this many requests with 429
	retryAft  string
	expired   map[string]bool // tokens the server treats as expired
	calls     int
	searchMis map[string]int
	lastAuth  string
	// defaultChannel is the channel a ticket gets when the create names
	// none (the portal's own default, not necessarily "API").
	defaultChannel string
	// searchNoCF: search results leave out the custom fields (a ticket
	// read by id still has them).
	searchNoCF bool
}

func newFakeDesk(t *testing.T) *fakeDesk {
	f := &fakeDesk{tok: oauthtest.New(t), tickets: map[string]map[string]any{}, comments: map[string][]string{},
		expired: map[string]bool{}, searchMis: map[string]int{}, nextID: 1000}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func zerr(w http.ResponseWriter, code int, ec, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"errorCode": ec, "message": msg})
}

func (f *fakeDesk) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastAuth = r.Header.Get("Authorization")
	if f.throttle > 0 {
		f.throttle--
		w.Header().Set("Retry-After", f.retryAft)
		zerr(w, 429, "TOO_MANY_REQUESTS", "too many requests")
		return
	}
	tok := strings.TrimPrefix(f.lastAuth, "Zoho-oauthtoken ")
	if tok == f.lastAuth || tok == "" || tok != f.tok.Current() || f.expired[tok] {
		zerr(w, 401, "INVALID_OAUTH", "The OAuth Token you provided is invalid.")
		return
	}
	if r.Header.Get("orgId") != "org-1" {
		zerr(w, 400, "OAUTH_ORG_MISMATCH", "orgId mismatch")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/tickets")
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == "POST" && path == "":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["subject"] == nil || body["departmentId"] != "dep-1" {
			zerr(w, 422, "INVALID_DATA", "subject and departmentId are required")
			return
		}
		f.nextID++
		id := fmt.Sprint(f.nextID)
		body["id"] = id
		body["status"] = "Open"
		body["createdBy"] = "api-user-1" // the API user the token belongs to
		if body["channel"] == nil {
			body["channel"] = "API"
			if f.defaultChannel != "" {
				body["channel"] = f.defaultChannel
			}
		}
		if body["contactId"] == nil && body["contact"] == nil {
			zerr(w, 422, "INVALID_DATA", "contactId or contact is required")
			return
		}
		if c, _ := body["contact"].(map[string]any); c != nil {
			if c["email"] == "it-desk@example.test" {
				body["contactId"] = "contact-1"
			} else {
				body["contactId"] = "contact-" + id
			}
			delete(body, "contact")
		}
		if f.noCF {
			delete(body, "cf")
		}
		f.tickets[id] = body
		f.order = append(f.order, id)
		f.searchMis[id] = f.indexLag
		_ = json.NewEncoder(w).Encode(body)
	case r.Method == "GET" && path == "/search":
		q := r.URL.Query()
		var out []map[string]any
		for _, id := range f.order {
			tk := f.tickets[id]
			match := false
			if cf := q.Get("customField1"); cf != "" {
				name, val, _ := strings.Cut(cf, ":")
				m, _ := tk["cf"].(map[string]any)
				match = m != nil && m[name] == val
			}
			if s := q.Get("subject"); s != "" {
				match = strings.Contains(tk["subject"].(string), strings.Trim(s, "*"))
			}
			if !match {
				continue
			}
			if f.searchMis[id] > 0 {
				f.searchMis[id]--
				continue
			}
			if f.searchNoCF {
				short := map[string]any{}
				for k, v := range tk {
					if k != "cf" {
						short[k] = v
					}
				}
				tk = short
			}
			out = append(out, tk)
		}
		if len(out) == 0 {
			w.WriteHeader(204)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": out, "count": len(out)})
	case strings.HasSuffix(path, "/comments") && r.Method == "POST":
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/comments")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.comments[id] = append(f.comments[id], fmt.Sprint(body["content"]))
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "c1"})
	case r.Method == "GET" || r.Method == "PATCH":
		id := strings.TrimPrefix(path, "/")
		tk, ok := f.tickets[id]
		if !ok {
			zerr(w, 404, "URL_NOT_FOUND", "The requested resource does not exist")
			return
		}
		if r.Method == "PATCH" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			for k, v := range body {
				if k == "cf" {
					if f.noCF {
						continue
					}
					m, _ := tk["cf"].(map[string]any)
					if m == nil {
						m = map[string]any{}
					}
					for ck, cv := range v.(map[string]any) {
						m[ck] = cv
					}
					tk["cf"] = m
					continue
				}
				tk[k] = v
			}
		}
		_ = json.NewEncoder(w).Encode(tk)
	default:
		zerr(w, 404, "URL_NOT_FOUND", "no route")
	}
}

func contract(t *testing.T) adapters.Contract {
	t.Helper()
	c, err := adapters.LoadContract(filepath.Join("..", "..", "..", "integrations", "contracts.real", "zoho_desk.json"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newAdapter(t *testing.T, f *fakeDesk, mutate func(*Config)) *Adapter {
	cfg := Config{Base: f.URL, OrgID: "org-1", DepartmentID: "dep-1", ContactEmail: "it-desk@example.test",
		ContactID: "contact-1", APIUserID: "api-user-1", RefKey: []byte("test-ref-key")}
	if mutate != nil {
		mutate(&cfg)
	}
	a, err := New(cfg, contract(t), f.tok.Manager(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func intent(key, action string, args map[string]any) core.Intent {
	return core.Intent{Key: key, CaseID: "JOIN-1", StepID: "it_ticket", Action: action, Args: args}
}

var createArgs = map[string]any{"employee_id": "71002", "type": "laptop_provision", "name": "Asha Verma", "due": "2026-12-20", "asset": "MacBook Air"}

const key1 = "aaaaaaaaaaaaaaaa1111111111111111"

func TestContractDeclaresLagAndCredits(t *testing.T) {
	c := contract(t)
	if c.Mode != adapters.ModeReal || c.Adapter != "zoho_desk" {
		t.Fatalf("contract %s/%s", c.Adapter, c.Mode)
	}
	s, _ := c.Spec(ActCreate)
	if s.Idempotency != adapters.IdemSearchBeforeCreate || s.LagSeconds <= 0 || s.Params["daily_api_credits"] == "" {
		t.Fatalf("create spec %+v", s)
	}
}

func TestCreateThenFindAndReadBack(t *testing.T) {
	f := newFakeDesk(t)
	a := newAdapter(t, f, nil)
	in := intent(key1, ActCreate, createArgs)
	ctx := context.Background()
	if _, found, err := a.Find(ctx, in); err != nil || found {
		t.Fatalf("find before create: %v %v", found, err)
	}
	r, err := a.Send(ctx, in)
	if err != nil || r.Status != 200 || r.ID == "" {
		t.Fatalf("send: %+v %v", r, err)
	}
	tk := f.tickets[r.ID]
	if cf := tk["cf"].(map[string]any); cf["cf_counterfoil_ref"] != a.Ref(in) {
		t.Fatalf("ticket cf = %v", tk["cf"])
	}
	if !strings.Contains(tk["subject"].(string), "cfoil-"+a.Ref(in)) || !strings.HasPrefix(fmt.Sprint(tk["dueDate"]), "2026-12-20") {
		t.Fatalf("ticket = %v", tk)
	}
	if !strings.Contains(fmt.Sprint(tk["description"]), "MacBook Air") {
		t.Fatalf("description drops a field: %v", tk["description"])
	}
	v, err := a.ReadBack(ctx, in, r)
	if err != nil || v.State != adapters.StateApplied || v.Evidence != core.EvAttributed || v.ExternalRef != r.ID {
		t.Fatalf("read-back %+v %v", v, err)
	}
	rec, found, err := a.Find(ctx, in)
	if err != nil || !found || rec["id"] != r.ID {
		t.Fatalf("find after create: %v %v %v", rec, found, err)
	}
	if !strings.HasPrefix(f.lastAuth, "Zoho-oauthtoken ") {
		t.Fatalf("auth header scheme %q", f.lastAuth)
	}
}

// I6: the search index lags. Read by the ticket's id first; without one,
// the search says nothing yet and the kernel waits out lag_seconds.
func TestSearchLagReadsByIDFirst(t *testing.T) {
	f := newFakeDesk(t)
	f.indexLag = 5
	a := newAdapter(t, f, nil)
	in := intent(key1, ActCreate, createArgs)
	r, err := a.Send(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := a.ReadBack(context.Background(), in, r); v.State != adapters.StateApplied {
		t.Fatalf("read by id: %+v", v)
	}
	if v, _ := a.ReadBack(context.Background(), in, adapters.Reply{}); v.State != adapters.StateNotApplied {
		t.Fatalf("search during lag: %+v", v)
	}
}

// The free plan may drop custom fields: the subject tag still finds ours.
func TestSubjectTagFallback(t *testing.T) {
	f := newFakeDesk(t)
	f.noCF = true
	a := newAdapter(t, f, func(c *Config) { c.RefMode = RefSubjectTag })
	in := intent(key1, ActCreate, createArgs)
	r, err := a.Send(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := a.ReadBack(context.Background(), in, r); v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Fatalf("read-back by tag: %+v", v)
	}
	if _, found, err := a.Find(context.Background(), in); !found || err != nil {
		t.Fatalf("find by tag: %v %v", found, err)
	}
}

// I7: two tickets carry our reference: nothing is sent, a person decides.
func TestTwoTicketsWithOurRef(t *testing.T) {
	f := newFakeDesk(t)
	a := newAdapter(t, f, nil)
	in := intent(key1, ActCreate, createArgs)
	_, _ = a.Send(context.Background(), in)
	_, _ = a.Send(context.Background(), in)
	if _, _, err := a.Find(context.Background(), in); !errors.Is(err, adapters.ErrConflict) {
		t.Fatalf("find with two: %v", err)
	}
	if v, _ := a.ReadBack(context.Background(), in, adapters.Reply{}); v.State != adapters.StateUnknown {
		t.Fatalf("read-back with two: %+v", v)
	}
}

// I1: the access token expires mid-run: refreshed once, the call repeated.
func TestExpiredTokenRefreshedOnce(t *testing.T) {
	f := newFakeDesk(t)
	a := newAdapter(t, f, nil)
	in := intent(key1, ActCreate, createArgs)
	if _, _, err := a.Find(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.expired[f.tok.Current()] = true
	f.mu.Unlock()
	if r, err := a.Send(context.Background(), in); err != nil || r.Status != 200 {
		t.Fatalf("send after expiry: %+v %v", r, err)
	}
	if f.tok.Calls != 2 {
		t.Fatalf("token grants = %d, want 2", f.tok.Calls)
	}
}

// I2: the refresh token is revoked: health is red, nothing is sent.
func TestRevokedRefreshTokenHealthRed(t *testing.T) {
	f := newFakeDesk(t)
	f.tok.Fail("invalid_code")
	a := newAdapter(t, f, nil)
	if _, err := a.Send(context.Background(), intent(key1, ActCreate, createArgs)); !errors.Is(err, oauth.ErrGrantRevoked) {
		t.Fatalf("send: %v", err)
	}
	if h := a.Health(context.Background()); h.OK || !strings.Contains(h.Detail, "invalid_code") || h.Mode != adapters.ModeReal {
		t.Fatalf("health %+v", h)
	}
	if f.calls != 0 {
		t.Fatalf("desk calls = %d", f.calls)
	}
}

// I3: a 429 with a short Retry-After is waited out; a long one is
// returned as RateLimited and nothing more is sent.
func TestThrottled(t *testing.T) {
	f := newFakeDesk(t)
	a := newAdapter(t, f, nil)
	in := intent(key1, ActCreate, createArgs)
	f.throttle, f.retryAft = 1, "0"
	if r, err := a.Send(context.Background(), in); err != nil || r.Status != 200 {
		t.Fatalf("short: %+v %v", r, err)
	}
	f.throttle, f.retryAft = 2, "3600"
	_, err := a.Send(context.Background(), intent("bbbbbbbbbbbbbbbb2222", ActCreate, createArgs))
	var rl *oauth.RateLimited
	if !errors.As(err, &rl) || rl.RetryAfter != time.Hour {
		t.Fatalf("long: %v", err)
	}
}

// I3: the daily credits meter stops calls once the declared credits are
// used, and shows on health.
func TestCreditsMeter(t *testing.T) {
	f := newFakeDesk(t)
	a := newAdapter(t, f, func(c *Config) { c.DailyCredits = 2 })
	in := intent(key1, ActCreate, createArgs)
	_, _, _ = a.Find(context.Background(), in)
	_, _ = a.Send(context.Background(), in)
	before := f.calls
	_, err := a.Send(context.Background(), in)
	var rl *oauth.RateLimited
	if !errors.As(err, &rl) || f.calls != before {
		t.Fatalf("over credits: %v, calls %d -> %d", err, before, f.calls)
	}
	used, limit := a.Credits()
	if used != 2 || limit != 2 {
		t.Fatalf("credits %d/%d", used, limit)
	}
	if h := a.Health(context.Background()); h.OK || !strings.Contains(h.Detail, "credits") {
		t.Fatalf("health %+v", h)
	}
}

func TestUpdateAndCancelCarryOurRef(t *testing.T) {
	f := newFakeDesk(t)
	a := newAdapter(t, f, nil)
	r, _ := a.Send(context.Background(), intent(key1, ActCreate, createArgs))
	up := intent("cccccccccccccccc3333", ActUpdate, map[string]any{"employee_id": "71002", "ticket_id": r.ID, "due": "2026-12-24", "priority": "urgent"})
	if v, _ := a.ReadBack(context.Background(), up, adapters.Reply{}); v.State == adapters.StateApplied {
		t.Fatalf("applied before the update: %+v", v)
	}
	if _, found, _ := a.Find(context.Background(), up); found {
		t.Fatal("found before the update")
	}
	if _, err := a.Send(context.Background(), up); err != nil {
		t.Fatal(err)
	}
	tk := f.tickets[r.ID]
	if !strings.HasPrefix(fmt.Sprint(tk["dueDate"]), "2026-12-24") || tk["priority"] != "High" {
		t.Fatalf("after update %v", tk)
	}
	if v, _ := a.ReadBack(context.Background(), up, adapters.Reply{}); v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Fatalf("update read-back %+v", v)
	}
	cn := intent("dddddddddddddddd4444", ActCancel, map[string]any{"employee_id": "71002", "ticket_id": r.ID, "status": "closed", "note": "closed: the candidate withdrew"})
	if _, err := a.Send(context.Background(), cn); err != nil {
		t.Fatal(err)
	}
	if tk["status"] != "Closed" || len(f.comments[r.ID]) != 1 || !strings.Contains(f.comments[r.ID][0], "withdrew") {
		t.Fatalf("after cancel %v %v", tk, f.comments)
	}
	if v, _ := a.ReadBack(context.Background(), cn, adapters.Reply{}); v.State != adapters.StateApplied {
		t.Fatalf("cancel read-back %+v", v)
	}
	// I8: a person reopens it in Zoho: the target wins and says so.
	tk["status"] = "Open"
	if v, _ := a.ReadBack(context.Background(), cn, adapters.Reply{}); v.State != adapters.StateNotApplied || !strings.Contains(v.Note, "Open") {
		t.Fatalf("reopened read-back %+v", v)
	}
}

// Zoho's error body reaches the caller; the token never does.
func TestErrorsCarryNoToken(t *testing.T) {
	f := newFakeDesk(t)
	a := newAdapter(t, f, func(c *Config) { c.DepartmentID = "wrong" })
	r, err := a.Send(context.Background(), intent(key1, ActCreate, createArgs))
	if err != nil || r.Status != 422 || !strings.Contains(fmt.Sprint(r.Body), "INVALID_DATA") {
		t.Fatalf("send %+v %v", r, err)
	}
	if b, _ := json.Marshal(r); strings.Contains(string(b), "tok-") {
		t.Fatalf("reply carries the token: %s", b)
	}
	if _, err := a.ReadBack(context.Background(), intent(key1, ActUpdate, map[string]any{"ticket_id": "nope"}), adapters.Reply{}); err != nil && strings.Contains(err.Error(), "tok-") {
		t.Fatalf("error carries the token: %v", err)
	}
}

// spoof inserts a ticket someone else raised (by mail or the portal),
// whose subject carries our tag.
func (f *fakeDesk) spoof(subject, contactID, creator string, cf map[string]any) {
	f.spoofVia(subject, contactID, creator, "Email", cf)
}

func (f *fakeDesk) spoofVia(subject, contactID, creator, channel string, cf map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	id := fmt.Sprint(f.nextID)
	tk := map[string]any{"id": id, "subject": subject, "departmentId": "dep-1", "contactId": contactID,
		"createdBy": creator, "channel": channel, "status": "Open", "dueDate": "2026-12-20T12:30:00.000Z"}
	if creator == "" {
		delete(tk, "createdBy")
	}
	if channel == "" {
		delete(tk, "channel")
	}
	if cf != nil {
		tk["cf"] = cf
	}
	f.tickets[id] = tk
	f.order = append(f.order, id)
}

// Anyone who can raise a ticket can copy our subject tag: in custom-field
// mode only the custom field counts, and in subject-tag mode only a
// ticket Counterfoil raised (our contact, department and API user).
func TestSpoofedSubjectIsNotOurs(t *testing.T) {
	for _, mode := range []string{RefCustomField, RefSubjectTag} {
		f := newFakeDesk(t)
		a := newAdapter(t, f, func(c *Config) { c.RefMode = mode })
		in := intent(key1, ActCreate, createArgs)
		subj := "laptop_provision: Asha Verma (71002) [cfoil-" + a.Ref(in) + "]"
		f.spoof(subj, "contact-77", "portal-user", nil)
		f.spoof(subj, "contact-1", "agent-5", nil) // our contact's address spoofed by mail
		if _, found, err := a.Find(context.Background(), in); found || err != nil {
			t.Fatalf("%s: a spoofed ticket was taken as ours: %v %v", mode, found, err)
		}
		if v, _ := a.ReadBack(context.Background(), in, adapters.Reply{}); v.State != adapters.StateNotApplied {
			t.Fatalf("%s: read-back on a spoofed ticket: %+v", mode, v)
		}
	}
}

// The tag is a keyed MAC of the intent key, not its public prefix: it
// cannot be computed from a receipt, and another key gives another tag.
func TestRefIsKeyed(t *testing.T) {
	f := newFakeDesk(t)
	a := newAdapter(t, f, nil)
	b := newAdapter(t, f, func(c *Config) { c.RefKey = []byte("another-key") })
	in := intent(key1, ActCreate, createArgs)
	if a.Ref(in) == core.Short(key1) || a.Ref(in) == b.Ref(in) || len(a.Ref(in)) != 16 {
		t.Fatalf("refs %q %q (short %q)", a.Ref(in), b.Ref(in), core.Short(key1))
	}
	if _, err := New(Config{Base: f.URL, OrgID: "o", DepartmentID: "d"}, contract(t), f.tok.Manager(), nil); err == nil {
		t.Fatal("built without a reference key")
	}
	if _, err := New(Config{Base: f.URL, OrgID: "o", DepartmentID: "d", RefKey: []byte("k"), RefMode: RefSubjectTag}, contract(t), f.tok.Manager(), nil); err == nil {
		t.Fatal("subject-tag mode built without our contact id")
	}
}

// Subject-tag mode fails closed: it needs our API user's id to start, and
// a tagged ticket whose creator or channel is missing, or not ours, is
// not matched.
func TestSubjectTagFailsClosed(t *testing.T) {
	f := newFakeDesk(t)
	if _, err := New(Config{Base: f.URL, OrgID: "o", DepartmentID: "d", RefKey: []byte("k"), RefMode: RefSubjectTag, ContactID: "contact-1"}, contract(t), f.tok.Manager(), nil); err == nil {
		t.Fatal("subject-tag mode built without our API user id")
	}
	a := newAdapter(t, f, func(c *Config) { c.RefMode = RefSubjectTag })
	in := intent(key1, ActCreate, createArgs)
	subj := "laptop_provision: Asha Verma (71002) [cfoil-" + a.Ref(in) + "]"
	f.spoofVia(subj, "contact-1", "", "API", nil)           // creator missing
	f.spoofVia(subj, "contact-1", "api-user-1", "", nil)    // channel missing
	f.spoofVia(subj, "contact-1", "api-user-1", "Web", nil) // not through the API
	if _, found, err := a.Find(context.Background(), in); found || err != nil {
		t.Fatalf("matched a ticket with no readable creator or channel: %v %v", found, err)
	}
}

// Subject-tag mode matches our ticket by its channel, so the create names
// that channel: a portal whose default channel for new tickets is another
// one must not hide our own ticket from Find (a second ticket would be
// raised on the retry).
func TestSubjectTagCreateNamesItsChannel(t *testing.T) {
	f := newFakeDesk(t)
	f.noCF = true
	f.defaultChannel = "Email"
	a := newAdapter(t, f, func(c *Config) { c.RefMode = RefSubjectTag })
	in := intent(key1, ActCreate, createArgs)
	if _, err := a.Send(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if _, found, err := a.Find(context.Background(), in); !found || err != nil {
		t.Fatalf("find after our own create: %v %v", found, err)
	}
}

// A search hit that does not show its custom fields is read by id before
// it is judged: our own ticket is never missed for want of its cf in the
// search answer, and a ticket read without our reference is still not ours.
func TestSearchHitWithoutCustomFieldsIsReadByID(t *testing.T) {
	f := newFakeDesk(t)
	f.searchNoCF = true
	a := newAdapter(t, f, nil)
	in := intent(key1, ActCreate, createArgs)
	if _, err := a.Send(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if _, found, err := a.Find(context.Background(), in); !found || err != nil {
		t.Fatalf("find after our own create: %v %v", found, err)
	}
	if v, _ := a.ReadBack(context.Background(), in, adapters.Reply{}); v.State != adapters.StateApplied {
		t.Fatalf("read-back by search: %+v", v)
	}
}
