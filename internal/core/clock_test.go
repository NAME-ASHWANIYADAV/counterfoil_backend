package core

import (
	"testing"
	"time"
)

func TestDemoTodayFromEnv(t *testing.T) {
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-04")
	got, err := DemoToday()
	if err != nil || !got.Equal(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("DemoToday = %v, %v", got, err)
	}
}

func TestDemoTodayUnsetIsTodayInIST(t *testing.T) {
	t.Setenv("CFOIL_DEMO_DATE", "")
	got, err := DemoToday()
	if err != nil {
		t.Fatal(err)
	}
	y, m, d := time.Now().In(time.FixedZone("IST", 5*3600+1800)).Date()
	if !got.Equal(time.Date(y, m, d, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("DemoToday = %v", got)
	}
}

func TestDemoTodayInvalid(t *testing.T) {
	for _, v := range []string{"04-12-2026", "2026-13-01", "tomorrow"} {
		t.Setenv("CFOIL_DEMO_DATE", v)
		if _, err := DemoToday(); err == nil {
			t.Fatalf("%q: want an error", v)
		}
	}
}
