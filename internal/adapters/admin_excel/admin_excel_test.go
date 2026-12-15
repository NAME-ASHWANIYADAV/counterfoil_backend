package admin_excel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/adapters/oauth/oauthtest"
	"counterfoil/internal/core"
)

// The table's header: Counterfoil's columns, Admin's, and one column
// neither knows (left null).
var header = []any{"Ref", "Type", "Associate ID", "Name", "Date", "Location", "Unit", "Requested On", "Request",
	"Request Note", "Status", "Seat No", "Card No", "Done By", "Done On", "Admin Note", "Comments"}

const (
	siteID  = "contoso.sharepoint.com,2C712604-1370-44E7-A1F5-426573FDA80A,2D2244C3-251A-49EA-93A8-39E1C3A060FE"
	driveID = "b!BCZxLHATQ"
	itemID  = "01BYE5RZ6QN3ZWBTUFOFD3GSPGOHDJD36K"
)

// fakeWorkbook mimics the documented Graph workbook endpoints on one table
// on "Sheet1" (header in row 1). Admin may sort it at any moment.
type fakeWorkbook struct {
	*httptest.Server
	mu         sync.Mutex
	tok        *oauthtest.Server
	rows       [][]any // in sheet order
	sessions   int
	session    string
	expire     bool // the next sessionful request: invalidSessionReCreatable
	locked     int  // requests answered 409 accessConflict
	gone       bool // the file was moved
	patches    int
	adds       int
	afterList  func() // runs after a rows list (Admin sorting meanwhile)
	deletes    int
	written    [][]any // the values as sent, before Excel reads them
	addThen5xx int     // row adds that land and then answer this status (no inner code)
	pageSize   int     // rows per list page (0: every row on one page)
}

// excelStore is what Excel does with written values: a string starting
// with = + - @ is a formula unless it starts with the apostrophe text
// marker, which is not part of the cell's value. A live formula is kept
// as "FORMULA:" so a test can see it.
func excelStore(vals []any) []any {
	out := make([]any, len(vals))
	for i, v := range vals {
		s, ok := v.(string)
		switch {
		case !ok:
			out[i] = v
		case strings.HasPrefix(s, "'"):
			out[i] = s[1:]
		case s != "" && strings.ContainsRune("=+-@", rune(s[0])):
			out[i] = "FORMULA:" + s
		default:
			out[i] = s
		}
	}
	return out
}

