package hris

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testKey = "test-key-not-secret"

func newTestServer(t *testing.T) (*Store, *httptest.Server) {
	t.Helper()
	a := seed()
	r := a["90001"]
	r.Raw = map[string]string{ColID: "90001", ColName: "Asha Example"}
	r.DOB = day(1992, 2, 29)
	a["90001"] = r
	s := NewStore(a, fakeClock(day(2026, 12, 4)))
	quality := []Issue{{AssociateID: "90002", Column: ColDOB, Problem: problemMissing}}
	srv := httptest.NewServer(NewServer(s, testKey, quality))
	t.Cleanup(srv.Close)
	return s, srv
}

func post(t *testing.T, url, key, body string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("api_key", key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d, want 200", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestServerWrongKeyIsStatusZeroInside200(t *testing.T) {
	_, srv := newTestServer(t)
	out := post(t, srv.URL+"/darwinbox/api/employee", "wrong", `{"associate_id":"90001"}`)
	if out["status"] != float64(0) || out["message"] == "" {
		t.Fatalf("out = %v", out)
	}
	c := NewClient(srv.URL+"/darwinbox", "wrong", srv.Client())
	_, err := c.Get(context.Background(), "90001")
	var re *RemoteError
	if !errors.As(err, &re) || re.Message == "" {
		t.Fatalf("err = %#v, want *RemoteError", err)
	}
}

func TestServerBadBodyAndUnknownID(t *testing.T) {
	_, srv := newTestServer(t)
	for _, body := range []string{`{`, `{"associate_id":"nope"}`, `{}`} {
		if out := post(t, srv.URL+"/darwinbox/api/employee", testKey, body); out["status"] != float64(0) {
			t.Fatalf("body %s: out = %v", body, out)
		}
	}
	if out := post(t, srv.URL+"/darwinbox/api/employees/delta", testKey, `{"updated_since":"yesterday"}`); out["status"] != float64(0) {
		t.Fatalf("out = %v", out)
	}
}

func TestServerGetIs405(t *testing.T) {
	_, srv := newTestServer(t)
	for _, p := range []string{"/darwinbox/api/employee", "/darwinbox/api/employees/delta", "/darwinbox/api/anything"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s = %d, want 405", p, resp.StatusCode)
		}
	}
}

func TestClientRoundTrip(t *testing.T) {
	s, srv := newTestServer(t)
	c := NewClient(srv.URL+"/darwinbox", testKey, srv.Client())
	ctx := context.Background()

	got, err := c.Get(ctx, "90001")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := s.Get("90001")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Get:\n got %+v\nwant %+v", got, want)
	}

	since := s.UpdatedAt("90001")
	out := post(t, srv.URL+"/darwinbox/api/demo/withdraw", testKey, `{"associate_id":"90002"}`)
	if out["status"] != float64(1) || out["stand_in"] != true {
		t.Fatalf("demo out = %v", out)
	}
	out = post(t, srv.URL+"/darwinbox/api/demo/approve_separation", testKey,
		`{"associate_id":"90003","approved_on":"2026-12-04","exit":"2027-01-31"}`)
	if out["status"] != float64(1) {
		t.Fatalf("demo out = %v", out)
	}
	out = post(t, srv.URL+"/darwinbox/api/demo/withdraw", testKey, `{"associate_id":"90001"}`)
	if out["status"] != float64(0) {
		t.Fatalf("withdraw Active should fail: %v", out)
	}

	delta, err := c.Delta(ctx, since)
	if err != nil {
		t.Fatal(err)
	}
	if want := s.Delta(since); !reflect.DeepEqual(delta, want) || len(delta) != 2 || delta[1].ID != "90003" {
		t.Fatalf("Delta:\n got %+v\nwant %+v", delta, want)
	}
	if !delta[1].DateOfExit.Equal(time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("exit = %v", delta[1].DateOfExit)
	}
}

