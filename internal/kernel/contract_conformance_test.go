package kernel

import (
	"fmt"
	"path/filepath"
	"sort"
	"testing"

	"counterfoil/internal/adapters"
)

// Each real adapter's contract must declare every action the journeys
// send to its family, and allow every field they send, so switching a
// family's binding from the stand-in cannot silently drop a field or
// refuse a step. Bindings are read from bindings.real.example.json;
// contracts from integrations/contracts.real/.
func TestRealContractsCoverJourneyFields(t *testing.T) {
	root := filepath.Join("..", "..", "integrations")
	b, err := adapters.LoadBindings(filepath.Join(root, "bindings.real.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	stand, err := adapters.LoadContract(filepath.Join(root, "contracts", "standin.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The e-signature stand-in has its own contract: merge its actions.
	es, err := adapters.LoadContract(filepath.Join(root, "contracts", "esign_standin.json"))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range es.Actions {
		stand.Actions[k] = v
	}
	real := map[string]adapters.Contract{} // family -> real contract
	for _, name := range []string{"zoho_desk", "entra", "outlook", "teams", "docusign", "admin_excel"} {
		c, err := adapters.LoadContract(filepath.Join(root, "contracts.real", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if c.Mode != adapters.ModeReal {
			t.Errorf("%s: mode %q, want real", name, c.Mode)
		}
		found := false
		for fam, bound := range b.Families {
			if bound == name {
				real[fam] = c
				found = true
			}
		}
		if !found {
			t.Errorf("%s is bound to no family in the example bindings", name)
		}
	}
	// Every action the stand-in serves for a switched family, with the
	// same identity fields, so the switch re-derives the same intent keys.
	for action, ss := range stand.Actions {
		if c, ok := real[adapters.Family(action)]; ok {
			rs, ok := c.Spec(action)
			if !ok {
				t.Errorf("%s: %s is served by the stand-in but missing from the real contract", c.Adapter, action)
				continue
			}
			if fmt.Sprint(rs.IdentityFields) != fmt.Sprint(ss.IdentityFields) {
				t.Errorf("%s: %s identity_fields %v, the stand-in's %v", c.Adapter, action, rs.IdentityFields, ss.IdentityFields)
			}
		}
	}
	// Every field the journeys send, from the packages' own effect steps.
	a, _ := newTestApp(t)
	n := 0
	for _, p := range a.Packages() {
		c := openTestCase(t, a, fmt.Sprintf("CONF-%s", p.Manifest.Name), p.Manifest.Name, exitEmp)
		if c.Facts == nil {
			c.Facts = map[string]any{}
		}
		c.Facts["urgent"] = true // the update's optional priority
		for _, def := range p.Manifest.Steps {
			if def.Effect == nil || def.Effect.Target == "internal" {
				continue
			}
			rc, ok := real[adapters.Family(def.Effect.Action)]
			if !ok {
				continue
			}
			spec, ok := rc.Spec(def.Effect.Action)
			if !ok {
				t.Errorf("%s step %s: %s missing from %s", p.Manifest.Name, def.ID, def.Effect.Action, rc.Adapter)
				continue
			}
			args := a.effectArgs(c, def)
			if def.Effect.Action == "mail.send" {
				for k, v := range a.milestoneArgs(c, StepDef{Effect: &EffectDef{Action: "mail.send"}}) {
					args[k] = v
				}
			}
			if err := spec.CheckArgs(args); err != nil {
				keys := make([]string, 0, len(args))
				for k := range args {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				t.Errorf("%s step %s (%s): %v (sends %v)", p.Manifest.Name, def.ID, def.Effect.Action, err, keys)
			}
			n++
		}
	}
	if n == 0 {
		t.Fatal("no journey effect step reached a switched family")
	}
}