func newFake(t *testing.T) *fakeWorkbook {
	f := &fakeWorkbook{tok: oauthtest.New(t)}
	wb := "/v1.0/drives/" + driveID + "/items/" + itemID + "/workbook"
	rangeRe := regexp.MustCompile(`^` + regexp.QuoteMeta(wb) + `/worksheets/Sheet1/range\(address='A(\d+):Q(\d+)'\)$`)
	itemAtRe := regexp.MustCompile(`^` + regexp.QuoteMeta(wb) + `/tables/Requests/rows/itemAt\(index=(\d+)\)/range$`)
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		w.Header().Set("Content-Type", "application/json")
		answer := func(st int, v any) {
			w.WriteHeader(st)
			_ = json.NewEncoder(w).Encode(v)
		}
		gerr := func(st int, code, inner string) {
			answer(st, map[string]any{"error": map[string]any{"code": code, "message": "fake " + inner,
				"innerError": map[string]any{"code": inner}}})
		}
		defer func() {
			after := f.afterList
			isList := r.Method == "GET" && r.URL.Path == wb+"/tables/Requests/rows"
			f.mu.Unlock()
			if isList && after != nil {
				after()
			}
		}()
		if r.Header.Get("Authorization") != "Bearer "+f.tok.Current() {
			gerr(401, "InvalidAuthenticationToken", "")
			return
		}
		if r.Method == "DELETE" {
			f.deletes++
			gerr(400, "invalidRequest", "")
			return
		}
		p := r.URL.Path
		switch {
		case p == "/v1.0/sites/contoso.sharepoint.com:/sites/Admin":
			answer(200, map[string]any{"id": siteID})
			return
		case p == "/v1.0/sites/"+siteID+"/drive/root:/Shared Documents/Seat Requests.xlsx":
			if f.gone {
				gerr(404, "itemNotFound", "")
				return
			}
			answer(200, map[string]any{"id": itemID, "parentReference": map[string]any{"driveId": driveID}})
			return
		case p == wb+"/createSession":
			f.sessions++
			f.session = fmt.Sprintf("session-%d", f.sessions)
			answer(201, map[string]any{"id": f.session, "persistChanges": true})
			return
		}
		if !strings.HasPrefix(p, wb) {
			gerr(404, "itemNotFound", "")
			return
		}
		if f.gone {
			gerr(404, "itemNotFound", "")
			return
		}
		if s := r.Header.Get("workbook-session-id"); s != "" {
			if f.expire {
				f.expire = false
				gerr(404, "itemNotFound", "invalidSessionReCreatable")
				return
			}
			if s != f.session {
				gerr(404, "itemNotFound", "invalidSessionReCreatable")
				return
			}
		}
		if f.locked > 0 {
			f.locked--
			gerr(409, "conflict", "accessConflict")
			return
		}
		switch {
		case r.Method == "GET" && p == wb+"/tables/Requests/headerRowRange":
			answer(200, map[string]any{"address": "Sheet1!A1:Q1", "values": []any{header}})
		case r.Method == "GET" && p == wb+"/tables/Requests/rows":
			var out []any
			skip := 0
			fmt.Sscan(r.URL.Query().Get("$skip"), &skip)
			for i, row := range f.rows {
				if i < skip || (f.pageSize > 0 && i >= skip+f.pageSize) {
					continue
				}
				out = append(out, map[string]any{"index": i, "values": []any{row}})
			}
			body := map[string]any{"value": out}
			if f.pageSize > 0 && skip+f.pageSize < len(f.rows) {
				body["@odata.nextLink"] = fmt.Sprintf("http://%s%s/tables/Requests/rows?$skip=%d", r.Host, strings.ReplaceAll(wb, "!", "%21"), skip+f.pageSize)
			}
			answer(200, body)
		case r.Method == "POST" && p == wb+"/tables/Requests/rows":
			var b struct{ Values [][]any }
			_ = json.NewDecoder(r.Body).Decode(&b)
			if len(b.Values) != 1 || len(b.Values[0]) != len(header) {
				gerr(400, "invalidArgument", "")
				return
			}
			f.adds++
			f.written = append(f.written, b.Values[0])
			f.rows = append(f.rows, excelStore(b.Values[0]))
			if f.addThen5xx != 0 {
				answer(f.addThen5xx, map[string]any{"error": map[string]any{"code": "badGateway", "message": "fake"}})
				f.addThen5xx = 0
				return
			}
			answer(201, map[string]any{"index": len(f.rows) - 1, "values": b.Values})
		case r.Method == "GET" && itemAtRe.MatchString(p):
			var i int
			fmt.Sscan(itemAtRe.FindStringSubmatch(p)[1], &i)
			if i >= len(f.rows) {
				gerr(404, "itemNotFound", "")
				return
			}
			answer(200, map[string]any{"address": fmt.Sprintf("Sheet1!A%d:Q%d", i+2, i+2), "values": []any{f.rows[i]}})
		case r.Method == "PATCH" && rangeRe.MatchString(p):
			m := rangeRe.FindStringSubmatch(p)
			var i int
			fmt.Sscan(m[1], &i)
			var b struct{ Values [][]any }
			_ = json.NewDecoder(r.Body).Decode(&b)
			if m[1] != m[2] || i-2 >= len(f.rows) || len(b.Values) != 1 {
				gerr(400, "invalidArgument", "")
				return
			}
			f.patches++
			f.written = append(f.written, b.Values[0])
			for c, v := range excelStore(b.Values[0]) {
				if v != nil { // null leaves the cell as it is
					f.rows[i-2][c] = v
				}
			}
			answer(200, map[string]any{"address": m[0]})
		default:
			gerr(400, "invalidRequest", r.Method+" "+p)
		}
	}))
	t.Cleanup(func() {
		f.Close()
		if f.deletes > 0 {
			t.Errorf("the adapter sent %d DELETE requests; it must never delete", f.deletes)
		}
	})
	return f
}

