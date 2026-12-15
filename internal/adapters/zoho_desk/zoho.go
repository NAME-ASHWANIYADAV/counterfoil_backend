// Package zoho_desk is the itsm adapter for Zoho Desk (API v1), built from
// Zoho's public API documentation only:
//
//   - every call carries "Authorization: Zoho-oauthtoken <token>" and the
//     orgId header; tokens come from the refresh-token grant (oauth);
//   - tickets are created with POST /api/v1/tickets, read with
//     GET /api/v1/tickets/{id}, changed with PATCH /api/v1/tickets/{id};
//   - GET /api/v1/tickets/search finds them (204 when nothing matches);
//   - errors come as {"errorCode": ..., "message": ...}.
//
// Zoho has no idempotency key, so our reference (a keyed MAC of the
// intent key, see Ref) goes on every ticket we create: in a custom field
// (cf_counterfoil_ref by default) and as a subject tag [cfoil-<ref>], and
// Find searches for it before any create (search_before_create). In
// custom_field mode only the custom field counts, since anyone who can
// raise a ticket can type a subject. Where the plan does not keep custom
// fields, ref_mode "subject_tag" searches by the tag and counts only a
// ticket raised under our contact and department, by our API user,
// through the API channel. An update or a close writes our reference
// to a second custom field (cf_counterfoil_last), so its read-back is
// attributed.
//
// Zoho meters API credits per day. The adapter counts its own calls
// against the declared daily_api_credits and stops before the limit (I3);
// a 429 is honoured through its Retry-After (oauth.DoLimited). Search lags
// behind creates, so a read-back reads by the ticket's id first and the
// contract declares the lag (I6).
package zoho_desk

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/core"
)

// Actions this adapter serves.
const (
	ActCreate = "itsm.ticket.create"
	ActUpdate = "itsm.ticket.update"
	ActCancel = "itsm.ticket.cancel"
)

// Reference modes.
const (
	RefCustomField = "custom_field"
	RefSubjectTag  = "subject_tag"
)

// ist is the day the credits meter counts in (Zoho's India data centre).
var ist = time.FixedZone("IST", 5*3600+1800)

// Config is one Zoho Desk portal.
type Config struct {
	Base         string // https://desk.zoho.in
	OrgID        string
	DepartmentID string
	ContactEmail string // the contact tickets are raised under (IT's own desk address)
	ContactID    string // that contact's id: required in subject_tag mode
	APIUserID    string // the agent id Zoho records as the creator of our API calls: required in subject_tag mode
	Channel      string // the channel our creates name and subject_tag mode matches (CFOIL_ZOHO_CHANNEL, default "API")
	RefKey       []byte // HMAC key for our reference (CFOIL_REF_HMAC_KEY); required
	RefMode      string // custom_field (default, or the contract's ref_mode) | subject_tag
	DailyCredits int    // 0: the contract's daily_api_credits
	MaxWait      time.Duration
	Now          func() time.Time
}

// Adapter talks to one Zoho Desk portal.
type Adapter struct {
	cfg      Config
	contract adapters.Contract
	auth     *oauth.Manager
	client   *http.Client
	refField string
	lastRef  string

	mu      sync.Mutex
	day     string
	used    int
	limited string // why the last call was refused for credits or 429
}

var _ adapters.Adapter = (*Adapter)(nil)

