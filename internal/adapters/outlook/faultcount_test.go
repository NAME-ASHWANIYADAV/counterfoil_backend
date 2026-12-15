package outlook

import (
	"fmt"
	"testing"

	"counterfoil/internal/adapters/faultcount"
	"counterfoil/internal/core"
)

// 7.2: fault-injection counts against the httptest double of Graph sendMail and Sent Items (method:
// faultcount.Method).
func TestFaultCounts(t *testing.T) {
	for _, mode := range faultcount.Modes {
		f := newFakeMail(t)
		a := newAdapter(t, f)
		tg := faultcount.Target{Adapter: a, Double: "httptest double, Graph sendMail + Sent Items",
			Records: func() (int, error) { f.mu.Lock(); defer f.mu.Unlock(); return len(f.sent), nil },
			Intent: func(i int) core.Intent {
				m := mailIntent("", "team@cfoil.example")
				m.Args["employee_id"] = fmt.Sprint(73000 + i)
				m.Key = core.IntentKey(fmt.Sprintf("JOIN-%d", 73000+i), "welcome_mail", ActSend, m.Args)
				return m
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
