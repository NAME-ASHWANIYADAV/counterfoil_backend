package webapp

import (
	"net/http"
	"reflect"
	"strings"

	"counterfoil/internal/core"
	"counterfoil/internal/kernel"
)

// The field filter (spec §6, third layer): every page and JSON response is
// filtered by the viewer's role, from policy/fields.json, before a
// template or the encoder sees it. It runs on a copy of the view model:
// a person's fields the role may not see are zeroed, and a case's facts,
// its settlement and a receipt's body are dropped unless allowed.

var (
	tEmployee = reflect.TypeOf(core.Employee{})
	tCase     = reflect.TypeOf(core.Case{})
	tReceipt  = reflect.TypeOf(core.Receipt{})
	tFF       = reflect.TypeOf(kernel.FFFacts{})
)

type scrubber struct {
	fp     *kernel.FieldPolicy
	app    *kernel.App
	u      core.User
	redact []string // identifier values the viewer may not see, hidden in free text too
}

// textFields are the identifier fields whose values are also hidden from
// free text (a step's note, a fact's value): distinctive enough to find.
var textFields = []string{"email", "card_id", "payroll_id", "assets"}

// filterFor returns data as u may see it.
func (s *Server) filterFor(u core.User, data any) any {
	if data == nil {
		return nil
	}
	sc := scrubber{fp: s.app.FieldPolicy(), app: s.app, u: u}
	allowed, hidden := map[string]bool{}, map[string]bool{}
	for _, e := range s.app.Employees() {
		for _, f := range textFields {
			vals := []string{e.Email, e.CardID, e.PayrollID}[:0]
			switch f {
			case "email":
				vals = append(vals, e.Email)
			case "card_id":
				vals = append(vals, e.CardID)
			case "payroll_id":
				vals = append(vals, e.PayrollID)
			case "assets":
				vals = append(vals, e.Assets...)
			}
			ok := sc.allows(sc.own(e.ID), f)
			for _, v := range vals {
				if len(v) < 4 {
					continue
				}
				if ok {
					allowed[v] = true
				} else {
					hidden[v] = true
				}
			}
		}
	}
	for v := range hidden {
		if !allowed[v] {
			sc.redact = append(sc.redact, v)
		}
	}
	v := sc.copy(reflect.ValueOf(data), false, 0)
	if !v.IsValid() {
		return nil
	}
	return v.Interface()
}

func (sc scrubber) own(empID string) bool { return sc.u.EmpID != "" && sc.u.EmpID == empID }

func (sc scrubber) allows(own bool, field string) bool { return sc.fp.Allows(sc.u.Role, own, field) }

// subjectOwn reports whether a struct's designated subject (the field
// tagged `field:"subject"`: a person, a case, or an employee id) is the
// viewer. A struct without one is nobody's own: a record that merely
// references the viewer, as its manager or approver, is not theirs.
func (sc scrubber) subjectOwn(v reflect.Value) bool {
	for i := 0; i < v.NumField(); i++ {
		sf := v.Type().Field(i)
		if !sf.IsExported() || sf.Tag.Get("field") != "subject" {
			continue
		}
		f := v.Field(i)
		if f.Kind() == reflect.Pointer {
			if f.IsNil() {
				return false
			}
			f = f.Elem()
		}
		switch {
		case f.Type() == tEmployee:
			return sc.own(f.FieldByName("ID").String())
		case f.Type() == tCase:
			return sc.own(f.FieldByName("EmployeeID").String())
		case f.Kind() == reflect.String:
			return sc.own(f.String())
		}
		return false
	}
	return false
}

// caseOwn reports whether the case is the viewer's own.
func (sc scrubber) caseOwn(caseID string) bool {
	if caseID == "" || sc.u.EmpID == "" {
		return false
	}
	c, ok := sc.app.Case(caseID)
	return ok && sc.own(c.EmployeeID)
}

// copy returns a filtered deep copy of v. own is whether the enclosing
// struct's designated subject is the viewer; it reaches that struct's
// direct fields (and slices, maps and pointers of them), and every nested
// struct decides afresh from its own subject.
func (sc scrubber) copy(v reflect.Value, own bool, depth int) reflect.Value {
	if !v.IsValid() || depth > 40 {
		return v
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		if v.Elem().Type() == tFF && !sc.allows(own, "case.ff") {
			return reflect.Zero(v.Type())
		}
		n := reflect.New(v.Elem().Type())
		n.Elem().Set(sc.copy(v.Elem(), own, depth+1))
		return n
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		inner := sc.copy(v.Elem(), own, depth+1)
		n := reflect.New(v.Type()).Elem()
		n.Set(inner)
		return n
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		n := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			n.Index(i).Set(sc.copy(v.Index(i), own, depth+1))
		}
		return n
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		n := reflect.MakeMapWithSize(v.Type(), v.Len())
		it := v.MapRange()
		for it.Next() {
			n.SetMapIndex(it.Key(), sc.copy(it.Value(), own, depth+1))
		}
		return n
	case reflect.String:
		str := v.String()
		changed := false
		for _, h := range sc.redact {
			if strings.Contains(str, h) {
				str, changed = strings.ReplaceAll(str, h, "[hidden]"), true
			}
		}
		if changed {
			return reflect.ValueOf(str).Convert(v.Type())
		}
		return v
	case reflect.Struct:
		switch v.Type() {
		case tEmployee:
			e := v.Interface().(core.Employee)
			return reflect.ValueOf(sc.fp.Employee(sc.u.Role, sc.own(e.ID), e))
		case tFF:
			if !sc.allows(own, "case.ff") {
				return reflect.Zero(v.Type())
			}
		}
		n := reflect.New(v.Type()).Elem()
		n.Set(v)
		// Ownership comes from the record's own subject only, never from
		// a parent or a sibling.
		switch v.Type() {
		case tCase:
			own = sc.own(v.FieldByName("EmployeeID").String())
		case tReceipt:
			own = sc.caseOwn(v.FieldByName("CaseID").String())
		default:
			own = sc.subjectOwn(v)
		}
		for i := 0; i < v.NumField(); i++ {
			if !v.Type().Field(i).IsExported() {
				continue
			}
			n.Field(i).Set(sc.copy(v.Field(i), own, depth+1))
		}
		switch v.Type() {
		case tCase:
			f := n.FieldByName("Facts")
			switch {
			case !sc.allows(own, "case.facts"):
				f.SetZero()
			case !sc.allows(own, "case.ff") && !f.IsNil():
				f.SetMapIndex(reflect.ValueOf("ff"), reflect.Value{})
			}
		case tReceipt:
			if !sc.allows(own, "receipt.data") {
				n.FieldByName("Data").SetZero()
			}
		}
		return n
	}
	return v
}

// writeJSON filters v for the viewer and writes it.
func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, code int, v any) {
	u, _ := s.user(r)
	writeJSON(w, code, s.filterFor(u, v))
}

// recMux registers handlers and keeps the GET patterns, so the field-leak
// test walks every page there is.
type recMux struct{ s *Server }

func (m recMux) note(p string) {
	if strings.HasPrefix(p, "GET ") {
		m.s.getRoutes = append(m.s.getRoutes, p)
	}
}

func (m recMux) HandleFunc(p string, h func(http.ResponseWriter, *http.Request)) {
	m.note(p)
	m.s.mux.HandleFunc(p, h)
}

func (m recMux) Handle(p string, h http.Handler) {
	m.note(p)
	m.s.mux.Handle(p, h)
}

// GetRoutes lists the GET patterns the server registers.
func (s *Server) GetRoutes() []string { return append([]string(nil), s.getRoutes...) }
