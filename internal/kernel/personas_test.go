package kernel

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"counterfoil/internal/hris"
)

type rowSource map[string]hris.Associate

func (r rowSource) Get(_ context.Context, id string) (hris.Associate, error) {
	if a, ok := r[id]; ok {
		return a, nil
	}
	return hris.Associate{}, os.ErrNotExist
}

// 6.6: rules/personas.json maps each persona to a row of the HRIS file by
// associate ID only: no name, mailbox or other value of a row is in the
// repository.
func TestPersonasFileHoldsIDsOnly(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "rules", "personas.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for k := range raw {
		if k != "format" && k != "note" && k != "rows" {
			t.Fatalf("personas.json has key %q", k)
		}
	}
	var rows map[string]string
	if err := json.Unmarshal(raw["rows"], &rows); err != nil {
		t.Fatalf("rows must map a persona to an associate id: %v", err)
	}
	id := regexp.MustCompile(`^[0-9]{3,10}$`)
	for u, v := range rows {
		if !id.MatchString(v) {
			t.Fatalf("persona %s maps to %q, not an associate id", u, v)
		}
	}
	if len(rows) < 6 {
		t.Fatalf("only %d personas mapped", len(rows))
	}
}

// The mapped row is read from the HRIS source at run time; a persona
// whose row is not in the loaded file says so.
func TestPersonaRowReadAtRunTime(t *testing.T) {
	src := rowSource{}
	a, _ := newTestApp(t, func(c *Config) { c.HRISSource = src })
	rows := a.PersonaRows()
	var user, id string
	for u, v := range rows {
		user, id = u, v
		break
	}
	if user == "" {
		t.Fatal("no persona mapped")
	}
	if _, ok, err := a.PersonaRow(user); ok || err != nil {
		t.Fatalf("row before the file is loaded: ok=%v err=%v", ok, err)
	}
	src[id] = hris.Associate{ID: id, Name: "Synthetic Person", L1Unit: "Engg"}
	got, ok, err := a.PersonaRow(user)
	if err != nil || !ok || got.Name != "Synthetic Person" {
		t.Fatalf("row = %+v ok=%v err=%v", got, ok, err)
	}
	if _, ok, _ := a.PersonaRow("nobody"); ok {
		t.Fatal("an unmapped persona has a row")
	}
}
