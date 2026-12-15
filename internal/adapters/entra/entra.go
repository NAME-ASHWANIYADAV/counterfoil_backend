// Package entra is the directory adapter for Microsoft Entra ID, through
// Microsoft Graph v1.0 with an app-only token (client credentials), built
// from Microsoft's public documentation only:
//
//   - POST /users (201) creates an account; GET /users/{id | upn} reads one;
//     GET /users?$filter=employeeId eq '…' finds one by employee id (an
//     advanced query: ConsistencyLevel: eventual, $count=true);
//   - PATCH /users/{id} (204) enables or disables it;
//   - DELETE /users/{id} (204) is a soft delete: the user moves to
//     /directory/deletedItems;
//   - POST /users/{id}/revokeSignInSessions (200 {"value": true}) resets
//     signInSessionsValidFromDateTime to the time of the revoke.
//
// Identity: employeeId is the natural key. The UPN comes from the naming
// rule (first.last@<tenant domain>; a work address already in the tenant's
// domain is preferred), never from a personal address (S11). A UPN held by
// the same employeeId is our earlier create; by a different one, the next
// suffix (first.last2@…) is tried (A8).
//
// Attribution: each write also sets onPremisesExtensionAttributes
// extensionAttribute15 to "cfoil:<ref>" in the same request, so a
// read-back sees our reference on the account. A revoke cannot carry a
// reference itself: after it, extensionAttribute14 is set to
// "cfoil:<ref>@<time sent>", and the read-back counts it only when
// signInSessionsValidFromDateTime is not older than that time, so neither
// an earlier revoke nor a 200 that changed nothing is taken as this
// intent's effect. Enabling an account clears extensionAttribute14.
package entra

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/core"
)

// Actions this adapter serves.
const (
	ActCreate       = "directory.account.create"
	ActEnable       = "directory.account.enable"
	ActDisable      = "directory.account.disable"
	ActDisableAlias = "directory.disable"
	ActDelete       = "directory.account.delete"
	ActRevoke       = "directory.sessions.revoke"
)

// clockSkew is how far Graph's clock may lag ours when a revoke's time is
// compared with the time we sent it.
const clockSkew = 2 * time.Minute

const userSelect = "id,userPrincipalName,displayName,accountEnabled,employeeId,signInSessionsValidFromDateTime,onPremisesExtensionAttributes"

// Config is one tenant.
type Config struct {
	Base      string // https://graph.microsoft.com/v1.0
	Domain    string // the verified domain UPNs are made in
	MaxWait   time.Duration
	MaxSuffix int
	Now       func() time.Time
}

// Adapter talks to one Entra tenant.
type Adapter struct {
	cfg      Config
	contract adapters.Contract
	auth     *oauth.Manager
	client   *http.Client
	refAttr  string
	sessAttr string
}

var _ adapters.Adapter = (*Adapter)(nil)

