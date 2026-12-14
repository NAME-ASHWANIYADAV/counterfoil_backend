package adapters

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

const validPath = "testdata/valid.json"

func loadValid(t *testing.T) Contract {
	t.Helper()
	c, err := LoadContract(validPath)
	if err != nil {
		t.Fatalf("load valid: %v", err)
	}
	return c
}

func TestValidContractLoads(t *testing.T) {
	c := loadValid(t)
	spec, ok := c.Spec("itsm.ticket.create")
	if !ok {
		t.Fatal("Spec(itsm.ticket.create) not found")
	}
	if spec.Idempotency != IdemSearchBeforeCreate || spec.ReadBack != ReadBackByRef {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	if _, ok := c.Spec("nope"); ok {
		t.Fatal("unknown action should not be found")
	}
}

func TestLoadContractErrors(t *testing.T) {
	_, err := LoadContract("testdata/missing.json")
	if err == nil || !strings.Contains(err.Error(), "testdata/missing.json") {
		t.Fatalf("want error naming path, got %v", err)
	}
	bad := t.TempDir() + "/bad.json"
	os.WriteFile(bad, []byte("{not json"), 0o600)
	if _, err := LoadContract(bad); err == nil || !strings.Contains(err.Error(), "bad.json") {
		t.Fatalf("want error naming path, got %v", err)
	}
}

func TestValidateRejects(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(c *Contract)
		want   []string
	}{
		{"wrong format", func(c *Contract) { c.Format = "counterfoil.adapter/v0" }, []string{"counterfoil.adapter/v0"}},
		{"empty adapter", func(c *Contract) { c.Adapter = "" }, []string{"adapter"}},
		{"bad mode", func(c *Contract) { c.Mode = "live" }, []string{"mode", "live"}},
		{"bad idempotency", func(c *Contract) {
			s := c.Actions["itsm.ticket.create"]
			s.Idempotency = "exactly_once"
			c.Actions["itsm.ticket.create"] = s
		}, []string{"itsm.ticket.create", "exactly_once"}},
		{"bad read_back", func(c *Contract) {
			s := c.Actions["itsm.ticket.create"]
			s.ReadBack = "telepathy"
			c.Actions["itsm.ticket.create"] = s
		}, []string{"itsm.ticket.create", "telepathy"}},
		{"bad evidence", func(c *Contract) {
			s := c.Actions["itsm.ticket.create"]
			s.Evidence = "certain"
			c.Actions["itsm.ticket.create"] = s
		}, []string{"itsm.ticket.create", "certain"}},
		{"empty write_fields", func(c *Contract) {
			s := c.Actions["itsm.ticket.create"]
			s.WriteFields = nil
			c.Actions["itsm.ticket.create"] = s
		}, []string{"itsm.ticket.create", "write_fields"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := loadValid(t)
			tt.mutate(&c)
			err := c.Validate()
			if err == nil {
				t.Fatal("want error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("error %q should mention %q", err, w)
				}
			}
		})
	}
}

func TestCheckArgsRefusesUnlisted(t *testing.T) {
	spec, _ := loadValid(t).Spec("itsm.ticket.create")
	if err := spec.CheckArgs(map[string]any{"subject": "x", "email": "a@b.c"}); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	err := spec.CheckArgs(map[string]any{"subject": "x", "salary": 1, "ssn": "n"})
	var fe *FieldError
	if !errors.As(err, &fe) {
		t.Fatalf("want *FieldError, got %v", err)
	}
	if !reflect.DeepEqual(fe.Refused, []string{"salary", "ssn"}) {
		t.Fatalf("Refused = %v", fe.Refused)
	}
	if !strings.Contains(fe.Error(), "salary") {
		t.Fatalf("Error() = %q", fe.Error())
	}
}

func TestIdentityArgsEmptyReturnsCopy(t *testing.T) {
	args := map[string]any{"a": 1, "b": "x"}
	got := ActionSpec{}.IdentityArgs(args)
	if !reflect.DeepEqual(got, args) {
		t.Fatalf("got %v", got)
	}
	got["a"] = 2
	if args["a"] != 1 {
		t.Fatal("returned map is not an independent copy")
	}
}

func TestIdentityArgsSubset(t *testing.T) {
	spec := ActionSpec{IdentityFields: []string{"employee_id", "kind"}}
	args := map[string]any{"employee_id": "E1", "kind": "leaver", "note": "n"}
	got := spec.IdentityArgs(args)
	want := map[string]any{"employee_id": "E1", "kind": "leaver"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	// missing keys are omitted
	got = spec.IdentityArgs(map[string]any{"kind": "k"})
	if !reflect.DeepEqual(got, map[string]any{"kind": "k"}) {
		t.Fatalf("got %v", got)
	}
}
