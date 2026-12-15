package mocksrv

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// The stand-in sheet stores a value that would start a formula as text
// (Excel's apostrophe marker), as the real workbook does, and reads it
// back as the value that was written.
func TestSheetStoresFormulaStartsAsText(t *testing.T) {
	s, err := New(t.TempDir(), filepath.Join("..", "..", "rules", "employees.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	post := func(path string, b map[string]any) map[string]any {
		raw, _ := json.Marshal(b)
		req, _ := http.NewRequest("POST", srv.URL+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Client-Ref", "abc123")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	evil := map[string]any{"employee_id": "59729", "type": "Issue", "name": `=HYPERLINK("http://x.example","y")`,
		"location": "+1", "unit": "@SUM(A1)", "request_note": "-2", "request": "Open"}
	rec := post("/cards/requests", evil)
	id, _ := rec["id"].(string)
	if rec["name"] != evil["name"] || rec["location"] != "+1" {
		t.Fatalf("read back = %v", rec)
	}
	stored := s.services["sheet"].Records[id]
	for _, k := range []string{"name", "location", "unit", "request_note"} {
		if v, _ := stored[k].(string); v != "'"+evil[k].(string) {
			t.Errorf("stored %s = %q: a formula start was not marked as text", k, v)
		}
	}
	up := post("/cards/requests/update", map[string]any{"ref": "abc123", "employee_id": "59729", "request_note": "=1+1"})
	if up["request_note"] != "=1+1" || s.services["sheet"].Records[id]["request_note"] != "'=1+1" {
		t.Fatalf("update: read %v, stored %v", up["request_note"], s.services["sheet"].Records[id]["request_note"])
	}
}