// sortBy sorts the sheet the way Admin would (by a column, descending).
func (f *fakeWorkbook) reverse() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, j := 0, len(f.rows)-1; i < j; i, j = i+1, j-1 {
		f.rows[i], f.rows[j] = f.rows[j], f.rows[i]
	}
}

func (f *fakeWorkbook) col(ref, name string) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := -1
	for i, h := range header {
		if h == name {
			c = i
		}
	}
	for _, r := range f.rows {
		if r[0] == ref {
			return r[c]
		}
	}
	return "<no row>"
}

func (f *fakeWorkbook) set(ref, name string, v any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, h := range header {
		if h == name {
			for _, r := range f.rows {
				if r[0] == ref {
					r[i] = v
				}
			}
		}
	}
}

var ctx = context.Background()

func newAdapter(t *testing.T, f *fakeWorkbook) *Adapter {
	c, err := adapters.LoadContract(filepath.Join("..", "..", "..", "integrations", "contracts.real", "admin_excel.json"))
	if err != nil {
		t.Fatal(err)
	}
	ad, err := New(Config{Base: f.URL + "/v1.0", Site: "contoso.sharepoint.com:/sites/Admin",
		Path: "Shared Documents/Seat Requests.xlsx"}, c, f.tok.Manager(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return ad
}

// synthetic joiner; the values are made up.
func issue(emp string) core.Intent {
	args := map[string]any{"employee_id": emp, "type": "Issue", "name": "Asha Verma", "date": "2027-01-04",
		"location": "Gurugram", "unit": "Hotels", "requested_on": "2026-12-15", "request": "Open", "request_note": ""}
	return core.Intent{Key: core.IntentKey("JOIN-"+emp, "seat_card", ActIssue, args), CaseID: "JOIN-" + emp, Action: ActIssue, Args: args}
}

func update(of core.Intent, date string) core.Intent {
	args := map[string]any{"employee_id": of.Args["employee_id"], "ref": core.Short(of.Key), "date": date,
		"request": "Changed", "request_note": "joining date moved"}
	return core.Intent{Key: core.IntentKey(of.CaseID, "seat_card_update", ActUpdate, args), CaseID: of.CaseID, Action: ActUpdate, Args: args}
}

func TestIssueAddsOneRowWithOnlyOurColumns(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	in := issue("59729")
	if _, found, err := ad.Find(ctx, in); err != nil || found {
		t.Fatalf("find before: %v %v", found, err)
	}
	if _, err := ad.Send(ctx, in); err != nil {
		t.Fatal(err)
	}
	ref := core.Short(in.Key)
	for _, adminCol := range []string{"Status", "Seat No", "Card No", "Done By", "Done On", "Admin Note", "Comments"} {
		if v := f.col(ref, adminCol); v != nil {
			t.Errorf("column %s = %v; Counterfoil wrote a column that is not its own", adminCol, v)
		}
	}
	if f.col(ref, "Associate ID") != "59729" || f.col(ref, "Request") != "Open" {
		t.Fatalf("row = %v", f.rows[0])
	}
	v, err := ad.ReadBack(ctx, in, adapters.Reply{})
	if err != nil || v.State != adapters.StateApplied || v.Evidence != core.EvAttributed || v.ExternalRef != ref {
		t.Fatalf("readback = %+v %v", v, err)
	}
	// A retry finds the row: never a second one.
	if _, found, _ := ad.Find(ctx, in); !found {
		t.Fatal("Find did not find the row it added")
	}
	if _, err := ad.Send(ctx, in); err != nil || f.adds != 1 {
		t.Fatalf("second send: adds = %d, err = %v", f.adds, err)
	}
}

// Admin's columns are read back as Counterfoil wrote them: a number
// without ".0", a date serial as yyyy-mm-dd.
func TestAdminColumnsReadBack(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	in := issue("59729")
	_, _ = ad.Send(ctx, in)
	ref := core.Short(in.Key)
	f.set(ref, "Status", "Done")
	f.set(ref, "Seat No", 412.0)
	f.set(ref, "Card No", "C-0091")
	f.set(ref, "Done On", 45658.0) // 2025-01-01
	recs, err := ad.List(ctx, ActIssue, ref)
	if err != nil || len(recs) != 1 {
		t.Fatalf("list = %v %v", recs, err)
	}
	r := recs[0]
	if r["status"] != "Done" || r["seat_no"] != "412" || r["card_no"] != "C-0091" || r["done_on"] != "2025-01-01" || r["id"] != ref {
		t.Fatalf("record = %v", r)
	}
}

// F2: Admin sorts the table; the update still lands on the row with the
// Ref, and only Counterfoil's cells change.
func TestUpdateFindsTheRowByRefAfterASort(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	a, b := issue("59729"), issue("61002")
	_, _ = ad.Send(ctx, a)
	_, _ = ad.Send(ctx, b)
	f.set(core.Short(a.Key), "Status", "Done")
	f.set(core.Short(a.Key), "Seat No", "G-12")
	f.reverse()
	up := update(a, "2027-01-11")
	if _, found, _ := ad.Find(ctx, up); found {
		t.Fatal("the update was found before it was written")
	}
	if _, err := ad.Send(ctx, up); err != nil {
		t.Fatal(err)
	}
	ra, rb := core.Short(a.Key), core.Short(b.Key)
	if f.col(ra, "Date") != "2027-01-11" || f.col(ra, "Request") != "Changed" || f.col(ra, "Seat No") != "G-12" || f.col(ra, "Status") != "Done" {
		t.Fatalf("updated row: date %v request %v seat %v status %v", f.col(ra, "Date"), f.col(ra, "Request"), f.col(ra, "Seat No"), f.col(ra, "Status"))
	}
	if f.col(rb, "Date") != "2027-01-04" || f.col(rb, "Request") != "Open" {
		t.Fatal("the other joiner's row changed")
	}
	if v, _ := ad.ReadBack(ctx, up, adapters.Reply{}); v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Fatalf("readback = %+v", v)
	}
	if _, found, _ := ad.Find(ctx, up); !found {
		t.Fatal("the written update was not found: a retry would write again")
	}
}

// A sort between reading the rows and writing: nothing is written, and
// the kernel is asked to retry (it finds first).
func TestSortDuringTheUpdateWritesNothing(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	a, b := issue("59729"), issue("61002")
	_, _ = ad.Send(ctx, a)
	_, _ = ad.Send(ctx, b)
	f.afterList = func() { f.reverse(); f.afterList = nil }
	_, err := ad.Send(ctx, update(b, "2027-01-18"))
	var rl *oauth.RateLimited
	if !errors.As(err, &rl) || f.patches != 0 {
		t.Fatalf("err = %v, patches = %d", err, f.patches)
	}
	if _, err := ad.Send(ctx, update(b, "2027-01-18")); err != nil || f.col(core.Short(b.Key), "Date") != "2027-01-18" {
		t.Fatalf("retry: %v", err)
	}
}

// F5: the workbook is open for editing elsewhere (accessConflict):
// nothing is resent now; the kernel queues the intent.
func TestLockedWorkbookIsQueuedNotResent(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	f.locked = 1
	_, err := ad.Send(ctx, issue("59729"))
	var rl *oauth.RateLimited
	if !errors.As(err, &rl) || rl.RetryAfter.Seconds() != 30 || f.adds != 0 {
		t.Fatalf("err = %v, adds = %d", err, f.adds)
	}
	if _, err := ad.Send(ctx, issue("59729")); err != nil || f.adds != 1 {
		t.Fatalf("after the lock: %v, adds = %d", err, f.adds)
	}
}

// An expired session is recreated once and the request resumes.
func TestExpiredSessionIsRecreated(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	in := issue("59729")
	_, _ = ad.Send(ctx, in)
	f.expire = true
	if v, _ := ad.ReadBack(ctx, in, adapters.Reply{}); v.State != adapters.StateApplied {
		t.Fatalf("readback after the session expired = %+v", v)
	}
	if f.sessions != 2 {
		t.Fatalf("sessions = %d, want 2", f.sessions)
	}
}

// F6: two rows with one Ref: nothing is written, nothing is picked.
func TestDuplicateRefIsAConflict(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	in := issue("59729")
	_, _ = ad.Send(ctx, in)
	f.rows = append(f.rows, append([]any(nil), f.rows[0]...)) // Admin copied the row
	if _, _, err := ad.Find(ctx, in); !errors.Is(err, adapters.ErrConflict) {
		t.Fatalf("find err = %v", err)
	}
	if _, err := ad.Send(ctx, update(in, "2027-02-01")); !errors.Is(err, adapters.ErrConflict) || f.patches != 0 {
		t.Fatalf("update err = %v patches = %d", err, f.patches)
	}
	if v, _ := ad.ReadBack(ctx, in, adapters.Reply{}); v.State != adapters.StateUnknown {
		t.Fatalf("readback = %+v", v)
	}
}

// F1/F3: the row was deleted (or its Ref edited). An issue reads back not
// applied and is not re-added by the read-back; an update writes nothing.
func TestDeletedRow(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	in := issue("59729")
	_, _ = ad.Send(ctx, in)
	f.rows = nil
	if v, _ := ad.ReadBack(ctx, in, adapters.Reply{}); v.State != adapters.StateNotApplied || f.adds != 1 {
		t.Fatalf("readback = %+v, adds = %d", v, f.adds)
	}
	up := update(in, "2027-01-11")
	if _, err := ad.Send(ctx, up); err == nil || f.patches != 0 {
		t.Fatalf("update of a missing row: %v", err)
	}
	if v, _ := ad.ReadBack(ctx, up, adapters.Reply{}); v.State != adapters.StateUnknown {
		t.Fatalf("update readback = %+v", v)
	}
}

// Admin's columns cannot be written through the adapter.
func TestOnlyOurColumnsAreWritten(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	in := issue("59729")
	in.Args["status"] = "Done"
	if _, err := ad.Send(ctx, in); err == nil || f.adds != 0 {
		t.Fatalf("err = %v, adds = %d", err, f.adds)
	}
}

// F4: the file was moved or deleted: health turns red.
func TestMissingWorkbookTurnsHealthRed(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	if h := ad.Health(ctx); !h.OK || h.Mode != adapters.ModeReal {
		t.Fatalf("health before = %+v", h)
	}
	f.gone = true
	if _, _, err := ad.Find(ctx, issue("59729")); !errors.Is(err, ErrWorkbook) {
		t.Fatalf("err = %v", err)
	}
	if h := ad.Health(ctx); h.OK {
		t.Fatalf("health = %+v", h)
	}
	f.gone = false
	if _, _, err := ad.Find(ctx, issue("59729")); err != nil {
		t.Fatal(err)
	}
	if h := ad.Health(ctx); !h.OK {
		t.Fatalf("health after the file is back = %+v", h)
	}
}

// I2: the service user's sign-in revoked: health red, nothing written.
func TestRevokedSignIn(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	f.tok.Fail("invalid_grant")
	if _, err := ad.Send(ctx, issue("59729")); !errors.Is(err, oauth.ErrGrantRevoked) || f.adds != 0 {
		t.Fatalf("err = %v", err)
	}
	if h := ad.Health(ctx); h.OK {
		t.Fatalf("health = %+v", h)
	}
}

// Values from HRIS or a candidate that start like a formula are written
// as text (apostrophe marker), on a new row and on an update, and still
// read back and match as written.
func TestFormulaStartsAreWrittenAsText(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	in := issue("59729")
	in.Args["name"] = `=HYPERLINK("http://x.example","y")`
	in.Args["location"] = "+1"
	in.Args["unit"] = "@SUM(A1)"
	in.Args["request_note"] = "-2"
	if _, err := ad.Send(ctx, in); err != nil {
		t.Fatal(err)
	}
	ref := core.Short(in.Key)
	for _, col := range []string{"Name", "Location", "Unit", "Request Note"} {
		if v, _ := f.col(ref, col).(string); strings.HasPrefix(v, "FORMULA:") {
			t.Errorf("%s became a live formula: %q", col, v)
		}
	}
	if f.col(ref, "Name") != in.Args["name"] || f.written[0][3] != "'"+in.Args["name"].(string) {
		t.Fatalf("name stored %v, sent %v", f.col(ref, "Name"), f.written[0][3])
	}
	if v, _ := ad.ReadBack(ctx, in, adapters.Reply{}); v.State != adapters.StateApplied {
		t.Fatalf("readback = %+v", v)
	}
	if _, found, _ := ad.Find(ctx, in); !found {
		t.Fatal("the row was not found by Ref")
	}
	up := update(in, "2027-01-11")
	up.Args["request_note"] = "=1+1"
	if _, err := ad.Send(ctx, up); err != nil {
		t.Fatal(err)
	}
	if f.col(ref, "Request Note") != "=1+1" {
		t.Fatalf("update stored %v", f.col(ref, "Request Note"))
	}
	if v, _ := ad.ReadBack(ctx, up, adapters.Reply{}); v.State != adapters.StateApplied {
		t.Fatalf("update readback = %+v", v)
	}
	// A reader that returns the marker still matches the value as written.
	if cell("name", "'+1") != "+1" {
		t.Fatal("a returned text marker was not removed")
	}
}

func TestCellConversion(t *testing.T) {
	for _, c := range []struct {
		key  string
		v    any
		want string
	}{{"date", 45658.0, "2025-01-01"}, {"date", "2027-01-04", "2027-01-04"}, {"seat_no", 12.0, "12"},
		{"seat_no", 12.5, "12.5"}, {"status", nil, ""}, {"employee_id", 59729.0, "59729"}} {
		if got := cell(c.key, c.v); got != c.want {
			t.Errorf("cell(%s, %v) = %q, want %q", c.key, c.v, got, c.want)
		}
	}
}

func TestSplitAddress(t *testing.T) {
	s, c, err := splitAddress("'Seat ''Requests'''!A5:Q5")
	if err != nil || s != "Seat 'Requests'" || c != "A5:Q5" {
		t.Fatalf("%q %q %v", s, c, err)
	}
}

// A row add that lands and then answers 502 or 503 (no inner code) may
// have been applied: the session is recreated, but the add is never sent
// again in place; the caller finds before any new send.
func TestRowAddAnswering5xxIsNotResent(t *testing.T) {
	for _, st := range []int{502, 503} {
		f := newFake(t)
		ad := newAdapter(t, f)
		in := issue("59729")
		f.addThen5xx = st
		if _, err := ad.Send(ctx, in); err == nil {
			t.Fatalf("%d: the send reported success", st)
		}
		if f.adds != 1 {
			t.Fatalf("%d: adds = %d; a row add was sent again without a find", st, f.adds)
		}
		if _, found, err := ad.Find(ctx, in); err != nil || !found {
			t.Fatalf("%d: find after: %v %v", st, found, err)
		}
	}
}

// A table longer than the pages read is an error, never a partial table
// in which Find misses our own row.
func TestTooManyPagesIsAnError(t *testing.T) {
	f := newFake(t)
	ad := newAdapter(t, f)
	for i := 0; i < 60; i++ {
		f.rows = append(f.rows, []any{fmt.Sprintf("r%02d", i), "Issue", "1", "x", "", "", "", "", "Open", "", nil, nil, nil, nil, nil, nil, nil})
	}
	f.pageSize = 1
	in := issue("59729")
	if _, found, err := ad.Find(ctx, in); err == nil {
		t.Fatalf("find over a truncated table: found = %v, no error", found)
	}
	if _, err := ad.Send(ctx, in); err == nil || f.adds != 0 {
		t.Fatalf("send over a truncated table: err = %v, adds = %d", err, f.adds)
	}
}