// New builds the adapter.
func New(cfg Config, c adapters.Contract, auth *oauth.Manager, hc *http.Client) (*Adapter, error) {
	if cfg.Base == "" || cfg.Domain == "" {
		return nil, fmt.Errorf("entra: Graph base URL and tenant domain are required")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	cfg.Base = strings.TrimRight(cfg.Base, "/")
	cfg.Domain = strings.ToLower(strings.TrimSpace(cfg.Domain))
	if cfg.MaxWait == 0 {
		cfg.MaxWait = 5 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cs, _ := c.Spec(ActCreate)
	if cfg.MaxSuffix == 0 {
		cfg.MaxSuffix, _ = strconv.Atoi(cs.Params["max_suffix"])
	}
	if cfg.MaxSuffix < 1 {
		cfg.MaxSuffix = 9
	}
	a := &Adapter{cfg: cfg, contract: c, auth: auth, client: hc, refAttr: cs.Params["ref_attribute"]}
	if rs, ok := c.Spec(ActRevoke); ok {
		a.sessAttr = rs.Params["session_attribute"]
	}
	if a.refAttr == "" {
		a.refAttr = "extensionAttribute15"
	}
	if a.sessAttr == "" {
		a.sessAttr = "extensionAttribute14"
	}
	return a, nil
}

func (a *Adapter) Name() string                { return a.contract.Adapter }
func (a *Adapter) Contract() adapters.Contract { return a.contract }

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func ref(in core.Intent) string { return core.Short(in.Key) }

func (a *Adapter) call(ctx context.Context, method, path string, body any, eventual bool) (int, map[string]any, error) {
	if a.auth == nil {
		return 0, nil, fmt.Errorf("entra: no credentials configured")
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return 0, nil, err
		}
	}
	resp, err := oauth.DoLimited(ctx, a.auth, a.client, func() (*http.Request, error) {
		var rd io.Reader
		if payload != nil {
			rd = bytes.NewReader(payload)
		}
		req, err := http.NewRequest(method, a.cfg.Base+path, rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if eventual {
			req.Header.Set("ConsistencyLevel", "eventual")
		}
		return req, nil
	}, a.cfg.MaxWait)
	if err != nil {
		return 0, nil, fmt.Errorf("entra: %s %s: %w", method, pathOnly(path), err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out)
	return resp.StatusCode, out, nil
}

func pathOnly(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		return p[:i]
	}
	return p
}

func graphErr(method, path string, status int, body map[string]any) error {
	e, _ := body["error"].(map[string]any)
	return fmt.Errorf("entra: %s %s answered %d %s: %s", method, pathOnly(path), status, str(e, "code"), str(e, "message"))
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// byEmployeeID lists the accounts carrying the employee id.
func (a *Adapter) byEmployeeID(ctx context.Context, emp string) ([]map[string]any, error) {
	q := url.Values{"$filter": {"employeeId eq " + quote(emp)}, "$count": {"true"}, "$select": {userSelect}}
	p := "/users?" + q.Encode()
	st, body, err := a.call(ctx, "GET", p, nil, true)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, graphErr("GET", p, st, body)
	}
	list, _ := body["value"].([]any)
	var out []map[string]any
	for _, x := range list {
		if u, ok := x.(map[string]any); ok {
			out = append(out, u)
		}
	}
	return out, nil
}

// get reads one account by object id or UPN; nil, 404 when there is none.
func (a *Adapter) get(ctx context.Context, key string) (map[string]any, int, error) {
	p := "/users/" + url.PathEscape(key) + "?$select=" + userSelect
	st, body, err := a.call(ctx, "GET", p, nil, false)
	if err != nil {
		return nil, 0, err
	}
	if st == 404 {
		return nil, 404, nil
	}
	if st != 200 {
		return nil, st, graphErr("GET", p, st, body)
	}
	return body, st, nil
}

// Get reads one account by object id or UPN (the investigation and the
// router's directory reads), with "status" as the stand-in names it
// (enabled or disabled) and "sessions_valid_from". A 404 is ErrNotFound.
func (a *Adapter) Get(ctx context.Context, _ string, id string) (adapters.Record, error) {
	u, st, err := a.get(ctx, id)
	if err != nil {
		return nil, err
	}
	if st == 404 {
		return nil, fmt.Errorf("entra: %s: %w", id, adapters.ErrNotFound)
	}
	status := "disabled"
	if b, _ := u["accountEnabled"].(bool); b {
		status = "enabled"
	}
	return adapters.Record{"id": str(u, "id"), "email": str(u, "userPrincipalName"), "name": str(u, "displayName"),
		"employee_id": str(u, "employeeId"), "status": status,
		"sessions_valid_from": str(u, "signInSessionsValidFromDateTime")}, nil
}

// account finds the intent's account: by employee id, else by the work
// address when it is in the tenant's domain and carries the same employee
// id. Several accounts with the employee id are a conflict.
func (a *Adapter) account(ctx context.Context, in core.Intent) (map[string]any, error) {
	emp := str(in.Args, "employee_id")
	list, err := a.byEmployeeID(ctx, emp)
	if err != nil {
		return nil, err
	}
	switch len(list) {
	case 1:
		return list[0], nil
	case 0:
	default:
		return nil, fmt.Errorf("entra: %d accounts carry employeeId %s: %w", len(list), emp, adapters.ErrConflict)
	}
	if e := a.tenantAddress(str(in.Args, "email")); e != "" {
		u, _, err := a.get(ctx, e)
		if err != nil {
			return nil, err
		}
		if u != nil && str(u, "employeeId") == emp {
			return u, nil
		}
	}
	return nil, nil
}

// tenantAddress is the address, lower-cased, when it is one plain address
// in the tenant's domain; else "" (a personal address is never used, S11).
func (a *Adapter) tenantAddress(e string) string {
	e = strings.ToLower(strings.TrimSpace(e))
	at := strings.LastIndexByte(e, '@')
	if at <= 0 || e[at+1:] != a.cfg.Domain || strings.ContainsAny(e, " <>,;\"") || localPart(e[:at]) == "" {
		return ""
	}
	return e
}

// localPart is the naming rule's local part: lower-case ASCII letters and
// digits, words joined by dots; any other character is dropped.
func localPart(name string) string {
	var words []string
	for _, w := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return r == ' ' || r == '.' || r == '_' || r == '-' }) {
		var b strings.Builder
		for _, r := range w {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
			}
		}
		if b.Len() > 0 {
			words = append(words, b.String())
		}
	}
	return strings.Join(words, ".")
}

