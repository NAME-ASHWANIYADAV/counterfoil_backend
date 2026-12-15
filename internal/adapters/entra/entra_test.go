package entra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth/oauthtest"
	"counterfoil/internal/core"
)

// fakeGraph mimics the documented Graph v1.0 user shapes: POST /users
// (201), GET /users/{id|upn}, $filter on employeeId (an advanced query:
// ConsistencyLevel: eventual), PATCH (204), DELETE (204, soft: the user
// moves to directory/deletedItems), revokeSignInSessions (200
// {"value": true}, resets signInSessionsValidFromDateTime), and the
// {"error": {"code", "message"}} error body. A filter can lag behind a
// create, as replication does.
type fakeGraph struct {
	*httptest.Server
	mu       sync.Mutex
	tok      *oauthtest.Server
	users    map[string]map[string]any // by object id
	deleted  map[string]map[string]any
	n        int
	lag      map[string]int // filter queries that miss a new user
	lagNew   int
	posts    int
	expired  map[string]bool
	clock    time.Time
	noRevoke bool // revokeSignInSessions answers 200 but changes nothing
}

func newFakeGraph(t *testing.T) *fakeGraph {
	f := &fakeGraph{tok: oauthtest.New(t), users: map[string]map[string]any{}, deleted: map[string]map[string]any{},
		lag: map[string]int{}, expired: map[string]bool{}, clock: time.Date(2026, 12, 18, 12, 30, 0, 0, time.UTC)}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func gerr(w http.ResponseWriter, code int, c, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": c, "message": msg}})
}

func (f *fakeGraph) add(emp, upn, name string, enabled bool) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	id := fmt.Sprintf("00000000-0000-0000-0000-%012d", f.n)
	f.users[id] = map[string]any{"id": id, "userPrincipalName": upn, "displayName": name, "employeeId": emp,
		"accountEnabled": enabled, "onPremisesExtensionAttributes": map[string]any{}}
	return id
}

func (f *fakeGraph) byKey(k string) map[string]any {
	if u, ok := f.users[k]; ok {
		return u
	}
	for _, u := range f.users {
		if strings.EqualFold(u["userPrincipalName"].(string), k) {
			return u
		}
	}
	return nil
}

func (f *fakeGraph) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if tok == "" || tok != f.tok.Current() || f.expired[tok] {
		gerr(w, 401, "InvalidAuthenticationToken", "Access token has expired or is not yet valid.")
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/v1.0")
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == "POST" && p == "/users":
		f.posts++
		var u map[string]any
		_ = json.NewDecoder(r.Body).Decode(&u)
		pp, _ := u["passwordProfile"].(map[string]any)
		if u["displayName"] == nil || u["mailNickname"] == nil || u["userPrincipalName"] == nil || pp == nil || pp["password"] == "" {
			gerr(w, 400, "Request_BadRequest", "missing required property")
			return
		}
		if f.byKey(u["userPrincipalName"].(string)) != nil {
			gerr(w, 400, "Request_BadRequest", "Another object with the same value for property userPrincipalName already exists.")
			return
		}
		f.n++
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", f.n)
		u["id"] = id
		delete(u, "passwordProfile")
		if u["onPremisesExtensionAttributes"] == nil {
			u["onPremisesExtensionAttributes"] = map[string]any{}
		}
		f.users[id] = u
		f.lag[id] = f.lagNew
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(u)
	case r.Method == "GET" && p == "/users":
		flt := r.URL.Query().Get("$filter")
		if r.Header.Get("ConsistencyLevel") != "eventual" {
			gerr(w, 400, "Request_UnsupportedQuery", "advanced query needs ConsistencyLevel: eventual")
			return
		}
		want := strings.TrimSuffix(strings.TrimPrefix(flt, "employeeId eq '"), "'")
		var out []any
		for id, u := range f.users {
			if u["employeeId"] == want {
				if f.lag[id] > 0 {
					f.lag[id]--
					continue
				}
				out = append(out, u)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"value": out})
	case strings.HasPrefix(p, "/directory/deletedItems/microsoft.graph.user"):
		want := strings.TrimSuffix(strings.TrimPrefix(r.URL.Query().Get("$filter"), "employeeId eq '"), "'")
		var out []any
		for _, u := range f.deleted {
			if u["employeeId"] == want {
				out = append(out, u)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"value": out})
	case strings.HasPrefix(p, "/directory/deletedItems/"):
		if u, ok := f.deleted[strings.TrimPrefix(p, "/directory/deletedItems/")]; ok {
			_ = json.NewEncoder(w).Encode(u)
			return
		}
		gerr(w, 404, "Request_ResourceNotFound", "Resource does not exist.")
	case strings.HasSuffix(p, "/revokeSignInSessions") && r.Method == "POST":
		u := f.byKey(strings.TrimSuffix(strings.TrimPrefix(p, "/users/"), "/revokeSignInSessions"))
		if u == nil {
			gerr(w, 404, "Request_ResourceNotFound", "Resource does not exist.")
			return
		}
		if !f.noRevoke {
			u["signInSessionsValidFromDateTime"] = f.clock.Format(time.RFC3339)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"@odata.context": "https://graph.microsoft.com/v1.0/$metadata#Edm.Boolean", "value": true})
	case strings.HasPrefix(p, "/users/"):
		k, _ := url.PathUnescape(strings.TrimPrefix(p, "/users/"))
		u := f.byKey(k)
		if u == nil {
			gerr(w, 404, "Request_ResourceNotFound", "Resource '"+k+"' does not exist or one of its queried reference-property objects are not present.")
			return
		}
		switch r.Method {
		case "GET":
			_ = json.NewEncoder(w).Encode(u)
		case "PATCH":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			for bk, bv := range body {
				if bk == "onPremisesExtensionAttributes" {
					ext := u["onPremisesExtensionAttributes"].(map[string]any)
					for ek, ev := range bv.(map[string]any) {
						ext[ek] = ev
					}
					continue
				}
				u[bk] = bv
			}
			w.WriteHeader(204)
		case "DELETE":
			delete(f.users, u["id"].(string))
			f.deleted[u["id"].(string)] = u
			w.WriteHeader(204)
		}
	default:
		gerr(w, 400, "BadRequest", "no route "+p)
	}
}

