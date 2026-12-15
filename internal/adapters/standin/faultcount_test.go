package standin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"counterfoil/internal/adapters/faultcount"
	"counterfoil/internal/core"
)

// records counts what the mock server holds in one collection.
func records(srv string, collection string) func() (int, error) {
	return func() (int, error) {
		resp, err := http.Get(srv + "/" + collection)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		var recs []map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&recs); err != nil {
			return 0, err
		}
		return len(recs), nil
	}
}

// 7.2: fault-injection counts on the stand-ins (internal/mocksrv), one
// action per kind of record (method: faultcount.Method).
func TestFaultCounts(t *testing.T) {
	kinds := []struct {
		action, target, collection string
		args                       func(i int) map[string]any
	}{
		{"itsm.ticket.create", "itsm", "itsm/tickets", func(i int) map[string]any {
			return map[string]any{"employee_id": fmt.Sprintf("EMP-%04d", 5000+i), "type": "laptop_provision", "asset": "tech-dev", "due": "2026-12-20"}
		}},
		{"mail.send", "mail", "mail/messages", func(i int) map[string]any {
			return map[string]any{"employee_id": fmt.Sprintf("EMP-%04d", 5000+i), "type": "joining_formalities", "email": "team@cfoil.example",
				"subject": "Welcome", "body": "Hello", "template_version": "welcome@1"}
		}},
		{"chat.post", "chat", "chat/messages", func(i int) map[string]any {
			return map[string]any{"channel": "celebrations", "date": fmt.Sprintf("2027-01-%02d", 1+i%28) + fmt.Sprintf("-%d", i), "text": "digest"}
		}},
		{"cards.issue", "cards", "cards/requests", func(i int) map[string]any {
			return map[string]any{"employee_id": fmt.Sprintf("EMP-%04d", 5000+i), "type": "Issue", "name": "Synthetic Person", "date": "2027-01-04",
				"location": "Gurugram", "unit": "Hotels", "requested_on": "2026-12-15", "request": "Open", "request_note": ""}
		}},
	}
	for _, k := range kinds {
		for _, mode := range faultcount.Modes {
			ad, srv := newEnv(t)
			tg := faultcount.Target{Adapter: ad, Double: "mocksrv stand-in", Records: records(srv.URL, k.collection),
				Intent: func(i int) core.Intent {
					return intent(fmt.Sprintf("FC-%d", i), k.action, k.target, k.args(i))
				}}
			r, err := faultcount.Run(ctx, tg, mode, faultcount.Runs)
			if err != nil {
				t.Fatal(err)
			}
			t.Log(r.Marker())
			if err := r.Check(); err != nil {
				t.Error(err)
			}
		}
	}
}
