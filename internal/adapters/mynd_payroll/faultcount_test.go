package mynd_payroll

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"counterfoil/internal/adapters/faultcount"
	"counterfoil/internal/core"
)

// 7.2: fault-injection counts against the MYND-shaped payroll stand-in
// (internal/mocksrv; method: faultcount.Method).
func TestFaultCounts(t *testing.T) {
	for _, mode := range faultcount.Modes {
		ad, srv := newEnv(t)
		tg := faultcount.Target{Adapter: ad, Double: "mocksrv stand-in (MYND shape)",
			Records: func() (int, error) {
				resp, err := http.Get(srv.URL + "/mynd/v1/ff-inputs")
				if err != nil {
					return 0, err
				}
				defer resp.Body.Close()
				var recs []map[string]any
				err = json.NewDecoder(resp.Body).Decode(&recs)
				return len(recs), err
			},
			Intent: func(i int) core.Intent {
				args := map[string]any{"employee_id": fmt.Sprintf("EMP-%04d", 9100+i), "payroll_id": fmt.Sprintf("PAY-%04d", 9100+i),
					"amount_inr": 1000.0 + float64(i), "period": "Dec 2026", "status": "held"}
				return core.Intent{Key: core.IntentKey(fmt.Sprintf("EXIT-%04d", i), "ff_stage", ActStage, args), Action: ActStage, Args: args}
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
