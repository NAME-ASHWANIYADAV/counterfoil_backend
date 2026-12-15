package admin_excel

import (
	"fmt"
	"testing"

	"counterfoil/internal/adapters/faultcount"
	"counterfoil/internal/core"
)

// 7.2: fault-injection counts against the httptest double of the Graph workbook API (method:
// faultcount.Method).
func TestFaultCounts(t *testing.T) {
	for _, mode := range faultcount.Modes {
		f := newFake(t)
		a := newAdapter(t, f)
		tg := faultcount.Target{Adapter: a, Double: "httptest double, Graph workbook table",
			Records: func() (int, error) { f.mu.Lock(); defer f.mu.Unlock(); return len(f.rows), nil },
			Intent:  func(i int) core.Intent { return issue(fmt.Sprint(74000 + i)) }}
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
