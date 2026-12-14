package standin

import (
	"context"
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

func contractPath() string {
	return filepath.Join("..", "..", "..", "integrations", "contracts", "standin.json")
}

func newEnv(t *testing.T) (*Adapter, *httptest.Server) {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	ms, err := mocksrv.New(t.TempDir(), filepath.Join(root, "rules", "employees.json"))
	if err != nil {
		t.Fatalf("mocksrv.New: %v", err)
	}
	srv := httptest.NewServer(ms.Handler())
	t.Cleanup(srv.Close)
	c, err := adapters.LoadContract(contractPath())
	if err != nil {
		t.Fatalf("LoadContract: %v", err)
	}
	return New(srv.URL, c, nil), srv
}

func intent(caseID, action, target string, args map[string]any) core.Intent {
	return core.Intent{
		Key: core.IntentKey(caseID, "s1", action, args), CaseID: caseID, StepID: "s1",
		Action: action, Target: target, Args: args,
	}
}

func ticket() core.Intent {
	return intent("C1", "itsm.ticket.create", "itsm", map[string]any{
		"employee_id": "EMP-1042", "type": "asset_return", "asset": "LAP-2210", "due": "2026-07-31"})
}

func disable(caseID string) core.Intent {
	return intent(caseID, "directory.disable", "directory", map[string]any{
		"employee_id": "EMP-1042", "email": "riya.sharma@corp.example"})
}

func TestContractAndBindingsLoad(t *testing.T) {
	c, err := adapters.LoadContract(contractPath())
	if err != nil {
		t.Fatalf("LoadContract: %v", err)
	}
	if c.Adapter != "standin" || c.Mode != adapters.ModeStandin {
		t.Fatalf("metadata: %+v", c)
	}
	b, err := adapters.LoadBindings(filepath.Join("..", "..", "..", "integrations", "bindings.json"))
	if err != nil {
		t.Fatalf("LoadBindings: %v", err)
	}
	// The esign family has its own stand-in adapter (internal/adapters/esign)
	// and the hris family the Darwinbox stand-in's (internal/adapters/darwinbox);
	// payroll the MYND stand-in's (internal/adapters/mynd_payroll); every
	// other family is bound to this one.
	if b.Families["esign"] != "esign_standin" {
		t.Fatalf("family esign bound to %q, want esign_standin", b.Families["esign"])
	}
	if b.Families["hris"] != "darwinbox_standin" {
		t.Fatalf("family hris bound to %q, want darwinbox_standin", b.Families["hris"])
	}
	if b.Families["payroll"] != "mynd_payroll" {
		t.Fatalf("family payroll bound to %q, want mynd_payroll", b.Families["payroll"])
	}
	delete(b.Families, "esign")
	delete(b.Families, "hris")
	delete(b.Families, "payroll")
	reg := adapters.NewRegistry(b)
	if err := reg.Register(New("http://127.0.0.1:1", c, nil)); err != nil {
		t.Fatal(err)
	}
	if err := reg.Validate(); err != nil {
		t.Fatal(err)
	}
	for fam, name := range b.Families {
		if name != "standin" {
			t.Fatalf("family %s bound to %s", fam, name)
		}
	}
	for _, fam := range []string{"itsm", "directory", "cards", "canary"} {
		if b.Families[fam] != "standin" {
			t.Fatalf("family %s not bound to standin", fam)
		}
	}
	for action := range c.Actions {
		if adapters.Family(action) == "payroll" {
			continue
		}
		if _, _, err := reg.Resolve(action); err != nil {
			t.Fatalf("resolve %s: %v", action, err)
		}
	}
	for _, a := range []string{"itsm.ticket.create", "directory.disable", "cards.revoke", "payroll.stage", "payroll.release", "canary.create"} {
		if _, ok := c.Spec(a); !ok {
			t.Fatalf("contract lacks %s", a)
		}
	}
}

func TestSendThenReadBackTicket(t *testing.T) {
	a, _ := newEnv(t)
	in := ticket()
	rep, err := a.Send(ctx, in)
	if err != nil || rep.Status != 201 {
		t.Fatalf("send: %+v %v", rep, err)
	}
	v, err := a.ReadBack(ctx, in, rep)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != adapters.StateApplied || v.Evidence != core.EvAttributed || !strings.HasPrefix(v.ExternalRef, "TKT-0001") {
		t.Fatalf("verdict: %+v", v)
	}
}

func TestLieModeNotApplied(t *testing.T) {
	a, srv := newEnv(t)
	req, _ := http.NewRequest("POST", srv.URL+"/admin/itsm/lie?on=1", nil)
	req.Header.Set("Accept", "application/json")
	if resp, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}
	in := ticket()
	rep, err := a.Send(ctx, in)
	if err != nil || rep.Status != 201 {
		t.Fatalf("send: %+v %v", rep, err)
	}
	v, err := a.ReadBack(ctx, in, rep)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != adapters.StateNotApplied {
		t.Fatalf("verdict: %+v", v)
	}
}

