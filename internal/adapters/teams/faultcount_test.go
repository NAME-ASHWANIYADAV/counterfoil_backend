package teams

import (
	"fmt"
	"testing"

	"counterfoil/internal/adapters/faultcount"
	"counterfoil/internal/core"
)

// 7.2: fault-injection counts against the httptest double of Graph channel messages (method:
// faultcount.Method).
func TestFaultCounts(t *testing.T) {
	for _, mode := range faultcount.Modes {
		g := newFakeGraph(t)
		a := newAdapter(t, g)
		tg := faultcount.Target{Adapter: a, Double: "httptest double, Graph channel messages",
			Records: func() (int, error) { g.mu.Lock(); defer g.mu.Unlock(); return len(g.msgs), nil },
			Intent:  func(i int) core.Intent { return post(fmt.Sprintf("2027-%02d-%02d", 1+i/28, 1+i%28)) }}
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