func (a *Adapter) ext(u map[string]any, attr string) string {
	e, _ := u["onPremisesExtensionAttributes"].(map[string]any)
	return str(e, attr)
}

func tagOf(in core.Intent) string { return "cfoil:" + ref(in) }

// Find reports an account that already shows this intent's effect: for a
// create, the account with our employee id; for a state change, the
// account carrying our reference with the state we want.
func (a *Adapter) Find(ctx context.Context, in core.Intent) (adapters.Record, bool, error) {
	u, err := a.account(ctx, in)
	if err != nil || u == nil {
		return nil, false, err
	}
	switch in.Action {
	case ActCreate:
		// Same employeeId: our earlier create (A8).
		return adapters.Record(u), true, nil
	case ActDelete:
		return nil, false, nil // still present: not yet deleted
	}
	if v := a.grade(in, u); v.State == adapters.StateApplied && v.Evidence == core.EvAttributed {
		return adapters.Record(u), true, nil
	}
	return nil, false, nil
}

// Send performs the write once.
func (a *Adapter) Send(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	if _, ok := a.contract.Spec(in.Action); !ok {
		return adapters.Reply{}, fmt.Errorf("entra: action %q is not in the contract", in.Action)
	}
	if in.Action == ActCreate {
		return a.create(ctx, in)
	}
	u, err := a.account(ctx, in)
	if err != nil {
		return adapters.Reply{}, err
	}
	if u == nil {
		return adapters.Reply{Status: 404, Body: map[string]any{"note": "no account carries employeeId " + str(in.Args, "employee_id")}}, nil
	}
	id := str(u, "id")
	p := "/users/" + url.PathEscape(id)
	ext := map[string]any{a.refAttr: tagOf(in)}
	switch in.Action {
	case ActEnable, ActDisable, ActDisableAlias:
		if in.Action == ActEnable {
			ext[a.sessAttr] = nil // an earlier revoke is not this account's state any more
		}
		st, body, err := a.call(ctx, "PATCH", p, map[string]any{"accountEnabled": in.Action == ActEnable, "onPremisesExtensionAttributes": ext}, false)
		if err != nil {
			return adapters.Reply{}, err
		}
		return adapters.Reply{Status: st, ID: id, Body: body}, nil
	case ActDelete:
		st, body, err := a.call(ctx, "PATCH", p, map[string]any{"onPremisesExtensionAttributes": ext}, false)
		if err != nil {
			return adapters.Reply{}, err
		}
		if st/100 != 2 {
			return adapters.Reply{Status: st, ID: id, Body: body}, nil
		}
		st, body, err = a.call(ctx, "DELETE", p, nil, false)
		if err != nil {
			return adapters.Reply{}, err
		}
		return adapters.Reply{Status: st, ID: id, Body: body}, nil
	case ActRevoke:
		sent := a.cfg.Now().UTC().Truncate(time.Second)
		st, body, err := a.call(ctx, "POST", p+"/revokeSignInSessions", nil, false)
		if err != nil {
			return adapters.Reply{}, err
		}
		reply := adapters.Reply{Status: st, ID: id, Body: body}
		if st/100 == 2 {
			mark := map[string]any{"onPremisesExtensionAttributes": map[string]any{a.sessAttr: tagOf(in) + "@" + sent.Format(time.RFC3339)}}
			if pst, pbody, perr := a.call(ctx, "PATCH", p, mark, false); perr != nil || pst/100 != 2 {
				if reply.Body == nil {
					reply.Body = map[string]any{}
				}
				reply.Body["mark_error"] = fmt.Sprint(perr, graphErr("PATCH", p, pst, pbody))
			}
		}
		return reply, nil
	}
	return adapters.Reply{}, fmt.Errorf("entra: action %q is not served", in.Action)
}

