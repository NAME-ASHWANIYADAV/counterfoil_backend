// Package admin_excel is the cards adapter for Admin's sheet: one Excel
// workbook on a SharePoint site, a named table ("Requests"), read and
// written through the Microsoft Graph v1.0 workbook API with the service
// user's delegated token (the Excel APIs take delegated permissions only).
// Built from Microsoft's public documentation only:
//
//   - GET /sites/{hostname}:/{site-path} and /sites/{site-id}/drive/root:
//     /{file-path} resolve the workbook (site and path from config);
//   - POST .../workbook/createSession {"persistChanges": true} and the
//     workbook-session-id header; a session error with innerError
//     invalidSessionReCreatable (or a 502/503 on a sessionful request)
//     means create a new session and resume;
//   - GET .../tables/{name}/headerRowRange and .../tables/{name}/rows read
//     the table; POST .../tables/{name}/rows {"values": [[...]]} adds a row
//     at the end; GET .../rows/itemAt(index=n)/range gives a row's address;
//     PATCH .../worksheets/{sheet}/range(address='...') writes cells, and a
//     null value leaves its cell as it is;
//   - accessConflict (another client has the workbook locked for edit,
//     for example open in Excel for the web), conflictUncategorized,
//     serviceUnavailable, transientFailure and 503/504 are not to be
//     resent until the conflict passes or the Retry-After cooldown ends:
//     they come back as *oauth.RateLimited, and the kernel queues the
//     intent and finds before it sends again (F5).
//
// The table's columns are split by owner (spec §3.5). Counterfoil writes
// only its own: Ref, Type, Associate ID, Name, Date, Location, Unit,
// Requested On, Request, Request Note; Admin's (Status, Seat No, Card No,
// Done By, Done On, Admin Note) are left null and only read. Rows are
// matched by Ref, never by position, so Admin may sort, filter and add
// rows (F2); a row is never deleted. Excel stores a typed date or number
// as a number; reading converts it back (a date serial to yyyy-mm-dd).
package admin_excel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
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
	ActIssue  = "cards.issue"
	ActUpdate = "cards.update"
	ActCancel = "cards.cancel"
	ActRevoke = "cards.revoke"
)

// Columns maps the table's header names to record keys.
var Columns = map[string]string{
	"Ref": "ref", "Type": "type", "Associate ID": "employee_id", "Name": "name", "Date": "date",
	"Location": "location", "Unit": "unit", "Requested On": "requested_on", "Request": "request",
	"Request Note": "request_note",
	"Status":       "status", "Seat No": "seat_no", "Card No": "card_no", "Done By": "done_by",
	"Done On": "done_on", "Admin Note": "admin_note",
}

// ours is the set of record keys Counterfoil writes; every other column
// is Admin's and is never written.
var ours = map[string]bool{"ref": true, "type": true, "employee_id": true, "name": true, "date": true,
	"location": true, "unit": true, "requested_on": true, "request": true, "request_note": true}

var dateKeys = map[string]bool{"date": true, "requested_on": true, "done_on": true}

// ErrWorkbook is wrapped when the workbook or its table cannot be found
// (file moved or deleted, table renamed): health turns red (F4).
var ErrWorkbook = errors.New("the Admin workbook or its table cannot be found")

// Config addresses the workbook.
type Config struct {
	Base    string // https://graph.microsoft.com/v1.0
	Site    string // hostname:/server-relative-path, e.g. contoso.sharepoint.com:/sites/Admin
	Path    string // the file's path in the site's default drive
	Table   string // "Requests" by default
	MaxWait time.Duration
	// BusyWait is the wait asked for a locked or busy workbook that gives
	// no Retry-After (30 s by default).
	BusyWait time.Duration
}

// Adapter reads and writes the one table.
type Adapter struct {
	cfg      Config
	contract adapters.Contract
	auth     *oauth.Manager
	client   *http.Client

	mu      sync.Mutex
	wb      string // /drives/{drive}/items/{item}/workbook
	session string
	lastErr string
}

