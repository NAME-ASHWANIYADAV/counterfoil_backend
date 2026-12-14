package mynd_payroll

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
	"counterfoil/internal/mocksrv"
)

var ctx = context.Background()

func newEnv(t *testing.T) (*Adapter, *httptest.Server) {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	ms, err := mocksrv.New(t.TempDir(), filepath.Join(root, "rules", "employees.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(ms.Handler())
	t.Cleanup(srv.Close)
	c, err := adapters.LoadContract(filepath.Join(root, "integrations", "contracts", "mynd_payroll.json"))
	if err != nil {
		t.Fatal(err)
	}
	return New(srv.URL+"/mynd/v1", c, nil), srv
}

func stageIntent(key string, amt float64) core.Intent {
	return core.Intent{Key: key, Action: ActStage, Args: map[string]any{
		"employee_id": "EMP-9001", "payroll_id": "PAY-9001", "amount_inr": amt, "period": "Dec 2026", "status": "held"}}
}

func setStatus(t *testing.T, srv *httptest.Server, id, status, reason string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"status": status, "reason": reason})
	resp, err := http.Post(srv.URL+"/mynd/admin/ff-inputs/"+id+"/status", "application/json", bytes.NewReader(b))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("set status: %v %v", resp, err)
	}
	resp.Body.Close()
}

// The contract is stand-in only and says so (D-10).
func TestContractIsStandinOnly(t *testing.T) {
	ad, _ := newEnv(t)
	c := ad.Contract()
	if c.Mode != adapters.ModeStandin || !strings.Contains(c.System, "STAND-IN") {
		t.Fatalf("contract mode %q, system %q", c.Mode, c.System)
	}
	for _, act := range []string{ActStage, ActRelease} {
		if _, ok := c.Spec(act); !ok {
			t.Fatalf("contract lacks %s", act)
		}
	}
}

// Stage: find before send, one input with our ref, read back attributed; a
// second input with the same ref is refused by MYND.
func TestStageFindSendReadBackAndDuplicateRefused(t *testing.T) {
	ad, _ := newEnv(t)
	in := stageIntent("k-stage-1", 1234.5)
	if _, found, err := ad.Find(ctx, in); err != nil || found {
		t.Fatalf("find before send: %v %v", found, err)
	}
	rep, err := ad.Send(ctx, in)
	if err != nil || rep.Status != 201 {
		t.Fatalf("send: %+v %v", rep, err)
	}
	v, _ := ad.ReadBack(ctx, in, rep)
	if v.State != adapters.StateApplied || v.Evidence != core.EvAttributed || !strings.Contains(v.Note, "Received") {
		t.Fatalf("read-back = %+v", v)
	}
	if rep2, _ := ad.Send(ctx, in); rep2.Status != 409 {
		t.Fatalf("second input with the same ref: %d, want 409", rep2.Status)
	}
	if rec, found, err := ad.Find(ctx, in); err != nil || !found || rec["id"] != v.ExternalRef {
		t.Fatalf("find after send: %v %v %v", rec, found, err)
	}
	// Another amount under the same reference is not ours.
	if v, _ := ad.ReadBack(ctx, stageIntent("k-stage-1", 1235.5), adapters.Reply{}); v.State == adapters.StateApplied {
		t.Fatalf("read-back accepted another amount: %+v", v)
	}
}

// Release: under its own ref, against the staged input; status by ref
// moves to Processed with a statement number, then Paid. A Rejected input
// cannot be released, and Get shows MYND's reason.
func TestReleaseStatusAndRejection(t *testing.T) {
	ad, srv := newEnv(t)
	st := stageIntent("k-stage-2", 500)
	rep, _ := ad.Send(ctx, st)
	id := rep.ID
	rel := core.Intent{Key: "k-rel-2", Action: ActRelease, Args: map[string]any{
		"employee_id": "EMP-9001", "payroll_id": "PAY-9001", "amount_inr": 500.0, "period": "Dec 2026",
		"type": "full_and_final", "input_id": id}}
	if _, found, _ := ad.Find(ctx, rel); found {
		t.Fatal("release found before send")
	}
	if rep, err := ad.Send(ctx, rel); err != nil || rep.Status != 200 {
		t.Fatalf("release: %+v %v", rep, err)
	}
	if v, _ := ad.ReadBack(ctx, rel, adapters.Reply{}); v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Fatalf("release read-back = %+v", v)
	}
	rec, err := ad.Get(ctx, ActRelease, id)
	if err != nil || rec["status"] != "Processed" || str(rec, "statement_no") == "" {
		t.Fatalf("status after release = %v %v", rec, err)
	}
	setStatus(t, srv, id, "Paid", "")
	if rec, _ := ad.Get(ctx, ActRelease, id); rec["status"] != "Paid" {
		t.Fatalf("status = %v", rec["status"])
	}

	st3 := stageIntent("k-stage-3", 700)
	rep3, _ := ad.Send(ctx, st3)
	setStatus(t, srv, rep3.ID, "Rejected", "missing bank detail")
	rel3 := core.Intent{Key: "k-rel-3", Action: ActRelease, Args: map[string]any{"amount_inr": 700.0, "period": "Dec 2026", "input_id": rep3.ID}}
	if rep, _ := ad.Send(ctx, rel3); rep.Status != 409 {
		t.Fatalf("release of a rejected input = %d, want 409", rep.Status)
	}
	if rec, _ := ad.Get(ctx, ActRelease, rep3.ID); rec["status"] != "Rejected" || rec["reason"] != "missing bank detail" {
		t.Fatalf("rejected input = %v", rec)
	}
}
