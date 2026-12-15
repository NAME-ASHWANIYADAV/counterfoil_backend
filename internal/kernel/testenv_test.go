package kernel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/core"
	"counterfoil/internal/mocksrv"
)

// newTestApp builds a kernel against a fresh mock server, both in temp
// dirs. The signer URL is unreachable on purpose: appends still work, the
// checkpoint signatures simply do not arrive.
func newTestApp(t *testing.T, opts ...func(*Config)) (*App, *httptest.Server) {
	t.Helper()
	root := filepath.Join("..", "..")
	rules := filepath.Join(root, "rules")

	ms, err := mocksrv.New(t.TempDir(), filepath.Join(rules, "employees.json"))
	if err != nil {
		t.Fatalf("mocksrv.New: %v", err)
	}
	srv := httptest.NewServer(ms.Handler())
	t.Cleanup(srv.Close)

	cfg := Config{
		DataDir:         t.TempDir(),
		MocksURL:        srv.URL,
		SignerURL:       "http://127.0.0.1:1",
		ExtDir:          filepath.Join(root, "extensions"),
		PolicyPath:      filepath.Join(root, "policy", "reserved.json"),
		RulesPath:       filepath.Join(rules, "rulepack.json"),
		UsersPath:       filepath.Join(rules, "users.json"),
		EmployeesPath:   filepath.Join(rules, "employees.json"),
		DispatchTimeout: 2 * time.Second,
	}
	for _, o := range opts {
		o(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("kernel.New: %v", err)
	}
	// Release the open log files before TempDir removal (Windows refuses
	// to delete open files). Cleanups run last-in-first-out.
	t.Cleanup(func() { _ = a.Close() })
	drillEvidence(t, a)
	return a, srv
}

// drillEvidence logs, when the test ends and before the kernel closes,
// what the drill left behind: the receipt count and the intents by state.
// cfoil drills reads the line back (internal/proof).
func drillEvidence(t *testing.T, a *App) {
	t.Helper()
	t.Cleanup(func() {
		seq, _ := a.Chain().Head()
		states := map[string]int{}
		for _, in := range a.Ledger().All() {
			states[string(in.State)]++
		}
		keys := make([]string, 0, len(states))
		for k := range states {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s:%d", k, states[k]))
		}
		t.Logf("cfoil-evidence in_doubt_open=%d intents=%s receipts=%d", len(a.InDoubt(true)), strings.Join(parts, ","), seq)
	})
}

// exitsFields is every argument the exits asset_ticket step sends.
var exitsFields = []string{"employee_id", "type", "asset", "due"}

// newFake returns a test adapter declaring itsm.ticket.create with the
// given write fields and identity fields.
func newFake(write, identity []string) *adaptertest.Fake {
	f := adaptertest.New("fake", "itsm.ticket.create")
	spec := f.Spec.Actions["itsm.ticket.create"]
	spec.WriteFields = write
	spec.IdentityFields = identity
	f.Spec.Actions["itsm.ticket.create"] = spec
	return f
}

// fakeRegistry binds the given families to the fake adapter.
func fakeRegistry(t *testing.T, f *adaptertest.Fake, families ...string) *adapters.Registry {
	t.Helper()
	b := adapters.Bindings{Format: adapters.BindingsFormat, Families: map[string]string{}}
	for _, fam := range families {
		b.Families[fam] = f.Name()
	}
	reg := adapters.NewRegistry(b)
	if err := reg.Register(f); err != nil {
		t.Fatalf("register fake: %v", err)
	}
	return reg
}

// newFakeApp builds a kernel over dataDir whose effects go to reg. No mock
// server runs.
func newFakeApp(t *testing.T, reg *adapters.Registry, dataDir string) *App {
	t.Helper()
	root := filepath.Join("..", "..")
	rules := filepath.Join(root, "rules")
	a, err := New(Config{
		DataDir:         dataDir,
		SignerURL:       "http://127.0.0.1:1",
		ExtDir:          filepath.Join(root, "extensions"),
		PolicyPath:      filepath.Join(root, "policy", "reserved.json"),
		RulesPath:       filepath.Join(rules, "rulepack.json"),
		UsersPath:       filepath.Join(rules, "users.json"),
		EmployeesPath:   filepath.Join(rules, "employees.json"),
		DispatchTimeout: 2 * time.Second,
		Registry:        reg,
	})
	if err != nil {
		t.Fatalf("kernel.New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	drillEvidence(t, a)
	return a
}

// openTestCase emits a case.opened receipt the way onboarding.go does,
// with every step of the package pending.
func openTestCase(t *testing.T, a *App, caseID, pkg, empID string) *core.Case {
	t.Helper()
	p, ok := a.PackageByName(pkg)
	if !ok {
		t.Fatalf("no package %q", pkg)
	}
	c := core.Case{
		ID: caseID, Package: pkg, EmployeeID: empID, Status: core.CaseOpen,
		OpenedAt: time.Now().UTC(), Steps: map[string]*core.StepState{},
		Facts: map[string]any{},
	}
	for _, s := range p.Manifest.Steps {
		c.Steps[s.ID] = &core.StepState{ID: s.ID, N: s.N, Status: core.StepPending}
	}
	if err := a.emit(core.Receipt{
		CaseID: caseID, Action: "case.opened", ActorType: "system", ActorID: "test",
		Data: map[string]any{"case": c, "note": "opened by a characterization test"},
	}); err != nil {
		t.Fatalf("emit case.opened: %v", err)
	}
	got, ok := a.Case(caseID)
	if !ok {
		t.Fatalf("case %s not in state after case.opened", caseID)
	}
	return got
}

// mockRecords reads the mock's own records for a collection such as
// "itsm/tickets". A non-empty clientRef filters by our reference.
func mockRecords(t *testing.T, srv *httptest.Server, collection, clientRef string) []map[string]any {
	t.Helper()
	u := srv.URL + "/" + collection
	if clientRef != "" {
		u += "?client_ref=" + url.QueryEscape(clientRef)
	}
	resp, err := http.Get(u)
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	defer resp.Body.Close()
	var recs []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&recs); err != nil {
		t.Fatalf("decode %s: %v", u, err)
	}
	return recs
}