var (
	_ adapters.Adapter = (*Adapter)(nil)
	_ adapters.Lister  = (*Adapter)(nil)
)

// New builds the adapter.
func New(cfg Config, c adapters.Contract, auth *oauth.Manager, hc *http.Client) (*Adapter, error) {
	if cfg.Base == "" || cfg.Site == "" || cfg.Path == "" {
		return nil, errors.New("admin_excel: the Graph base URL, the SharePoint site and the file path are required")
	}
	if cfg.Table == "" {
		cfg.Table = "Requests"
	}
	if cfg.MaxWait == 0 {
		cfg.MaxWait = 5 * time.Second
	}
	if cfg.BusyWait == 0 {
		cfg.BusyWait = 30 * time.Second
	}
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	cfg.Base = strings.TrimRight(cfg.Base, "/")
	return &Adapter{cfg: cfg, contract: c, auth: auth, client: hc}, nil
}

func (a *Adapter) Name() string                { return a.contract.Adapter }
func (a *Adapter) Contract() adapters.Contract { return a.contract }

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// graphError is a Graph error answer: status, code and the first inner code.
type graphError struct {
	status      int
	code, inner string
	msg         string
	retryAfter  time.Duration
}

func (e *graphError) Error() string {
	return fmt.Sprintf("Graph answered %d %s/%s: %s", e.status, e.code, e.inner, oauth.Redact(e.msg))
}

func parseErr(st int, h http.Header, body map[string]any) *graphError {
	e, _ := body["error"].(map[string]any)
	in, _ := e["innerError"].(map[string]any)
	if in == nil {
		in, _ = e["innererror"].(map[string]any)
	}
	return &graphError{status: st, code: str(e, "code"), inner: str(in, "code"), msg: str(e, "message"),
		retryAfter: oauth.RetryAfter(h, time.Now())}
}

func (e *graphError) is(codes ...string) bool {
	for _, c := range codes {
		if strings.EqualFold(e.inner, c) || strings.EqualFold(e.code, c) {
			return true
		}
	}
	return false
}

// raw sends one request; withSession adds the workbook session header.
func (a *Adapter) raw(ctx context.Context, method, u string, body any, session string) (int, http.Header, map[string]any, error) {
	if a.auth == nil {
		return 0, nil, nil, errors.New("admin_excel: no delegated sign-in configured")
	}
	if !strings.HasPrefix(u, a.cfg.Base+"/") {
		u = a.cfg.Base + u
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return 0, nil, nil, err
		}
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
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if session != "" {
			req.Header.Set("workbook-session-id", session)
		}
		return req, nil
	}, a.cfg.MaxWait)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("admin_excel: %s %s: %w", method, strings.SplitN(strings.TrimPrefix(u, a.cfg.Base), "?", 2)[0], err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out)
	return resp.StatusCode, resp.Header, out, nil
}

func (a *Adapter) fail(err error) error {
	a.mu.Lock()
	a.lastErr = err.Error()
	a.mu.Unlock()
	return err
}

func (a *Adapter) ok() {
	a.mu.Lock()
	a.lastErr = ""
	a.mu.Unlock()
}

// workbook resolves the site, the drive item and the workbook path once.
func (a *Adapter) workbook(ctx context.Context) (string, error) {
	a.mu.Lock()
	wb := a.wb
	a.mu.Unlock()
	if wb != "" {
		return wb, nil
	}
	st, h, site, err := a.raw(ctx, "GET", "/sites/"+a.cfg.Site+"?$select=id", nil, "")
	if err != nil {
		return "", err
	}
	if st != 200 || str(site, "id") == "" {
		return "", a.fail(fmt.Errorf("admin_excel: %w: the SharePoint site: %v", ErrWorkbook, parseErr(st, h, site)))
	}
	p := "/sites/" + url.PathEscape(str(site, "id")) + "/drive/root:/" + escapePath(a.cfg.Path) + "?$select=id,parentReference"
	st, h, item, err := a.raw(ctx, "GET", p, nil, "")
	if err != nil {
		return "", err
	}
	pr, _ := item["parentReference"].(map[string]any)
	if st != 200 || str(item, "id") == "" || str(pr, "driveId") == "" {
		return "", a.fail(fmt.Errorf("admin_excel: %w: the file: %v", ErrWorkbook, parseErr(st, h, item)))
	}
	wb = "/drives/" + url.PathEscape(str(pr, "driveId")) + "/items/" + url.PathEscape(str(item, "id")) + "/workbook"
	a.mu.Lock()
	a.wb = wb
	a.mu.Unlock()
	return wb, nil
}