// New builds the adapter. The token manager's scheme is set to Zoho's.
func New(cfg Config, c adapters.Contract, auth *oauth.Manager, hc *http.Client) (*Adapter, error) {
	if cfg.Base == "" || cfg.OrgID == "" || cfg.DepartmentID == "" {
		return nil, fmt.Errorf("zoho_desk: base URL, org id and department id are required")
	}
	if len(cfg.RefKey) == 0 {
		return nil, fmt.Errorf("zoho_desk: a reference key is required (CFOIL_REF_HMAC_KEY)")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	if auth != nil {
		auth.Scheme = "Zoho-oauthtoken"
	}
	spec, _ := c.Spec(ActCreate)
	if cfg.RefMode == "" {
		cfg.RefMode = spec.Params["ref_mode"]
	}
	if cfg.RefMode == "" {
		cfg.RefMode = RefCustomField
	}
	if cfg.RefMode != RefCustomField && cfg.RefMode != RefSubjectTag {
		return nil, fmt.Errorf("zoho_desk: ref_mode %q is neither %s nor %s", cfg.RefMode, RefCustomField, RefSubjectTag)
	}
	if cfg.RefMode == RefSubjectTag && (cfg.ContactID == "" || cfg.APIUserID == "") {
		return nil, fmt.Errorf("zoho_desk: subject_tag mode needs our contact id and API user id (CFOIL_ZOHO_CONTACT_ID, CFOIL_ZOHO_API_USER_ID) to tell our tickets from others")
	}
	if cfg.Channel == "" {
		cfg.Channel = "API"
	}
	if cfg.DailyCredits == 0 {
		cfg.DailyCredits, _ = strconv.Atoi(spec.Params["daily_api_credits"])
	}
	if cfg.MaxWait == 0 {
		cfg.MaxWait = 5 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	a := &Adapter{cfg: cfg, contract: c, auth: auth, client: hc,
		refField: spec.Params["ref_field"], lastRef: spec.Params["last_ref_field"]}
	if a.refField == "" {
		a.refField = "cf_counterfoil_ref"
	}
	if a.lastRef == "" {
		a.lastRef = "cf_counterfoil_last"
	}
	cfg.Base = strings.TrimRight(cfg.Base, "/")
	a.cfg.Base = cfg.Base
	return a, nil
}

func (a *Adapter) Name() string                { return a.contract.Adapter }
func (a *Adapter) Contract() adapters.Contract { return a.contract }

// Credits reports the API calls counted today (IST) and the daily limit
// (0: none declared).
func (a *Adapter) Credits() (used, limit int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rollLocked()
	return a.used, a.cfg.DailyCredits
}

func (a *Adapter) rollLocked() {
	if d := a.cfg.Now().In(ist).Format("2006-01-02"); d != a.day {
		a.day, a.used, a.limited = d, 0, ""
	}
}

// spend takes one credit, or refuses when the day's credits are used.
func (a *Adapter) spend() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rollLocked()
	if lim := a.cfg.DailyCredits; lim > 0 && a.used >= lim {
		now := a.cfg.Now().In(ist)
		midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, ist)
		a.limited = fmt.Sprintf("daily API credits used (%d of %d)", a.used, lim)
		return &oauth.RateLimited{RetryAfter: midnight.Sub(now), Detail: "zoho_desk: " + a.limited + "; nothing was sent"}
	}
	a.used++
	return nil
}

// call makes one API call. A JSON body comes back decoded (nil on 204).
func (a *Adapter) call(ctx context.Context, method, path string, q url.Values, body any) (int, map[string]any, error) {
	if a.auth == nil {
		return 0, nil, fmt.Errorf("zoho_desk: no credentials configured")
	}
	if err := a.spend(); err != nil {
		return 0, nil, err
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return 0, nil, err
		}
	}
	u := a.cfg.Base + "/api/v1/tickets" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	resp, err := oauth.DoLimited(ctx, a.auth, a.client, func() (*http.Request, error) {
		var rd io.Reader
		if payload != nil {
			rd = bytes.NewReader(payload)
		}
		req, err := http.NewRequest(method, u, rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("orgId", a.cfg.OrgID)
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, nil
	}, a.cfg.MaxWait)
	if err != nil {
		if rl, ok := err.(*oauth.RateLimited); ok {
			a.mu.Lock()
			a.limited = rl.Detail
			a.mu.Unlock()
		}
		return 0, nil, fmt.Errorf("zoho_desk: %s %s: %w", method, "/api/v1/tickets"+path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil, nil
	}
	var out map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out)
	return resp.StatusCode, out, nil
}

