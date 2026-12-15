package entra

import (
	"fmt"
	"testing"

	"counterfoil/internal/adapters/faultcount"
	"counterfoil/internal/core"
)

// 7.2: fault-injection counts against the httptest double of Microsoft Graph users (method:
// faultcount.Method).
func TestFaultCounts(t *testing.T) {
	for _, mode := range faultcount.Modes {
		f := newFakeGraph(t)
		a := newAdapter(t, f)
		tg := faultcount.Target{Adapter: a, Double: "httptest double, Microsoft Graph users",
			Records: func() (int, error) { f.mu.Lock(); defer f.mu.Unlock(); return len(f.users), nil },
			Intent: func(i int) core.Intent {
				args := map[string]any{"employee_id": fmt.Sprint(72000 + i), "email": "joiner@mail.example",
					"name": fmt.Sprintf("Synthetic Joiner%c%c", rune(65+i/26), rune(65+i%26)), "enabled": false}
				return in(core.IntentKey(fmt.Sprintf("JOIN-%d", 72000+i), "account", ActCreate, args), ActCreate, args)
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
