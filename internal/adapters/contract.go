package adapters

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"counterfoil/internal/core"
)

// ContractFormat is the only contract format this build understands.
const ContractFormat = "counterfoil.adapter/v1"

// Adapter modes.
const (
	ModeReal    = "real"
	ModeStandin = "standin"
)

// Idempotency strategies: how a repeated send is kept from duplicating.
const (
	IdemNativeKey          = "native_key"
	IdemSearchBeforeCreate = "search_before_create"
	IdemNaturalKey         = "natural_key"
	IdemConvergent         = "convergent"
)

// Read-back strategies: how an effect is looked up afterwards.
const (
	ReadBackByID         = "by_id"
	ReadBackByRef        = "by_ref"
	ReadBackByNaturalKey = "by_natural_key"
	ReadBackStateProbe   = "state_probe"
)

// Contract is the declared shape of one adapter, loaded from JSON.
type Contract struct {
	Format     string                `json:"format"`
	Adapter    string                `json:"adapter"`
	System     string                `json:"system"`
	Mode       string                `json:"mode"`
	Auth       string                `json:"auth"`
	Env        []string              `json:"env"`
	Actions    map[string]ActionSpec `json:"actions"`
	ReadFields []string              `json:"read_fields"`
}

// ActionSpec declares one action: what may be sent and how it is confirmed.
type ActionSpec struct {
	IdentityFields []string          `json:"identity_fields"`
	WriteFields    []string          `json:"write_fields"`
	Idempotency    string            `json:"idempotency"`
	ReadBack       string            `json:"read_back"`
	Evidence       string            `json:"evidence"`
	LagSeconds     int               `json:"lag_seconds"`
	Params         map[string]string `json:"params"`
}

// FieldError reports arguments that the action does not allow to be sent.
type FieldError struct {
	Refused []string
}

func (e *FieldError) Error() string {
	return "fields not allowed by contract: " + strings.Join(e.Refused, ", ")
}

// LoadContract reads and validates a contract file.
func LoadContract(path string) (Contract, error) {
	var c Contract
	b, err := os.ReadFile(path)
	if err != nil {
		return c, fmt.Errorf("load contract %s: %w", path, err)
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return Contract{}, fmt.Errorf("load contract %s: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return Contract{}, fmt.Errorf("load contract %s: %w", path, err)
	}
	return c, nil
}

func oneOf(v string, allowed ...string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

// Validate checks the contract is well formed.
func (c Contract) Validate() error {
	if c.Format != ContractFormat {
		return fmt.Errorf("contract format %q is not %q", c.Format, ContractFormat)
	}
	if c.Adapter == "" {
		return fmt.Errorf("contract has an empty adapter name")
	}
	if !oneOf(c.Mode, ModeReal, ModeStandin) {
		return fmt.Errorf("contract mode %q must be %q or %q", c.Mode, ModeReal, ModeStandin)
	}
	names := make([]string, 0, len(c.Actions))
	for n := range c.Actions {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		a := c.Actions[n]
		if len(a.WriteFields) == 0 {
			return fmt.Errorf("action %q has empty write_fields", n)
		}
		if !oneOf(a.Idempotency, IdemNativeKey, IdemSearchBeforeCreate, IdemNaturalKey, IdemConvergent) {
			return fmt.Errorf("action %q has unknown idempotency %q", n, a.Idempotency)
		}
		if !oneOf(a.ReadBack, ReadBackByID, ReadBackByRef, ReadBackByNaturalKey, ReadBackStateProbe) {
			return fmt.Errorf("action %q has unknown read_back %q", n, a.ReadBack)
		}
		if !oneOf(a.Evidence, core.EvReplyOnly, core.EvObserved, core.EvAttributed) {
			return fmt.Errorf("action %q has unknown evidence %q", n, a.Evidence)
		}
	}
	return nil
}

// Spec returns the declared spec for an action.
func (c Contract) Spec(action string) (ActionSpec, bool) {
	s, ok := c.Actions[action]
	return s, ok
}

// CheckArgs refuses any argument not listed in write_fields. Identity fields
// are not implicitly allowed. Refused keys are returned sorted.
func (s ActionSpec) CheckArgs(args map[string]any) error {
	allowed := make(map[string]bool, len(s.WriteFields))
	for _, f := range s.WriteFields {
		allowed[f] = true
	}
	var refused []string
	for k := range args {
		if !allowed[k] {
			refused = append(refused, k)
		}
	}
	if len(refused) == 0 {
		return nil
	}
	sort.Strings(refused)
	return &FieldError{Refused: refused}
}

// IdentityArgs returns the arguments that identify the intent. With no
// identity fields declared, that is a copy of all arguments. The result is
// always a new map.
func (s ActionSpec) IdentityArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	if len(s.IdentityFields) == 0 {
		for k, v := range args {
			out[k] = v
		}
		return out
	}
	for _, f := range s.IdentityFields {
		if v, ok := args[f]; ok {
			out[f] = v
		}
	}
	return out
}