func (a *Adapter) create(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	emp := str(in.Args, "employee_id")
	local := localPart(str(in.Args, "name"))
	if local == "" {
		local = "emp" + localPart(emp)
	}
	var candidates []string
	if e := a.tenantAddress(str(in.Args, "email")); e != "" {
		candidates = append(candidates, e)
	}
	for n := 1; n <= a.cfg.MaxSuffix; n++ {
		s := ""
		if n > 1 {
			s = strconv.Itoa(n)
		}
		candidates = append(candidates, local+s+"@"+a.cfg.Domain)
	}
	for _, upn := range candidates {
		u, _, err := a.get(ctx, upn)
		if err != nil {
			return adapters.Reply{}, err
		}
		if u != nil {
			if str(u, "employeeId") == emp {
				// Our earlier create (A8): nothing is posted.
				return adapters.Reply{Status: 200, ID: str(u, "id"), Body: map[string]any{"note": "the account " + upn + " already carries our employeeId"}}, nil
			}
			continue // another person's: the next suffix
		}
		pw, err := password()
		if err != nil {
			return adapters.Reply{}, err
		}
		enabled, _ := in.Args["enabled"].(bool)
		body := map[string]any{
			"accountEnabled":                enabled,
			"displayName":                   str(in.Args, "name"),
			"mailNickname":                  strings.SplitN(upn, "@", 2)[0],
			"userPrincipalName":             upn,
			"employeeId":                    emp,
			"passwordProfile":               map[string]any{"forceChangePasswordNextSignIn": true, "password": pw},
			"onPremisesExtensionAttributes": map[string]any{a.refAttr: tagOf(in)},
		}
		st, out, err := a.call(ctx, "POST", "/users", body, false)
		if err != nil {
			return adapters.Reply{}, err
		}
		delete(out, "passwordProfile")
		return adapters.Reply{Status: st, ID: str(out, "id"), Body: out}, nil
	}
	return adapters.Reply{}, fmt.Errorf("entra: no free UPN for %s up to suffix %d; a person chooses one", emp, a.cfg.MaxSuffix)
}

// password is a random initial password, never stored, logged or returned:
// the account is created disabled and its holder sets their own.
func password() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("entra: no randomness for the initial password")
	}
	return base64.RawURLEncoding.EncodeToString(b) + "!a9", nil
}

// grade judges an account against the intent's wanted state.
func (a *Adapter) grade(in core.Intent, u map[string]any) adapters.Verdict {
	id := str(u, "id")
	ours := a.ext(u, a.refAttr) == tagOf(in)
	switch in.Action {
	case ActCreate:
		if want, ok := in.Args["enabled"].(bool); ok && u["accountEnabled"] != want {
			return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: id, Note: fmt.Sprintf("the account with our employeeId has accountEnabled %v, not %v", u["accountEnabled"], want)}
		}
		if n := str(in.Args, "name"); n != "" && str(u, "displayName") != n {
			return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: id, Note: "the account with our employeeId has another display name"}
		}
		if ours {
			return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: id, Note: "the account carries our employeeId and our reference"}
		}
		return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvObserved, ExternalRef: id, Note: "the account carries our employeeId but not our reference (observed)"}
	case ActEnable, ActDisable, ActDisableAlias:
		want := in.Action == ActEnable
		if u["accountEnabled"] != want {
			return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: id, Note: fmt.Sprintf("the account shows accountEnabled %v", u["accountEnabled"])}
		}
		if ours {
			return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: id, Note: "the account shows our state and carries our reference"}
		}
		return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvObserved, ExternalRef: id, Note: "the account shows our state but not our reference (observed)"}
	case ActRevoke:
		mark := a.ext(u, a.sessAttr)
		tagPart, at, ok := strings.Cut(mark, "@")
		if !ok || tagPart != tagOf(in) {
			return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: id, Note: "the account carries no revoke mark of this intent"}
		}
		sent, err1 := time.Parse(time.RFC3339, at)
		valid, err2 := time.Parse(time.RFC3339, str(u, "signInSessionsValidFromDateTime"))
		if err1 != nil || err2 != nil || valid.Before(sent.Add(-clockSkew)) {
			return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: id, Note: "signInSessionsValidFromDateTime is older than this intent's revoke: the revoke did not take effect"}
		}
		return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: id,
			Note: "sessions are valid only from " + valid.Format(time.RFC3339) + ", not before this intent's revoke, which the account carries"}
	}
	return adapters.Verdict{State: adapters.StateUnknown, Note: "action not graded"}
}

