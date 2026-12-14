package core

import (
	"fmt"
	"os"
	"time"
)

// ist is India Standard Time (fixed offset, so no tzdata is needed).
var ist = time.FixedZone("IST", 5*3600+1800)

// DemoToday is the date every rule treats as today: CFOIL_DEMO_DATE
// (yyyy-mm-dd) when set, otherwise today's date in IST. The result is that
// calendar day at 00:00 UTC, matching how HRIS dates are read. An invalid
// value is an error, never a silent fallback.
func DemoToday() (time.Time, error) {
	if v := os.Getenv("CFOIL_DEMO_DATE"); v != "" {
		t, err := time.Parse(time.DateOnly, v)
		if err != nil {
			return time.Time{}, fmt.Errorf("CFOIL_DEMO_DATE=%q: want yyyy-mm-dd", v)
		}
		return t, nil
	}
	y, m, d := time.Now().In(ist).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC), nil
}