func escapePath(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

// sessionID returns the workbook session, creating one when none is held.
// A long-running creation (202) is not waited for: the request then goes
// without a session, which the API also accepts.
func (a *Adapter) sessionID(ctx context.Context, wb string) string {
	a.mu.Lock()
	s := a.session
	a.mu.Unlock()
	if s != "" {
		return s
	}
	st, _, body, err := a.raw(ctx, "POST", wb+"/createSession", map[string]any{"persistChanges": true}, "")
	if err != nil || st != 201 || str(body, "id") == "" {
		return ""
	}
	a.mu.Lock()
	a.session = str(body, "id")
	a.mu.Unlock()
	return str(body, "id")
}

func (a *Adapter) dropSession() {
	a.mu.Lock()
	a.session = ""
	a.mu.Unlock()
}

// call sends one workbook request in the session, recreating the session
// once when the API says it may be recreated, and maps a locked or busy
// workbook to *oauth.RateLimited (not resent until the wait has passed).
func (a *Adapter) call(ctx context.Context, method, path string, body any) (int, map[string]any, error) {
	wb, err := a.workbook(ctx)
	if err != nil {
		return 0, nil, err
	}
	for try := 0; try < 2; try++ {
		sess := a.sessionID(ctx, wb)
		st, h, out, err := a.raw(ctx, method, wb+path, body, sess)
		if err != nil {
			return 0, nil, err
		}
		if st < 300 {
			a.ok()
			return st, out, nil
		}
		ge := parseErr(st, h, out)
		switch {
		case ge.is("invalidSessionReCreatable"):
			// The session did not exist: the request was not run.
			a.dropSession()
			if try == 0 {
				continue
			}
		case sess != "" && (st == 502 || st == 503) && ge.inner == "":
			// Microsoft: recreate the session. The request itself may have
			// run, so a row add (not idempotent) is never sent again here:
			// the caller finds before any new send.
			a.dropSession()
			if try == 0 && method != "POST" && ge.retryAfter <= 0 {
				continue
			}
		case strings.HasPrefix(ge.inner, "invalidSession"):
			a.dropSession()
		}
		switch {
		case ge.is("accessConflict", "invalidSessionAccessConflict", "conflictUncategorized", "serviceUnavailable",
			"serviceUnavailableUncategorized", "transientFailure", "gatewayTimeout", "gatewayTimeoutUncategorized") ||
			st == 503 || st == 504:
			wait := ge.retryAfter
			if wait <= 0 {
				wait = a.cfg.BusyWait
			}
			return st, out, &oauth.RateLimited{RetryAfter: wait,
				Detail: "the Admin workbook is locked or busy (open for editing elsewhere?): " + ge.Error()}
		case st == 404 || ge.is("itemNotFound", "notFoundUncategorized"):
			a.mu.Lock()
			a.wb, a.session = "", ""
			a.mu.Unlock()
			return st, out, a.fail(fmt.Errorf("admin_excel: %w: %v", ErrWorkbook, ge))
		}
		return st, out, fmt.Errorf("admin_excel: %s %s: %w", method, path, ge)
	}
	return 0, nil, errors.New("admin_excel: unreachable")
}

// table is the header and every row, with each row's table index.
type table struct {
	headers []string // record keys by column position ("" for an unknown column)
	rows    []row
}

type row struct {
	index  int
	values []any
	rec    adapters.Record
}

func (a *Adapter) read(ctx context.Context) (table, error) {
	t := "/tables/" + url.PathEscape(a.cfg.Table)
	st, hdr, err := a.call(ctx, "GET", t+"/headerRowRange?$select=values", nil)
	if err != nil {
		return table{}, err
	}
	_ = st
	hv, _ := hdr["values"].([]any)
	if len(hv) == 0 {
		return table{}, a.fail(fmt.Errorf("admin_excel: %w: the table has no header row", ErrWorkbook))
	}
	cells, _ := hv[0].([]any)
	var tb table
	seen := map[string]bool{}
	for _, c := range cells {
		k := Columns[strings.TrimSpace(fmt.Sprint(c))]
		tb.headers = append(tb.headers, k)
		seen[k] = true
	}
	if !seen["ref"] || !seen["status"] {
		return table{}, a.fail(fmt.Errorf("admin_excel: %w: the table has no Ref or Status column", ErrWorkbook))
	}
	next := t + "/rows"
	for page := 0; next != "" && page < 50; page++ {
		_, body, err := a.call(ctx, "GET", next, nil)
		if err != nil {
			return table{}, err
		}
		list, _ := body["value"].([]any)
		for _, x := range list {
			m, _ := x.(map[string]any)
			vals, _ := m["values"].([]any)
			if len(vals) == 0 {
				continue
			}
			cells, _ := vals[0].([]any)
			idx, _ := m["index"].(float64)
			tb.rows = append(tb.rows, row{index: int(idx), values: cells, rec: tb.record(cells)})
		}
		next = ""
		if nl := str(body, "@odata.nextLink"); nl != "" {
			wb, _ := a.workbook(ctx)
			if !strings.HasPrefix(nl, a.cfg.Base+wb+"/") {
				return table{}, errors.New("admin_excel: a next-page link outside the workbook was not followed")
			}
			next = strings.TrimPrefix(nl, a.cfg.Base+wb)
		}
	}
	if next != "" {
		// A partial table could hide our own row from Find: refuse it.
		return table{}, a.fail(errors.New("admin_excel: the table has more pages than are read; nothing was matched"))
	}
	return tb, nil
}

func (tb table) record(cells []any) adapters.Record {
	r := adapters.Record{}
	for i, k := range tb.headers {
		if k == "" || i >= len(cells) {
			continue
		}
		r[k] = cell(k, cells[i])
	}
	r["id"] = r["ref"]
	return r
}

// cell turns an Excel value into the string Counterfoil wrote: a date
// serial in a date column back to yyyy-mm-dd, a number without its ".0".
func cell(key string, v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return core.SheetUntext(x)
	case bool:
		return strconv.FormatBool(x)
	case float64:
		if dateKeys[key] && x > 0 && x < 2958466 {
			d := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC).Add(time.Duration(math.Floor(x)) * 24 * time.Hour)
			return d.Format("2006-01-02")
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

func (tb table) byRef(ref string) []row {
	var out []row
	for _, r := range tb.rows {
		if ref == "" || str(r.rec, "ref") == ref {
			out = append(out, r)
		}
	}
	return out
}

// List returns the rows whose Ref is ref (every row when ref is "").
func (a *Adapter) List(ctx context.Context, _ string, ref string) ([]adapters.Record, error) {
	tb, err := a.read(ctx)
	if err != nil {
		return nil, err
	}
	var out []adapters.Record
	for _, r := range tb.byRef(ref) {
		out = append(out, r.rec)
	}
	return out, nil
}

func isAdd(action string) bool { return action == ActIssue || action == ActRevoke }

// rowRef is the Ref of the row an intent is about: our own for a new row,
// the issued row's for an update or a cancellation.
func rowRef(in core.Intent) string {
	if isAdd(in.Action) {
		return core.Short(in.Key)
	}
	return str(in.Args, "ref")
}

// written lists the args this intent writes to the row, ours only.
func written(in core.Intent) map[string]string {
	out := map[string]string{}
	for k, v := range in.Args {
		if !ours[k] || k == "ref" {
			continue
		}
		if !isAdd(in.Action) && k == "employee_id" {
			continue // an update names the row's associate; it does not change it
		}
		out[k] = fmt.Sprint(v)
	}
	return out
}

func matches(rec adapters.Record, w map[string]string) []string {
	var diffs []string
	for k, v := range w {
		if str(rec, k) != v {
			diffs = append(diffs, k)
		}
	}
	return diffs
}

// Find looks for the intent's row before anything is written: a new row
// carrying our Ref, or (for an update) the issued row already holding the
// values. Two rows with one Ref are a conflict (F6): nothing is written.
func (a *Adapter) Find(ctx context.Context, in core.Intent) (adapters.Record, bool, error) {
	if _, ok := a.contract.Spec(in.Action); !ok {
		return nil, false, fmt.Errorf("admin_excel: action %q is not in the contract", in.Action)
	}
	tb, err := a.read(ctx)
	if err != nil {
		return nil, false, err
	}
	rows := tb.byRef(rowRef(in))
	switch {
	case len(rows) > 1:
		return nil, false, fmt.Errorf("admin_excel: %d rows carry Ref %s: %w", len(rows), rowRef(in), adapters.ErrConflict)
	case len(rows) == 0:
		return nil, false, nil
	case isAdd(in.Action):
		return rows[0].rec, true, nil
	case len(matches(rows[0].rec, written(in))) == 0:
		return rows[0].rec, true, nil // the update already stands: nothing to write
	}
	return nil, false, nil
}

// Send writes once: a new row at the end of the table (Counterfoil's
// columns; Admin's left null), or Counterfoil's cells of the issued row.
func (a *Adapter) Send(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	if _, ok := a.contract.Spec(in.Action); !ok {
		return adapters.Reply{}, fmt.Errorf("admin_excel: action %q is not in the contract", in.Action)
	}
	for k := range in.Args {
		if !ours[k] {
			return adapters.Reply{}, fmt.Errorf("admin_excel: %q is not one of Counterfoil's columns: nothing was written", k)
		}
	}
	tb, err := a.read(ctx)
	if err != nil {
		return adapters.Reply{}, err
	}
	ref := rowRef(in)
	rows := tb.byRef(ref)
	if len(rows) > 1 {
		return adapters.Reply{}, fmt.Errorf("admin_excel: %d rows carry Ref %s: %w", len(rows), ref, adapters.ErrConflict)
	}
	w := written(in)
	t := "/tables/" + url.PathEscape(a.cfg.Table)
	if isAdd(in.Action) {
		if len(rows) == 1 {
			// Found again just before writing: never a second row.
			return adapters.Reply{Status: 200, ID: ref, Body: map[string]any{"found": true}}, nil
		}
		vals := make([]any, len(tb.headers))
		for i, k := range tb.headers {
			switch {
			case k == "ref":
				vals[i] = ref
			case ours[k]:
				if v, ok := w[k]; ok {
					vals[i] = core.SheetText(v)
				}
			}
		}
		st, _, err := a.call(ctx, "POST", t+"/rows", map[string]any{"values": []any{vals}})
		if err != nil {
			return adapters.Reply{Status: st}, err
		}
		return adapters.Reply{Status: st, ID: ref}, nil
	}
	if len(rows) == 0 {
		return adapters.Reply{}, fmt.Errorf("admin_excel: no row carries Ref %s (deleted, or its Ref was edited): nothing was written", ref)
	}
	r := rows[0]
	if want := str(in.Args, "employee_id"); want != "" && str(r.rec, "employee_id") != want {
		return adapters.Reply{}, fmt.Errorf("admin_excel: the row with Ref %s belongs to another associate: %w", ref, adapters.ErrConflict)
	}
	// The row's address now, and its Ref checked again in the same read:
	// Admin may have sorted the table since the rows were listed.
	_, rng, err := a.call(ctx, "GET", fmt.Sprintf("%s/rows/itemAt(index=%d)/range?$select=address,values", t, r.index), nil)
	if err != nil {
		return adapters.Reply{}, err
	}
	addr := str(rng, "address")
	rv, _ := rng["values"].([]any)
	var now []any
	if len(rv) > 0 {
		now, _ = rv[0].([]any)
	}
	if str(tb.record(now), "ref") != ref || addr == "" {
		return adapters.Reply{}, &oauth.RateLimited{RetryAfter: time.Second, Detail: "the table moved under us (sorted or edited); nothing was written"}
	}
	sheet, cells, err := splitAddress(addr)
	if err != nil {
		return adapters.Reply{}, err
	}
	vals := make([]any, len(tb.headers))
	for i, k := range tb.headers {
		if v, ok := w[k]; ok && ours[k] {
			vals[i] = core.SheetText(v)
		}
	}
	p := "/worksheets/" + url.PathEscape(sheet) + "/range(address='" + url.PathEscape(cells) + "')"
	st, _, err := a.call(ctx, "PATCH", p, map[string]any{"values": []any{vals}})
	if err != nil {
		return adapters.Reply{Status: st}, err
	}
	return adapters.Reply{Status: st, ID: ref}, nil
}

// splitAddress splits "Sheet1!A5:P5" (or "'Seat Requests'!A5:P5").
func splitAddress(addr string) (string, string, error) {
	i := strings.LastIndexByte(addr, '!')
	if i <= 0 {
		return "", "", fmt.Errorf("admin_excel: unexpected range address %q", addr)
	}
	sheet := addr[:i]
	if len(sheet) >= 2 && sheet[0] == '\'' && sheet[len(sheet)-1] == '\'' {
		sheet = strings.ReplaceAll(sheet[1:len(sheet)-1], "''", "'")
	}
	return sheet, addr[i+1:], nil
}

// ReadBack reads the table and grades the intent's row:
//   - a new row: exactly one row carries our Ref and holds our values:
//     applied, attributed (the Ref is ours);
//   - an update: the issued row holds the values written: applied,
//     attributed; other values: not applied;
//   - no row with the Ref (deleted, or the Ref edited: F1, F3) is
//     not applied for a new row and unknown for an update; two or more
//     rows are unknown (F6). Counterfoil never re-adds or picks one.
func (a *Adapter) ReadBack(ctx context.Context, in core.Intent, _ adapters.Reply) (adapters.Verdict, error) {
	if _, ok := a.contract.Spec(in.Action); !ok {
		return adapters.Verdict{}, fmt.Errorf("admin_excel: action %q is not in the contract", in.Action)
	}
	tb, err := a.read(ctx)
	if err != nil {
		return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
	}
	ref := rowRef(in)
	rows := tb.byRef(ref)
	switch {
	case len(rows) > 1:
		return adapters.Verdict{State: adapters.StateUnknown, Note: fmt.Sprintf("%d rows carry Ref %s; Counterfoil never picks one", len(rows), ref)}, nil
	case len(rows) == 0 && isAdd(in.Action):
		return adapters.Verdict{State: adapters.StateNotApplied, Note: "no row in the Admin sheet carries our Ref"}, nil
	case len(rows) == 0:
		return adapters.Verdict{State: adapters.StateUnknown, Note: "no row carries Ref " + ref + ": deleted, or its Ref was edited"}, nil
	}
	if d := matches(rows[0].rec, written(in)); len(d) > 0 {
		return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: ref,
			Note: "the row carrying Ref " + ref + " holds other values in " + strings.Join(d, ", ")}, nil
	}
	note := "the row carrying our Ref holds Counterfoil's values"
	if !isAdd(in.Action) {
		note = "the row carrying Ref " + ref + " holds the values this change wrote"
	}
	return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: ref, Note: note}, nil
}

// Health reports the delegated sign-in and the last workbook error; it
// makes no Graph call.
func (a *Adapter) Health(context.Context) adapters.Health {
	h := adapters.Health{Mode: a.contract.Mode, CheckedAt: time.Now().UTC()}
	if a.auth == nil {
		h.Detail = "no delegated sign-in configured (run cfoil auth m365; " + strings.Join(a.contract.Env, ", ") + ")"
		return h
	}
	h.OK, h.Detail = a.auth.Health()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lastErr != "" {
		h.OK = false
		h.Detail = "the Admin sheet cannot be read: " + a.lastErr + "; requests wait as pending"
	}
	return h
}