// ReadBack reads the account: by the object id in the reply first
// (replication lags, I6), else by employee id.
func (a *Adapter) ReadBack(ctx context.Context, in core.Intent, rep adapters.Reply) (adapters.Verdict, error) {
	if _, ok := a.contract.Spec(in.Action); !ok {
		return adapters.Verdict{}, fmt.Errorf("entra: action %q is not in the contract", in.Action)
	}
	if in.Action == ActDelete {
		return a.readDeleted(ctx, in, rep.ID), nil
	}
	var u map[string]any
	if rep.ID != "" {
		got, _, err := a.get(ctx, rep.ID)
		if err != nil {
			return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
		}
		if got != nil && str(got, "employeeId") == str(in.Args, "employee_id") {
			u = got
		}
	}
	if u == nil {
		got, err := a.account(ctx, in)
		if err != nil {
			return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
		}
		u = got
	}
	if u == nil {
		return adapters.Verdict{State: adapters.StateNotApplied, Note: "no account carries employeeId " + str(in.Args, "employee_id") + " (yet: directory replication lags)"}, nil
	}
	return a.grade(in, u), nil
}

func (a *Adapter) readDeleted(ctx context.Context, in core.Intent, id string) adapters.Verdict {
	emp := str(in.Args, "employee_id")
	if live, err := a.account(ctx, in); err != nil {
		return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}
	} else if live != nil {
		return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: str(live, "id"), Note: "the account is still active"}
	}
	var d map[string]any
	if id != "" {
		p := "/directory/deletedItems/" + url.PathEscape(id) + "?$select=" + userSelect
		st, body, err := a.call(ctx, "GET", p, nil, false)
		if err != nil {
			return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}
		}
		if st == 200 && str(body, "employeeId") == emp {
			d = body
		}
	}
	if d == nil {
		q := url.Values{"$filter": {"employeeId eq " + quote(emp)}, "$count": {"true"}, "$select": {userSelect}}
		p := "/directory/deletedItems/microsoft.graph.user?" + q.Encode()
		st, body, err := a.call(ctx, "GET", p, nil, true)
		if err != nil {
			return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}
		}
		if st != 200 {
			return adapters.Verdict{State: adapters.StateUnknown, Note: graphErr("GET", p, st, body).Error()}
		}
		list, _ := body["value"].([]any)
		for _, x := range list {
			if u, ok := x.(map[string]any); ok && a.ext(u, a.refAttr) == tagOf(in) {
				d = u
			}
		}
		if d == nil && len(list) > 0 {
			u, _ := list[0].(map[string]any)
			return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvObserved, ExternalRef: str(u, "id"), Note: "a deleted account carries our employeeId but not our reference (observed)"}
		}
	}
	if d == nil {
		return adapters.Verdict{State: adapters.StateNotApplied, Note: "no deleted account carries employeeId " + emp}
	}
	if a.ext(d, a.refAttr) == tagOf(in) {
		return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: str(d, "id"), Note: "the account is in deleted items and carries our reference"}
	}
	return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvObserved, ExternalRef: str(d, "id"), Note: "the account is in deleted items but does not carry our reference (observed)"}
}

// Health reports the grant; it makes no Graph call.
func (a *Adapter) Health(context.Context) adapters.Health {
	h := adapters.Health{Mode: a.contract.Mode, CheckedAt: time.Now().UTC()}
	if a.auth == nil {
		h.Detail = "no credentials configured (" + strings.Join(a.contract.Env, ", ") + ")"
		return h
	}
	h.OK, h.Detail = a.auth.Health()
	return h
}
