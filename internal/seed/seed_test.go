package seed

import (
	"context"
	"strings"
	"testing"

	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/hris"
)

func people() []hris.Associate {
	return []hris.Associate{
		{ID: "90003", Name: "Active Three", Status: "Active"},
		{ID: "90001", Name: "Notice One", Status: "Active", IsOnNotice: true},
		{ID: "90002", Name: "Active Two", Status: "Active"},
		{ID: "90004", Name: "Gone Four", Status: "Inactive", IsTerminated: true},
		{ID: "90005", Name: "Notice Five", Status: "Active", IsOnNotice: true},
		{ID: "90006", Name: "Active Six", Status: "Active"},
	}
}

func TestPickTakesEveryoneOnNoticeAndAFewActive(t *testing.T) {
	got := Pick(people(), 2)
	var ids []string
	for _, a := range got {
		ids = append(ids, a.ID)
	}
	if strings.Join(ids, ",") != "90001,90005,90002,90003" {
		t.Fatalf("picked %v", ids)
	}
}

func TestDummyDomainOnly(t *testing.T) {
	for d, ok := range map[string]bool{"cfoil.example": true, "corp.test": true, "x.invalid": true,
		"cfoiltest.onmicrosoft.com": true, "tbo.com": false, "example.com": false, "": false,
		"onmicrosoft.com": false, "evil.onmicrosoft.com.attacker.io": false} {
		if DummyDomain(d) != ok {
			t.Errorf("DummyDomain(%q) = %v, want %v", d, !ok, ok)
		}
	}
}

// Dry run by default: nothing is created. -apply creates each account
// once; a second run finds them all and creates nothing (idempotent).
func TestDryRunThenApplyThenIdempotent(t *testing.T) {
	f := adaptertest.New("entra", ActCreate)
	ctx := context.Background()
	pick := Pick(people(), 1)

	lines, err := Run(ctx, f, pick, "cfoil.example", false)
	if err != nil || f.SendCount != 0 || len(lines) != 3 || lines[0].Outcome != "would create" {
		t.Fatalf("dry run: %+v %v sends=%d", lines, err, f.SendCount)
	}
	lines, err = Run(ctx, f, pick, "cfoil.example", true)
	if err != nil || f.SendCount != 3 || f.Count() != 3 {
		t.Fatalf("apply: %+v %v sends=%d", lines, err, f.SendCount)
	}
	for _, l := range lines {
		if l.Outcome != "created" {
			t.Fatalf("apply line %+v", l)
		}
	}
	lines, _ = Run(ctx, f, pick, "cfoil.example", true)
	if f.SendCount != 3 || lines[0].Outcome != "exists" {
		t.Fatalf("second apply sent again: %+v sends=%d", lines, f.SendCount)
	}
	// Lines carry associate IDs only, never names.
	for _, l := range lines {
		if strings.Contains(l.String(), "Notice") || strings.Contains(l.String(), "Active") {
			t.Fatalf("a name was printed: %s", l)
		}
	}
}

func TestRealDomainIsRefused(t *testing.T) {
	f := adaptertest.New("entra", ActCreate)
	if _, err := Run(context.Background(), f, Pick(people(), 1), "tbo.com", true); err == nil || f.SendCount != 0 {
		t.Fatalf("err = %v sends = %d", err, f.SendCount)
	}
}
