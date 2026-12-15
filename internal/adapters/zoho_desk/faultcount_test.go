package zoho_desk

import (
	"context"
	"fmt"
	"testing"

	"counterfoil/internal/adapters/faultcount"
	"counterfoil/internal/core"
)

// 7.2: fault-injection counts against the httptest double of the Zoho
// Desk API, in both reference modes (method: faultcount.Method).
func TestFaultCounts(t *testing.T) {
	for _, refMode := range []string{"", "subject_tag"} {
		for _, mode := range faultcount.Modes {
			f := newFakeDesk(t)
			a := newAdapter(t, f, func(c *Config) { c.RefMode = refMode })
			tg := faultcount.Target{Adapter: a, Double: "httptest double, Zoho Desk v1, " + modeName(refMode),
				Records: func() (int, error) { f.mu.Lock(); defer f.mu.Unlock(); return len(f.tickets), nil },
				Intent: func(i int) core.Intent {
					args := map[string]any{"employee_id": fmt.Sprint(71000 + i), "type": "laptop_provision", "name": "Synthetic Joiner",
						"due": "2026-12-20", "asset": "MacBook Air"}
					return intent(core.IntentKey(fmt.Sprintf("JOIN-%d", 71000+i), "it_ticket", ActCreate, args), ActCreate, args)
				}}
			r, err := faultcount.Run(context.Background(), tg, mode, faultcount.Runs)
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

func modeName(m string) string {
	if m == "" {
		return "custom_field"
	}
	return m
}
