package hris

import (
	"testing"
	"time"
)

// fakeClock advances one minute on every read.
func fakeClock(start time.Time) func() time.Time {
	t := start
	return func() time.Time { t = t.Add(time.Minute); return t }
}

func seed() map[string]Associate {
	return map[string]Associate{
		"90001": {ID: "90001", Name: "Asha Example", Status: "Active", DOJ: day(2024, 4, 1)},
		"90002": {ID: "90002", Name: "Ravi Sample", Status: "Pending", DOJ: day(2026, 11, 13)},
		"90003": {ID: "90003", Name: "Meera Test", Status: "Active", DOJ: day(2023, 1, 9)},
	}
}

func TestStoreDeltaAfterMutation(t *testing.T) {
	s := NewStore(seed(), fakeClock(day(2026, 12, 4)))
	since := s.UpdatedAt("90001")
	if got := s.Delta(since); len(got) != 0 {
		t.Fatalf("delta before mutation = %v", got)
	}
	if err := s.SetDOJ("90003", day(2023, 2, 1)); err != nil {
		t.Fatal(err)
	}
	if err := s.Withdraw("90002"); err != nil {
		t.Fatal(err)
	}
	got := s.Delta(since)
	if len(got) != 2 || got[0].ID != "90003" || got[1].ID != "90002" {
		t.Fatalf("delta = %v", got)
	}
	if got[1].Status != "Inactive" || !got[0].DOJ.Equal(day(2023, 2, 1)) {
		t.Fatalf("delta = %+v", got)
	}
	if d := s.Delta(s.UpdatedAt("90003")); len(d) != 1 || d[0].ID != "90002" {
		t.Fatalf("delta since first mutation = %v", d)
	}
}

func TestStoreSameInstantStillOrdered(t *testing.T) {
	fixed := day(2026, 12, 4)
	s := NewStore(seed(), func() time.Time { return fixed })
	_ = s.SetDOJ("90001", day(2024, 5, 1))
	_ = s.SetDOJ("90003", day(2023, 5, 1))
	if !s.UpdatedAt("90003").After(s.UpdatedAt("90001")) {
		t.Fatal("UpdatedAt must strictly increase per mutation")
	}
}

func TestStoreWithdrawActiveFails(t *testing.T) {
	s := NewStore(seed(), fakeClock(day(2026, 12, 4)))
	before := s.UpdatedAt("90001")
	if err := s.Withdraw("90001"); err == nil {
		t.Fatal("want error withdrawing an Active person")
	}
	if !s.UpdatedAt("90001").Equal(before) {
		t.Fatal("failed mutation must not bump UpdatedAt")
	}
}

func TestStoreSeparationLifecycle(t *testing.T) {
	s := NewStore(seed(), fakeClock(day(2026, 12, 4)))
	if err := s.ApproveSeparation("90001", day(2026, 12, 4), day(2027, 1, 31)); err != nil {
		t.Fatal(err)
	}
	a, _ := s.Get("90001")
	if !a.IsOnNotice || !a.DateOfExit.Equal(day(2027, 1, 31)) || !a.SeparationApproved.Equal(day(2026, 12, 4)) {
		t.Fatalf("after approve: %+v", a)
	}
	if err := s.RevokeSeparation("90001", "Retained"); err != nil {
		t.Fatal(err)
	}
	a, _ = s.Get("90001")
	if a.IsOnNotice || !a.DateOfExit.IsZero() || a.SeparationRevokeReason != "Retained" {
		t.Fatalf("after revoke: %+v", a)
	}
	if err := s.Terminate("90003", day(2026, 12, 5)); err != nil {
		t.Fatal(err)
	}
	a, _ = s.Get("90003")
	if !a.IsTerminated || !a.DateOfExit.Equal(day(2026, 12, 5)) {
		t.Fatalf("after terminate: %+v", a)
	}
	if err := s.SetDOJ("nope", day(2026, 1, 1)); err == nil {
		t.Fatal("want error for unknown id")
	}
}