func TestServerQualityReport(t *testing.T) {
	_, srv := newTestServer(t)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/darwinbox/_standin/quality", nil)
	req.Header.Set("api_key", testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Status int     `json:"status"`
		Data   []Issue `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Status != 1 || len(out.Data) != 1 || out.Data[0].AssociateID != "90002" {
		t.Fatalf("out = %+v", out)
	}
}

func TestDeltaItemsCarryUpdatedAt(t *testing.T) {
	s, srv := newTestServer(t)
	since := s.UpdatedAt("90001")
	_ = s.SetDOJ("90002", day(2026, 12, 20))
	out := post(t, srv.URL+"/darwinbox/api/employees/delta", testKey,
		`{"updated_since":"`+since.Format(time.RFC3339Nano)+`"}`)
	items, _ := out["data"].([]any)
	if len(items) != 1 {
		t.Fatalf("data = %v", out["data"])
	}
	if got := items[0].(map[string]any)["updated_at"]; got != s.UpdatedAt("90002").Format(time.RFC3339Nano) {
		t.Fatalf("updated_at = %v, want %v", got, s.UpdatedAt("90002"))
	}
	delta, err := NewClient(srv.URL+"/darwinbox", testKey, srv.Client()).Delta(context.Background(), since)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta) != 1 || !delta[0].UpdatedAt.Equal(s.UpdatedAt("90002")) {
		t.Fatalf("client delta = %+v", delta)
	}
}

// The stand-in's offer write-back: an accepted offer for a new candidate
// creates a Pending associate with the DOJ (which the delta then shows,
// so intake raises joiner.pending), and carries the offer's reference and
// signed document hash for read-back. A non-candidate is refused inside 200.
func TestServerOfferUpdateCreatesPendingJoiner(t *testing.T) {
	s, srv := newTestServer(t)
	body := `{"associate_id":"77001","offer_ref":"OFFER-77001-1","offer_status":"accepted","name":"Ravi Example",
	  "doj":"2027-01-11","location":"Gurugram","manager_id":"EMP-0870","personal_email":"ravi@mail.example",
	  "document_sha256":"` + strings.Repeat("ab", 32) + `"}`
	out := post(t, srv.URL+"/darwinbox/api/offers/update", testKey, body)
	if out["status"] != float64(1) {
		t.Fatalf("out = %v", out)
	}
	a, ok := s.Get("77001")
	if !ok || a.Status != "Pending" || a.DOJ.Format(time.DateOnly) != "2027-01-11" || a.OfferRef != "OFFER-77001-1" ||
		a.OfferStatus != "accepted" || a.OfferDocumentSHA256 != strings.Repeat("ab", 32) || a.PersonalEmail != "ravi@mail.example" {
		t.Fatalf("record = %+v", a)
	}
	if d := s.Delta(time.Time{}); len(d) == 0 || d[len(d)-1].ID != "77001" {
		t.Fatal("the write-back is not in the delta")
	}
	out = post(t, srv.URL+"/darwinbox/api/offers/update", testKey, strings.Replace(body, "77001", "90001", 2))
	if out["status"] != float64(0) {
		t.Fatalf("an offer written onto an active employee was accepted: %v", out)
	}
	out = post(t, srv.URL+"/darwinbox/api/offers/update", testKey, `{"associate_id":"77002","offer_ref":"x"}`)
	if out["status"] != float64(0) {
		t.Fatalf("an incomplete write-back was accepted: %v", out)
	}
}

// The write-back never rebinds someone else's record: an existing record
// is updated only when it already carries the same offer reference.
func TestStoreAcceptOfferNeverRebinds(t *testing.T) {
	s := NewStore(seed(), fakeClock(day(2026, 12, 4)))
	u := OfferUpdate{ID: "90002", OfferRef: "OFFER-90002-1", OfferStatus: "accepted", Name: "Someone Else",
		DOJ: day(2027, 1, 11), DocumentSHA256: strings.Repeat("cd", 32)}
	if err := s.AcceptOffer(u); err == nil {
		t.Fatal("an offer was written onto a pending record that carries no offer reference")
	}
	if a, _ := s.Get("90002"); a.Name != "Ravi Sample" || a.OfferRef != "" {
		t.Fatalf("the refused write changed the record: %+v", a)
	}
	u.ID, u.OfferRef = "77005", "OFFER-77005-1"
	if err := s.AcceptOffer(u); err != nil {
		t.Fatal(err)
	}
	u.Location = "Pune"
	if err := s.AcceptOffer(u); err != nil {
		t.Fatalf("the same offer written again: %v", err)
	}
	u.OfferRef = "OFFER-77005-9"
	if err := s.AcceptOffer(u); err == nil {
		t.Fatal("a different offer rebound the record")
	}
	if a, _ := s.Get("77005"); a.OfferRef != "OFFER-77005-1" || a.Location != "Pune" {
		t.Fatalf("record %+v", a)
	}
}
