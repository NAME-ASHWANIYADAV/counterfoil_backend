package kernel

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"

	"counterfoil/internal/core"
)

// FieldPolicy is policy/fields.json: which fields of a person or a case
// each role may see (spec §6, the third layer after action permissions
// and record scope). Deny by default: a role it does not list sees no
// field, and a field it does not name is never allowed.
type FieldPolicy struct {
	Format string                `json:"format"`
	Fields map[string]string     `json:"fields"`
	Roles  map[string]RoleFields `json:"roles"`
}

// RoleFields lists a role's fields; OwnFields, when set, applies to the
// viewer's own record instead.
type RoleFields struct {
	Fields    []string `json:"fields"`
	OwnFields []string `json:"own_fields,omitempty"`
	Note      string   `json:"note,omitempty"`
}

// LoadFieldPolicy reads and checks the field policy: every field a role
// names must be declared (or "*").
func LoadFieldPolicy(path string) (*FieldPolicy, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("fields: %w", err)
	}
	var p FieldPolicy
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("fields: %w", err)
	}
	if p.Format != "counterfoil.fields/v1" {
		return nil, fmt.Errorf("fields: format must be counterfoil.fields/v1")
	}
	for role, rf := range p.Roles {
		for _, f := range append(slices.Clone(rf.Fields), rf.OwnFields...) {
			if _, ok := p.Fields[f]; !ok && f != "*" {
				return nil, fmt.Errorf("fields: role %s names undeclared field %q", role, f)
			}
		}
	}
	return &p, nil
}

// Allows reports whether role may see field; own is true when the record
// is the viewer's own.
func (p *FieldPolicy) Allows(role string, own bool, field string) bool {
	if p == nil || role == "" {
		return false
	}
	rf, ok := p.Roles[role]
	if !ok {
		return false
	}
	list := rf.Fields
	if own && rf.OwnFields != nil {
		list = rf.OwnFields
	}
	if _, declared := p.Fields[field]; !declared {
		return false
	}
	return slices.Contains(list, "*") || slices.Contains(list, field)
}

// Employee returns e with every field the role may not see zeroed.
func (p *FieldPolicy) Employee(role string, own bool, e core.Employee) core.Employee {
	v := reflect.ValueOf(&e).Elem()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		tag := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if !p.Allows(role, own, tag) {
			v.Field(i).SetZero()
		}
	}
	return e
}

// FieldPolicy is the loaded policy/fields.json (read-only once loaded).
func (a *App) FieldPolicy() *FieldPolicy { return a.fields }

// FormatINR renders an amount the Indian way: ₹12,34,567.00, and a
// recovery with a leading minus.
func FormatINR(f float64) string {
	neg := ""
	if f < 0 {
		neg, f = "−", -f
	}
	s := fmt.Sprintf("%.2f", f)
	parts := strings.SplitN(s, ".", 2)
	ip := parts[0]
	if len(ip) > 3 {
		head, tail := ip[:len(ip)-3], ip[len(ip)-3:]
		var hp []string
		for len(head) > 2 {
			hp = append([]string{head[len(head)-2:]}, hp...)
			head = head[:len(head)-2]
		}
		if head != "" {
			hp = append([]string{head}, hp...)
		}
		ip = strings.Join(hp, ",") + "," + tail
	}
	return neg + "₹" + ip + "." + parts[1]
}