func contract(t *testing.T) adapters.Contract {
	t.Helper()
	c, err := adapters.LoadContract(filepath.Join("..", "..", "..", "integrations", "contracts.real", "entra.json"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newAdapter(t *testing.T, f *fakeGraph) *Adapter {
	a, err := New(Config{Base: f.URL + "/v1.0", Domain: "cfoil.example", Now: func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.clock
	}}, contract(t), f.tok.Manager(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func in(key, action string, args map[string]any) core.Intent {
	return core.Intent{Key: key, Action: action, Args: args}
}

var ctx = context.Background()

func createArgs() map[string]any {
	return map[string]any{"employee_id": "71002", "email": "asha.personal@gmail.example", "name": "Asha Verma", "enabled": false}
}

// S11 and A8: the UPN comes from the naming rule, never a personal
// address; a UPN held by another employeeId takes the next suffix.
func TestCreateUsesNamingRuleAndNextSuffix(t *testing.T) {
	f := newFakeGraph(t)
	f.add("50001", "asha.verma@cfoil.example", "Asha Verma", true) // a different person, same name
	a := newAdapter(t, f)
	i := in("k1aaaaaaaaaaaaaa0001", ActCreate, createArgs())
	if _, found, err := a.Find(ctx, i); err != nil || found {
		t.Fatalf("find: %v %v", found, err)
	}
	r, err := a.Send(ctx, i)
	if err != nil || r.Status != 201 {
		t.Fatalf("send %+v %v", r, err)
	}
	u := f.users[r.ID]
	if u["userPrincipalName"] != "asha.verma2@cfoil.example" || u["employeeId"] != "71002" || u["accountEnabled"] != false {
		t.Fatalf("created %v", u)
	}
	if ext := u["onPremisesExtensionAttributes"].(map[string]any); ext["extensionAttribute15"] != "cfoil:"+core.Short(i.Key) {
		t.Fatalf("ref attribute %v", ext)
	}
	if b, _ := json.Marshal(r); strings.Contains(string(b), "password") {
		t.Fatalf("reply carries the password: %s", b)
	}
	v, _ := a.ReadBack(ctx, i, r)
	if v.State != adapters.StateApplied || v.Evidence != core.EvAttributed || v.ExternalRef != r.ID {
		t.Fatalf("read-back %+v", v)
	}
}

// A8: the UPN is held by the same employeeId: our earlier create. Nothing
// is posted, and Find reports it.
func TestCreateSameEmployeeIDIsOurs(t *testing.T) {
	f := newFakeGraph(t)
	id := f.add("71002", "asha.verma@cfoil.example", "Asha Verma", false)
	f.lagNew = 0
	a := newAdapter(t, f)
	i := in("k1aaaaaaaaaaaaaa0001", ActCreate, createArgs())
	rec, found, err := a.Find(ctx, i)
	if err != nil || !found || rec["id"] != id {
		t.Fatalf("find %v %v %v", rec, found, err)
	}
	f.lag[id] = 10 // the filter misses it: Send still must not create a second
	r, err := a.Send(ctx, i)
	if err != nil || r.ID != id || f.posts != 0 {
		t.Fatalf("send %+v %v posts %d", r, err, f.posts)
	}
}

// A work address in the tenant's domain is the preferred UPN.
func TestCreatePrefersTenantWorkAddress(t *testing.T) {
	f := newFakeGraph(t)
	a := newAdapter(t, f)
	args := createArgs()
	args["email"] = "asha.v@cfoil.example"
	r, err := a.Send(ctx, in("k1aaaaaaaaaaaaaa0002", ActCreate, args))
	if err != nil || f.users[r.ID]["userPrincipalName"] != "asha.v@cfoil.example" {
		t.Fatalf("send %+v %v", r, err)
	}
}

// I6: replication lag. A read-back with the new object's id reads it at
// once; without it, the filter says nothing yet.
func TestReplicationLagReadsByID(t *testing.T) {
	f := newFakeGraph(t)
	f.lagNew = 5
	a := newAdapter(t, f)
	i := in("k1aaaaaaaaaaaaaa0001", ActCreate, createArgs())
	r, _ := a.Send(ctx, i)
	if v, _ := a.ReadBack(ctx, i, r); v.State != adapters.StateApplied {
		t.Fatalf("by id: %+v", v)
	}
	if v, _ := a.ReadBack(ctx, i, adapters.Reply{}); v.State != adapters.StateNotApplied {
		t.Fatalf("by filter in lag: %+v", v)
	}
}

func TestTwoAccountsWithOurEmployeeIDConflict(t *testing.T) {
	f := newFakeGraph(t)
	f.add("71002", "a@cfoil.example", "A", true)
	f.add("71002", "b@cfoil.example", "B", true)
	a := newAdapter(t, f)
	if _, _, err := a.Find(ctx, in("k1aaaaaaaaaaaaaa0001", ActCreate, createArgs())); !errors.Is(err, adapters.ErrConflict) {
		t.Fatalf("find: %v", err)
	}
}

func TestDisableEnableAndAlias(t *testing.T) {
	f := newFakeGraph(t)
	id := f.add("1042", "riya.sharma@cfoil.example", "Riya Sharma", true)
	a := newAdapter(t, f)
	args := map[string]any{"employee_id": "1042", "email": "riya.sharma@cfoil.example"}
	for _, act := range []string{ActDisableAlias, ActEnable, ActDisable} {
		i := in("k-"+act+"-aaaaaaaaaaaa", act, args)
		if v, _ := a.ReadBack(ctx, i, adapters.Reply{}); v.State == adapters.StateApplied && v.Evidence == core.EvAttributed {
			t.Fatalf("%s attributed before the send: %+v", act, v)
		}
		r, err := a.Send(ctx, i)
		if err != nil || r.Status != 204 {
			t.Fatalf("%s send %+v %v", act, r, err)
		}
		want := act == ActEnable
		if f.users[id]["accountEnabled"] != want {
			t.Fatalf("%s: accountEnabled %v", act, f.users[id]["accountEnabled"])
		}
		if v, _ := a.ReadBack(ctx, i, r); v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
			t.Fatalf("%s read-back %+v", act, v)
		}
	}
}

// The revoke's read-back binds to this intent's reference and time: the
// sessions-valid-from time must not be older than our send. An earlier
// revoke (a rehire's previous exit), or one answered 200 that changed
// nothing, is not evidence.
func TestSessionRevokeAttributedToThisIntent(t *testing.T) {
	f := newFakeGraph(t)
	f.add("1042", "riya.sharma@cfoil.example", "Riya Sharma", true)
	a := newAdapter(t, f)
	args := map[string]any{"employee_id": "1042", "email": "riya.sharma@cfoil.example"}
	old := in("k-old-revoke-aaaaaaaa", ActRevoke, args)
	r, err := a.Send(ctx, old)
	if err != nil || r.Status != 200 {
		t.Fatalf("revoke %+v %v", r, err)
	}
	if v, _ := a.ReadBack(ctx, old, r); v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Fatalf("revoke read-back %+v", v)
	}
	// Re-enabled, then a new exit: its revoke never lands.
	if _, err := a.Send(ctx, in("k-enable-aaaaaaaaaaa", ActEnable, args)); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(48 * time.Hour)
	nw := in("k-new-revoke-aaaaaaaa", ActRevoke, args)
	if v, _ := a.ReadBack(ctx, nw, adapters.Reply{}); v.State == adapters.StateApplied {
		t.Fatalf("an old revoke satisfied the new one: %+v", v)
	}
	f.noRevoke = true
	r, _ = a.Send(ctx, nw)
	if v, _ := a.ReadBack(ctx, nw, r); v.State == adapters.StateApplied {
		t.Fatalf("a revoke that changed nothing was applied: %+v", v)
	}
	f.noRevoke = false
	r, _ = a.Send(ctx, nw)
	if v, _ := a.ReadBack(ctx, nw, r); v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Fatalf("new revoke read-back %+v", v)
	}
}

func TestDeleteIsSoftAndAttributed(t *testing.T) {
	f := newFakeGraph(t)
	id := f.add("71002", "asha.verma@cfoil.example", "Asha Verma", false)
	a := newAdapter(t, f)
	i := in("k-delete-aaaaaaaaaaa", ActDelete, map[string]any{"employee_id": "71002", "email": ""})
	r, err := a.Send(ctx, i)
	if err != nil || r.Status != 204 || f.deleted[id] == nil {
		t.Fatalf("delete %+v %v", r, err)
	}
	for _, rep := range []adapters.Reply{r, {}} {
		if v, _ := a.ReadBack(ctx, i, rep); v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
			t.Fatalf("read-back (reply id %q) %+v", rep.ID, v)
		}
	}
}

// I1: an expired token mid-run is refreshed once and the call repeated.
func TestExpiredTokenRefreshedOnce(t *testing.T) {
	f := newFakeGraph(t)
	f.add("1042", "riya.sharma@cfoil.example", "Riya Sharma", true)
	a := newAdapter(t, f)
	args := map[string]any{"employee_id": "1042", "email": "riya.sharma@cfoil.example"}
	_, _, _ = a.Find(ctx, in("k-disable-aaaaaaaaaa", ActDisable, args))
	f.mu.Lock()
	f.expired[f.tok.Current()] = true
	f.mu.Unlock()
	if r, err := a.Send(ctx, in("k-disable-aaaaaaaaaa", ActDisable, args)); err != nil || r.Status != 204 {
		t.Fatalf("send after expiry %+v %v", r, err)
	}
	if f.tok.Calls != 2 {
		t.Fatalf("token grants %d", f.tok.Calls)
	}
}

func TestRevokedGrantHealthRed(t *testing.T) {
	f := newFakeGraph(t)
	f.tok.Fail("invalid_grant")
	a := newAdapter(t, f)
	_, err := a.Send(ctx, in("k-disable-aaaaaaaaaa", ActDisable, map[string]any{"employee_id": "1042"}))
	if err == nil {
		t.Fatal("sent with a revoked grant")
	}
	if h := a.Health(ctx); h.OK || h.Mode != adapters.ModeReal || !strings.Contains(h.Detail, "invalid_grant") {
		t.Fatalf("health %+v", h)
	}
}

func TestUPNLocalPart(t *testing.T) {
	for name, want := range map[string]string{"Asha Verma": "asha.verma", "  Ravi  K. Iyer ": "ravi.k.iyer", "José Núñez": "jos.nez", "O'Brien": "obrien", "李": ""} {
		if got := localPart(name); got != want {
			t.Errorf("localPart(%q) = %q, want %q", name, got, want)
		}
	}
}

// Get reads one account by UPN for the investigation and router reads,
// with the stand-in's status word; a missing account is ErrNotFound.
func TestGetReadsOneAccount(t *testing.T) {
	f := newFakeGraph(t)
	f.add("50001", "asha.verma@cfoil.example", "Asha Verma", false)
	a := newAdapter(t, f)
	rec, err := a.Get(ctx, ActDisable, "asha.verma@cfoil.example")
	if err != nil || rec["status"] != "disabled" || rec["employee_id"] != "50001" {
		t.Fatalf("get = %v %v", rec, err)
	}
	if _, err := a.Get(ctx, ActDisable, "nobody@cfoil.example"); !errors.Is(err, adapters.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}
