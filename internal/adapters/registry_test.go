package adapters_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/core"
)

func bindings(fam map[string]string) adapters.Bindings {
	return adapters.Bindings{Format: adapters.BindingsFormat, Families: fam}
}

func TestFamily(t *testing.T) {
	for in, want := range map[string]string{"itsm.ticket.create": "itsm", "crm.lead": "crm", "plain": "plain", "": ""} {
		if got := adapters.Family(in); got != want {
			t.Errorf("Family(%q)=%q want %q", in, got, want)
		}
	}
}

func TestResolveRegistered(t *testing.T) {
	f := adaptertest.New("fake", "itsm.ticket.create")
	r := adapters.NewRegistry(bindings(map[string]string{"itsm": "fake"}))
	if err := r.Register(f); err != nil {
		t.Fatal(err)
	}
	a, spec, err := r.Resolve("itsm.ticket.create")
	if err != nil {
		t.Fatal(err)
	}
	if a != adapters.Adapter(f) {
		t.Fatalf("wrong adapter %v", a)
	}
	if len(spec.WriteFields) == 0 {
		t.Fatalf("spec not returned: %+v", spec)
	}
}

func TestResolveUnboundFamily(t *testing.T) {
	r := adapters.NewRegistry(bindings(map[string]string{"itsm": "fake"}))
	_, _, err := r.Resolve("crm.lead.create")
	if !errors.Is(err, adapters.ErrUnboundFamily) || !strings.Contains(err.Error(), "crm") {
		t.Fatalf("err=%v", err)
	}
}

func TestResolveNoAdapter(t *testing.T) {
	r := adapters.NewRegistry(bindings(map[string]string{"itsm": "ghost"}))
	_, _, err := r.Resolve("itsm.ticket.create")
	if !errors.Is(err, adapters.ErrNoAdapter) || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("err=%v", err)
	}
}

func TestResolveNoContractEntry(t *testing.T) {
	r := adapters.NewRegistry(bindings(map[string]string{"itsm": "fake"}))
	if err := r.Register(adaptertest.New("fake", "itsm.ticket.create")); err != nil {
		t.Fatal(err)
	}
	_, _, err := r.Resolve("itsm.ticket.delete")
	if !errors.Is(err, adapters.ErrNoContractEntry) || !strings.Contains(err.Error(), "itsm.ticket.delete") {
		t.Fatalf("err=%v", err)
	}
}

func TestRegisterRejects(t *testing.T) {
	r := adapters.NewRegistry(bindings(map[string]string{"itsm": "fake"}))
	if err := r.Register(adaptertest.New("fake", "itsm.x")); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(adaptertest.New("fake", "itsm.y")); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if err := r.Register(nil); err == nil {
		t.Fatal("nil accepted")
	}
	bad := adaptertest.New("bad", "itsm.x")
	bad.Spec.Mode = "weird"
	if err := r.Register(bad); err == nil {
		t.Fatal("invalid contract accepted")
	}
	if _, ok := r.Adapter("bad"); ok {
		t.Fatal("invalid adapter was stored")
	}
}

func TestValidateNamesUnregistered(t *testing.T) {
	r := adapters.NewRegistry(bindings(map[string]string{"itsm": "fake", "crm": "zeta", "hr": "alpha"}))
	if err := r.Register(adaptertest.New("fake", "itsm.x")); err != nil {
		t.Fatal(err)
	}
	err := r.Validate()
	if err == nil {
		t.Fatal("expected error")
	}
	m := err.Error()
	if !strings.Contains(m, "zeta") || !strings.Contains(m, "alpha") || strings.Contains(m, "fake") {
		t.Fatalf("msg=%q", m)
	}
	if strings.Index(m, "alpha") > strings.Index(m, "zeta") {
		t.Fatalf("not sorted: %q", m)
	}
	if err := r.Register(adaptertest.New("zeta", "crm.x")); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(adaptertest.New("alpha", "hr.x")); err != nil {
		t.Fatal(err)
	}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestAdaptersSorted(t *testing.T) {
	r := adapters.NewRegistry(bindings(map[string]string{"a": "b"}))
	for _, n := range []string{"c", "a", "b"} {
		if err := r.Register(adaptertest.New(n, "a.x")); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	for _, a := range r.Adapters() {
		names = append(names, a.Name())
	}
	if strings.Join(names, ",") != "a,b,c" {
		t.Fatalf("names=%v", names)
	}
	if a, ok := r.Adapter("b"); !ok || a.Name() != "b" {
		t.Fatal("lookup failed")
	}
}

func TestLoadBindings(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	b, err := adapters.LoadBindings(write("ok.json", `{"format":"counterfoil.bindings/v1","families":{"itsm":"standin"}}`))
	if err != nil || b.Families["itsm"] != "standin" {
		t.Fatalf("b=%+v err=%v", b, err)
	}
	for name, body := range map[string]string{
		"fmt.json":   `{"format":"nope","families":{"itsm":"standin"}}`,
		"empty.json": `{"format":"counterfoil.bindings/v1","families":{}}`,
		"blank.json": `{"format":"counterfoil.bindings/v1","families":{"itsm":""}}`,
		"junk.json":  `{`,
	} {
		p := write(name, body)
		if _, err := adapters.LoadBindings(p); err == nil || !strings.Contains(err.Error(), p) {
			t.Errorf("%s: err=%v", name, err)
		}
	}
	if _, err := adapters.LoadBindings(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("missing file accepted")
	}
}

func TestFakeLieStoresNothing(t *testing.T) {
	f := adaptertest.New("fake", "itsm.ticket.create")
	f.Lie = true
	in := core.Intent{Key: "abcdef0123456789abcdef", Action: "itsm.ticket.create", Args: map[string]any{"summary": "x"}}
	rep, err := f.Send(context.Background(), in)
	if err != nil || rep.Status != 201 || rep.ID == "" {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	if f.SendCount != 1 || f.Count() != 0 {
		t.Fatalf("sends=%d stored=%d", f.SendCount, f.Count())
	}
	if _, ok, _ := f.Find(context.Background(), in); ok {
		t.Fatal("lie should store nothing")
	}
	v, _ := f.ReadBack(context.Background(), in, rep)
	if v.State != adapters.StateNotApplied {
		t.Fatalf("v=%+v", v)
	}
}

func TestFakeLagThenApplied(t *testing.T) {
	f := adaptertest.New("fake", "itsm.ticket.create")
	f.LagCalls = 2
	in := core.Intent{Key: "abcdef0123456789abcdef", Action: "itsm.ticket.create", Args: map[string]any{"summary": "x"}}
	rep, _ := f.Send(context.Background(), in)
	ref := core.Short(in.Key)
	if _, ok := f.Records[ref]; !ok {
		t.Fatalf("record not stored under %s", ref)
	}
	for i := 0; i < 2; i++ {
		if v, _ := f.ReadBack(context.Background(), in, rep); v.State != adapters.StateNotApplied {
			t.Fatalf("call %d: %+v", i, v)
		}
	}
	v, _ := f.ReadBack(context.Background(), in, rep)
	if v.State != adapters.StateApplied || v.Evidence != core.EvAttributed || v.ExternalRef != rep.ID {
		t.Fatalf("v=%+v", v)
	}
	if rec, ok, _ := f.Find(context.Background(), in); !ok || rec["id"] != rep.ID {
		t.Fatalf("rec=%v ok=%v", rec, ok)
	}
	h := f.Health(context.Background())
	if !h.OK || h.Mode != adapters.ModeStandin {
		t.Fatalf("h=%+v", h)
	}
}