func TestDirectoryDisableAttributedByRef(t *testing.T) {
	a, _ := newEnv(t)
	in := disable("C1")
	rep, err := a.Send(ctx, in)
	if err != nil || rep.Status != 200 {
		t.Fatalf("send: %+v %v", rep, err)
	}
	v, err := a.ReadBack(ctx, in, rep)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Fatalf("verdict: %+v", v)
	}
}

// A stub whose list GET finds nothing, so only the probe can ground the verdict.
func probeStub(t *testing.T, lastRef func(in core.Intent) string, in core.Intent) *Adapter {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/directory/users":
			_, _ = w.Write([]byte("[]"))
		case "/directory/users/riya.sharma@corp.example":
			_, _ = w.Write([]byte(`{"id":"U-9","status":"disabled","last_action_ref":"` + lastRef(in) + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := adapters.LoadContract(contractPath())
	if err != nil {
		t.Fatalf("LoadContract: %v", err)
	}
	return New(srv.URL, c, nil)
}

func TestDirectoryDisableAttributedViaProbe(t *testing.T) {
	in := disable("C1")
	a := probeStub(t, func(in core.Intent) string { return core.Short(in.Key) }, in)
	v, err := a.ReadBack(ctx, in, adapters.Reply{})
	if err != nil {
		t.Fatal(err)
	}
	if v.State != adapters.StateApplied || v.Evidence != core.EvAttributed || v.ExternalRef != "U-9" {
		t.Fatalf("verdict: %+v", v)
	}
}

func TestDirectoryProbeOtherRefIsObserved(t *testing.T) {
	in := disable("C1")
	a := probeStub(t, func(core.Intent) string { return "someone-else" }, in)
	v, err := a.ReadBack(ctx, in, adapters.Reply{})
	if err != nil {
		t.Fatal(err)
	}
	if v.State != adapters.StateApplied || v.Evidence != core.EvObserved {
		t.Fatalf("verdict: %+v", v)
	}
}

func TestUnknownActionIsError(t *testing.T) {
	a, _ := newEnv(t)
	in := intent("C1", "nope.nothing", "itsm", map[string]any{"x": 1})
	if _, err := a.Send(ctx, in); err == nil || !strings.Contains(err.Error(), "nope.nothing") {
		t.Fatalf("Send err: %v", err)
	}
	if _, _, err := a.Find(ctx, in); err == nil || !strings.Contains(err.Error(), "nope.nothing") {
		t.Fatalf("Find err: %v", err)
	}
	if _, err := a.ReadBack(ctx, in, adapters.Reply{}); err == nil || !strings.Contains(err.Error(), "nope.nothing") {
		t.Fatalf("ReadBack err: %v", err)
	}
}

func TestDirectoryDisabledEarlierIsObserved(t *testing.T) {
	a, _ := newEnv(t)
	first := disable("C1")
	if _, err := a.Send(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := disable("C2") // a different intent key, hence a different ref
	v, err := a.ReadBack(ctx, second, adapters.Reply{})
	if err != nil {
		t.Fatal(err)
	}
	if v.State != adapters.StateApplied || v.Evidence != core.EvObserved {
		t.Fatalf("verdict: %+v", v)
	}
}

func TestFindBeforeAndAfterSend(t *testing.T) {
	a, _ := newEnv(t)
	in := ticket()
	if _, ok, err := a.Find(ctx, in); err != nil || ok {
		t.Fatalf("before send: ok=%v err=%v", ok, err)
	}
	if _, err := a.Send(ctx, in); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := a.Find(ctx, in)
	if err != nil || !ok {
		t.Fatalf("after send: ok=%v err=%v", ok, err)
	}
	if rec["id"] != "TKT-0001" {
		t.Fatalf("record: %v", rec)
	}
}

func TestServerStoppedReadBackUnknown(t *testing.T) {
	a, srv := newEnv(t)
	hostport := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	v, err := a.ReadBack(ctx, ticket(), adapters.Reply{})
	if err != nil {
		t.Fatal(err)
	}
	if v.State != adapters.StateUnknown || !strings.Contains(v.Note, hostport) {
		t.Fatalf("verdict: %+v", v)
	}
}

func TestSendTransportErrorIsError(t *testing.T) {
	a, srv := newEnv(t)
	srv.Close()
	if _, err := a.Send(ctx, ticket()); err == nil {
		t.Fatal("expected a transport error")
	}
}

func TestHealth(t *testing.T) {
	a, srv := newEnv(t)
	h := a.Health(ctx)
	if !h.OK || h.Mode != adapters.ModeStandin || h.CheckedAt.IsZero() {
		t.Fatalf("health: %+v", h)
	}
	srv.Close()
	if h := a.Health(ctx); h.OK || h.Detail == "" {
		t.Fatalf("health after stop: %+v", h)
	}
}
