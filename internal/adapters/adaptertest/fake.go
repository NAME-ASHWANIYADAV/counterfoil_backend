// Package adaptertest provides an in-memory adapter for tests of the adapter
// layer and the kernel. It is test infrastructure, not a stand-in system.
package adaptertest

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
)

// Fake is an in-memory adapter. Set the exported knobs before use; the
// methods are safe for concurrent calls. Tests that read the fields directly
// should do so when no calls are in flight.
//
// The contract is held in Spec rather than Contract because a Go type cannot
// have a field and a method with the same name.
type Fake struct {
	mu sync.Mutex

	Spec      adapters.Contract          // returned by Contract()
	Records   map[string]adapters.Record // stored records, keyed by ref (core.Short of the intent key)
	SendCount int                        // number of Send calls
	Lie       bool                       // Send replies 201 but stores nothing
	LagCalls  int                        // ReadBack calls that still report not_applied
	// SendErrs and FindErrs are returned, one per call and in order, by
	// the next Send or Find calls; a Send that returns one stores nothing.
	SendErrs []error
	FindErrs []error

	name string
	seq  int
}

// New returns a Fake with a valid standin contract declaring the given actions.
func New(name string, actions ...string) *Fake {
	specs := make(map[string]adapters.ActionSpec, len(actions))
	for _, a := range actions {
		specs[a] = adapters.ActionSpec{
			IdentityFields: []string{"summary"},
			WriteFields:    []string{"summary", "detail"},
			Idempotency:    adapters.IdemSearchBeforeCreate,
			ReadBack:       adapters.ReadBackByRef,
			Evidence:       core.EvAttributed,
		}
	}
	return &Fake{
		name: name,
		Spec: adapters.Contract{
			Format:  adapters.ContractFormat,
			Adapter: name,
			System:  "fake",
			Mode:    adapters.ModeStandin,
			Actions: specs,
		},
		Records: map[string]adapters.Record{},
	}
}

func (f *Fake) Name() string { return f.name }

func (f *Fake) Contract() adapters.Contract {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Spec
}

// Count returns the number of stored records.
func (f *Fake) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.Records)
}

func (f *Fake) Find(_ context.Context, in core.Intent) (adapters.Record, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.FindErrs) > 0 {
		err := f.FindErrs[0]
		f.FindErrs = f.FindErrs[1:]
		return nil, false, err
	}
	rec, ok := f.Records[core.Short(in.Key)]
	return rec, ok, nil
}

func (f *Fake) Send(_ context.Context, in core.Intent) (adapters.Reply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.SendCount++
	if len(f.SendErrs) > 0 {
		err := f.SendErrs[0]
		f.SendErrs = f.SendErrs[1:]
		return adapters.Reply{}, err
	}
	f.seq++
	id := fmt.Sprintf("%s-%d", f.name, f.seq)
	ref := core.Short(in.Key)
	if !f.Lie {
		args := make(map[string]any, len(in.Args))
		for k, v := range in.Args {
			args[k] = v
		}
		if f.Records == nil {
			f.Records = map[string]adapters.Record{}
		}
		f.Records[ref] = adapters.Record{"ref": ref, "action": in.Action, "args": args, "id": id}
	}
	return adapters.Reply{Status: 201, ID: id}, nil
}

func (f *Fake) ReadBack(_ context.Context, in core.Intent, _ adapters.Reply) (adapters.Verdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.LagCalls > 0 {
		f.LagCalls--
		return adapters.Verdict{State: adapters.StateNotApplied, Evidence: core.EvObserved, Note: "not visible yet"}, nil
	}
	rec, ok := f.Records[core.Short(in.Key)]
	if !ok {
		return adapters.Verdict{State: adapters.StateNotApplied, Evidence: core.EvObserved, Note: "no record found"}, nil
	}
	if stored, ok := rec["args"].(map[string]any); ok && !argsMatch(stored, in.Args) {
		return adapters.Verdict{State: adapters.StateNotApplied, Evidence: core.EvObserved,
			Note: "a record carries our reference but its values differ from ours"}, nil
	}
	id, _ := rec["id"].(string)
	return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: id}, nil
}

// argsMatch is the check a real adapter makes: every field we hold that the
// record also holds must agree. A field the record lacks is not held against it.
func argsMatch(rec, want map[string]any) bool {
	for k, w := range want {
		g, ok := rec[k]
		if !ok {
			continue
		}
		wb, _ := json.Marshal(w)
		gb, _ := json.Marshal(g)
		if string(wb) != string(gb) {
			return false
		}
	}
	return true
}

func (f *Fake) Health(context.Context) adapters.Health {
	return adapters.Health{OK: true, Mode: adapters.ModeStandin, CheckedAt: time.Now()}
}
