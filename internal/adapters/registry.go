package adapters

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
)

// BindingsFormat is the only bindings format this build understands.
const BindingsFormat = "counterfoil.bindings/v1"

// Sentinel errors returned (wrapped) by Resolve.
var (
	ErrUnboundFamily   = errors.New("action family is not bound to an adapter")
	ErrNoAdapter       = errors.New("bound adapter is not registered")
	ErrNoContractEntry = errors.New("adapter contract does not declare the action")
)

// Bindings maps each action family (text before the first dot) to an adapter name.
type Bindings struct {
	Format   string            `json:"format"`
	Families map[string]string `json:"families"`
}

// LoadBindings reads and validates a bindings file.
func LoadBindings(path string) (Bindings, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Bindings{}, fmt.Errorf("load bindings %s: %w", path, err)
	}
	var out Bindings
	if err := json.Unmarshal(b, &out); err != nil {
		return Bindings{}, fmt.Errorf("load bindings %s: %w", path, err)
	}
	if out.Format != BindingsFormat {
		return Bindings{}, fmt.Errorf("load bindings %s: format %q is not %q", path, out.Format, BindingsFormat)
	}
	if len(out.Families) == 0 {
		return Bindings{}, fmt.Errorf("load bindings %s: no families bound", path)
	}
	for fam, name := range out.Families {
		if fam == "" || name == "" {
			return Bindings{}, fmt.Errorf("load bindings %s: family %q has adapter %q; both must be non-empty", path, fam, name)
		}
	}
	return out, nil
}

// Family returns the text before the first dot; with no dot, the whole action.
func Family(action string) string {
	if i := strings.IndexByte(action, '.'); i >= 0 {
		return action[:i]
	}
	return action
}

// Registry holds the registered adapters and the family bindings. Register
// during setup; Resolve and the other readers are safe for concurrent use.
type Registry struct {
	mu       sync.RWMutex
	bindings Bindings
	adapters map[string]Adapter
}

// NewRegistry returns an empty registry using the given bindings.
func NewRegistry(b Bindings) *Registry {
	return &Registry{bindings: b, adapters: map[string]Adapter{}}
}

// Register adds an adapter. A nil adapter, an invalid contract or a duplicate
// name is an error.
func (r *Registry) Register(a Adapter) error {
	if a == nil {
		return errors.New("register: nil adapter")
	}
	name := a.Name()
	if name == "" {
		return errors.New("register: adapter has an empty name")
	}
	if err := a.Contract().Validate(); err != nil {
		return fmt.Errorf("register adapter %q: %w", name, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.adapters[name]; dup {
		return fmt.Errorf("register: adapter %q is already registered", name)
	}
	r.adapters[name] = a
	return nil
}

// Resolve finds the adapter bound to the action's family and its spec for the action.
func (r *Registry) Resolve(action string) (Adapter, ActionSpec, error) {
	fam := Family(action)
	name, ok := r.bindings.Families[fam]
	if !ok {
		return nil, ActionSpec{}, fmt.Errorf("resolve %q: family %q: %w", action, fam, ErrUnboundFamily)
	}
	a, ok := r.Adapter(name)
	if !ok {
		return nil, ActionSpec{}, fmt.Errorf("resolve %q: family %q is bound to adapter %q: %w", action, fam, name, ErrNoAdapter)
	}
	spec, ok := a.Contract().Spec(action)
	if !ok {
		return nil, ActionSpec{}, fmt.Errorf("resolve %q: adapter %q: %w", action, name, ErrNoContractEntry)
	}
	return a, spec, nil
}

// Validate reports every bound adapter that is not registered, sorted by name.
func (r *Registry) Validate() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	seen := map[string]bool{}
	var missing []string
	for _, name := range r.bindings.Families {
		if _, ok := r.adapters[name]; !ok && !seen[name] {
			seen[name] = true
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf("bindings name adapters that are not registered: %s", strings.Join(missing, ", "))
}

// Families returns a copy of the bindings: action family -> adapter name.
func (r *Registry) Families() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]string, len(r.bindings.Families))
	for k, v := range r.bindings.Families {
		out[k] = v
	}
	return out
}

// Adapters returns all registered adapters sorted by name.
func (r *Registry) Adapters() []Adapter {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.adapters))
	for n := range r.adapters {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]Adapter, 0, len(names))
	for _, n := range names {
		out = append(out, r.adapters[n])
	}
	return out
}

// Adapter returns the registered adapter with the given name.
func (r *Registry) Adapter(name string) (Adapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[name]
	return a, ok
}
