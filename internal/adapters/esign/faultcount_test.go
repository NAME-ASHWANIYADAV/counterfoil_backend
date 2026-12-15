package esign

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"counterfoil/internal/adapters/faultcount"
	"counterfoil/internal/core"
)

// 7.2: fault-injection counts against the e-signature stand-in
// (internal/mocksrv; method: faultcount.Method).
func TestFaultCounts(t *testing.T) {
	for _, mode := range faultcount.Modes {
		e := newEnv(t)
		tg := faultcount.Target{Adapter: e.ad, Double: "mocksrv stand-in",
			Records: func() (int, error) {
				resp, err := http.Get(e.srv.URL + "/admin/esign/stats")
				if err != nil {
					return 0, err
				}
				defer resp.Body.Close()
				var st struct{ Envelopes int }
				err = json.NewDecoder(resp.Body).Decode(&st)
				return st.Envelopes, err
			},
			Intent: func(i int) core.Intent { return e.create(fmt.Sprintf("OFFER-%d-1", 76000+i)) }}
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