func zohoErr(method, path string, status int, body map[string]any) error {
	return fmt.Errorf("zoho_desk: %s /api/v1/tickets%s answered %d %s: %s", method, path, status, str(body, "errorCode"), str(body, "message"))
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// Ref is our reference for an intent on Zoho: a keyed MAC of the intent
// key (HMAC-SHA256 with CFOIL_REF_HMAC_KEY, 16 hex digits), so no one who
// sees a receipt or a ticket can make one for another intent.
func (a *Adapter) Ref(in core.Intent) string {
	m := hmac.New(sha256.New, a.cfg.RefKey)
	m.Write([]byte(in.Key))
	return hex.EncodeToString(m.Sum(nil))[:16]
}

func tag(r string) string { return "cfoil-" + r }

// carriesRef reports whether a ticket is ours and carries the reference r.
// In custom_field mode only the custom field counts: anyone who can raise
// a ticket can type a subject. In subject_tag mode the subject tag counts
// only on a ticket Counterfoil raised: our contact and department, our
// API user as its creator and the API as its channel. A ticket whose
// creator or channel cannot be read is not ours (fail closed).
func (a *Adapter) carriesRef(tk map[string]any, r string) bool {
	if a.cfg.RefMode == RefCustomField {
		cf, _ := tk["cf"].(map[string]any)
		return cf != nil && str(cf, a.refField) == r
	}
	if !strings.Contains(str(tk, "subject"), "["+tag(r)+"]") {
		return false
	}
	if str(tk, "contactId") != a.cfg.ContactID || str(tk, "departmentId") != a.cfg.DepartmentID {
		return false
	}
	creator, _ := tk["createdBy"].(string)
	if creator == "" || creator != a.cfg.APIUserID {
		return false
	}
	return str(tk, "channel") == a.cfg.Channel
}

func (a *Adapter) lastRefOf(tk map[string]any) string {
	cf, _ := tk["cf"].(map[string]any)
	return str(cf, a.lastRef)
}

// dueDate is the Zoho due time for a date: 18:00 IST that day.
func dueDate(d string) string { return d + "T12:30:00.000Z" }

func priority(p string) string {
	if p == "urgent" {
		return "High"
	}
	return p
}

// search lists the tickets carrying our reference (in any of its forms).
func (a *Adapter) search(ctx context.Context, r string) ([]map[string]any, error) {
	q := url.Values{"limit": {"10"}}
	if a.cfg.RefMode == RefCustomField {
		q.Set("customField1", a.refField+":"+r)
	} else {
		q.Set("subject", "*"+tag(r)+"*")
	}
	st, body, err := a.call(ctx, "GET", "/search", q, nil)
	if err != nil {
		return nil, err
	}
	if st == http.StatusNoContent {
		return nil, nil
	}
	if st != 200 {
		return nil, zohoErr("GET", "/search", st, body)
	}
	list, _ := body["data"].([]any)
	var out []map[string]any
	for _, x := range list {
		tk, ok := x.(map[string]any)
		if !ok {
			continue
		}
		if _, has := tk["cf"].(map[string]any); a.cfg.RefMode == RefCustomField && !has && str(tk, "id") != "" {
			// The search answer does not show the custom fields: read the
			// ticket itself rather than miss our own (a second create).
			full, _, err := a.get(ctx, str(tk, "id"))
			if err != nil {
				return nil, err
			}
			tk = full
		}
		if a.carriesRef(tk, r) {
			out = append(out, tk)
		}
	}
	return out, nil
}

func (a *Adapter) get(ctx context.Context, id string) (map[string]any, int, error) {
	p := "/" + url.PathEscape(id)
	st, body, err := a.call(ctx, "GET", p, nil, nil)
	if err != nil {
		return nil, 0, err
	}
	if st != 200 {
		return nil, st, zohoErr("GET", p, st, body)
	}
	return body, st, nil
}

// Find looks for our record before any send: for a create, the ticket
// carrying our reference; for an update or a close, the ticket already
// showing it with our values.
func (a *Adapter) Find(ctx context.Context, in core.Intent) (adapters.Record, bool, error) {
	switch in.Action {
	case ActCreate:
		recs, err := a.search(ctx, a.Ref(in))
		if err != nil {
			return nil, false, err
		}
		switch len(recs) {
		case 0:
			return nil, false, nil
		case 1:
			return adapters.Record(recs[0]), true, nil
		}
		return nil, false, fmt.Errorf("zoho_desk: %d tickets carry our reference %s: %w", len(recs), a.Ref(in), adapters.ErrConflict)
	case ActUpdate, ActCancel:
		tk, st, err := a.get(ctx, str(in.Args, "ticket_id"))
		if st == 404 {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if a.lastRefOf(tk) == a.Ref(in) && a.matches(in, tk) == "" {
			return adapters.Record(tk), true, nil
		}
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("zoho_desk: action %q is not served", in.Action)
}

// Send performs the write once. Transport, credit and rate-limit failures
// are errors; any HTTP answer comes back in the Reply.
func (a *Adapter) Send(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	if _, ok := a.contract.Spec(in.Action); !ok {
		return adapters.Reply{}, fmt.Errorf("zoho_desk: action %q is not in the contract", in.Action)
	}
	r := a.Ref(in)
	switch in.Action {
	case ActCreate:
		body := map[string]any{
			"subject":      fmt.Sprintf("%s: %s (%s) [%s]", str(in.Args, "type"), str(in.Args, "name"), str(in.Args, "employee_id"), tag(r)),
			"departmentId": a.cfg.DepartmentID,
			"description":  describe(in.Args),
		}
		if a.cfg.ContactID != "" {
			body["contactId"] = a.cfg.ContactID
		} else {
			body["contact"] = map[string]any{"lastName": "Counterfoil", "email": a.cfg.ContactEmail}
		}
		if d := str(in.Args, "due"); d != "" {
			body["dueDate"] = dueDate(d)
		}
		if a.cfg.RefMode == RefCustomField {
			body["cf"] = map[string]any{a.refField: r}
		} else {
			// carriesRef matches on the channel: name it, rather than
			// trust the portal's default for new tickets.
			body["channel"] = a.cfg.Channel
		}
		st, out, err := a.call(ctx, "POST", "", nil, body)
		if err != nil {
			return adapters.Reply{}, err
		}
		return adapters.Reply{Status: st, ID: str(out, "id"), Body: out}, nil
	case ActUpdate, ActCancel:
		id := str(in.Args, "ticket_id")
		patch := map[string]any{}
		if a.cfg.RefMode == RefCustomField {
			patch["cf"] = map[string]any{a.lastRef: r}
		}
		if in.Action == ActUpdate {
			if d := str(in.Args, "due"); d != "" {
				patch["dueDate"] = dueDate(d)
			}
			if p := str(in.Args, "priority"); p != "" {
				patch["priority"] = priority(p)
			}
		} else {
			patch["status"] = "Closed"
		}
		p := "/" + url.PathEscape(id)
		st, out, err := a.call(ctx, "PATCH", p, nil, patch)
		if err != nil {
			return adapters.Reply{}, err
		}
		reply := adapters.Reply{Status: st, ID: id, Body: out}
		if in.Action == ActCancel && st/100 == 2 {
			if note := str(in.Args, "note"); note != "" {
				cst, cbody, cerr := a.call(ctx, "POST", p+"/comments", nil,
					map[string]any{"isPublic": false, "contentType": "plainText", "content": note + " [" + tag(r) + "]"})
				if reply.Body == nil {
					reply.Body = map[string]any{}
				}
				switch {
				case cerr != nil:
					reply.Body["comment_error"] = cerr.Error()
				case cst/100 != 2:
					reply.Body["comment_error"] = zohoErr("POST", p+"/comments", cst, cbody).Error()
				}
			}
		}
		return reply, nil
	}
	return adapters.Reply{}, fmt.Errorf("zoho_desk: action %q is not served", in.Action)
}

// describe lists the arguments sent, one per line, so no field is lost.
func describe(args map[string]any) string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("Raised by Counterfoil.\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "%s: %v\n", k, args[k])
	}
	return b.String()
}

// matches compares a ticket's own fields with our arguments; "" when they
// agree, else what differs (the target wins for its own fields, I8).
func (a *Adapter) matches(in core.Intent, tk map[string]any) string {
	if d := str(in.Args, "due"); d != "" && in.Action != ActCancel {
		if got := str(tk, "dueDate"); !strings.HasPrefix(got, d) {
			return fmt.Sprintf("the ticket's due date is %q, not %s", got, d)
		}
	}
	if in.Action == ActUpdate {
		if p := str(in.Args, "priority"); p != "" && str(tk, "priority") != priority(p) {
			return fmt.Sprintf("the ticket's priority is %q, not %s", str(tk, "priority"), priority(p))
		}
	}
	if in.Action == ActCancel && !strings.EqualFold(str(tk, "status"), "Closed") {
		return fmt.Sprintf("the ticket's status is %q in Zoho, not Closed", str(tk, "status"))
	}
	return ""
}

// ReadBack reads the ticket itself: by its id first (search lags, I6),
// then by our reference.
func (a *Adapter) ReadBack(ctx context.Context, in core.Intent, rep adapters.Reply) (adapters.Verdict, error) {
	r := a.Ref(in)
	switch in.Action {
	case ActCreate:
		var tk map[string]any
		if rep.ID != "" {
			got, st, err := a.get(ctx, rep.ID)
			switch {
			case err == nil && a.carriesRef(got, r):
				tk = got
			case err != nil && st != 404:
				return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
			}
		}
		if tk == nil {
			recs, err := a.search(ctx, r)
			if err != nil {
				return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
			}
			switch len(recs) {
			case 0:
				return adapters.Verdict{State: adapters.StateNotApplied, Note: "no ticket carries our reference (yet: Zoho's search index lags)"}, nil
			case 1:
				tk = recs[0]
			default:
				return adapters.Verdict{State: adapters.StateUnknown, Note: fmt.Sprintf("%d tickets carry our reference", len(recs))}, nil
			}
		}
		if why := a.matches(in, tk); why != "" {
			return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: str(tk, "id"), Note: "the ticket carrying our reference differs: " + why}, nil
		}
		return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: str(tk, "id"),
			Note: "the Zoho ticket carries our reference and the bound fields match"}, nil
	case ActUpdate, ActCancel:
		id := str(in.Args, "ticket_id")
		tk, st, err := a.get(ctx, id)
		if st == 404 {
			return adapters.Verdict{State: adapters.StateNotApplied, Note: "ticket " + id + " does not exist in Zoho"}, nil
		}
		if err != nil {
			return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
		}
		if why := a.matches(in, tk); why != "" {
			return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: id, Note: why}, nil
		}
		if a.lastRefOf(tk) == r {
			return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: id,
				Note: "the ticket carries our reference for this change and shows our values"}, nil
		}
		return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvObserved, ExternalRef: id,
			Note: "the ticket shows our values but not our reference for this change (observed, not attributed)"}, nil
	}
	return adapters.Verdict{}, fmt.Errorf("zoho_desk: action %q is not served", in.Action)
}

// Health reports the grant and the day's credits; it makes no API call
// (each call costs a credit).
func (a *Adapter) Health(context.Context) adapters.Health {
	h := adapters.Health{Mode: a.contract.Mode, CheckedAt: time.Now().UTC()}
	if a.auth == nil {
		h.Detail = "no credentials configured (" + strings.Join(a.contract.Env, ", ") + ")"
		return h
	}
	ok, detail := a.auth.Health()
	used, limit := a.Credits()
	a.mu.Lock()
	limited := a.limited
	a.mu.Unlock()
	h.OK = ok && (limit == 0 || used < limit)
	h.Detail = fmt.Sprintf("%s; API credits today %d of %d", detail, used, limit)
	if limited != "" {
		h.Detail += "; " + limited
	}
	return h
}
