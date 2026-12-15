// Package seed creates test accounts in a directory through its adapter
// (cfoil seed-entra, O3): every associate on notice in the HRIS workbook
// and a few active ones, so the exit and joiner journeys have accounts to
// act on in a test tenant. It is a dry run unless apply is set, writes
// only to a dummy domain, and finds before it creates, so running it again
// creates nothing new. Output names associate IDs only.
package seed

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
	"counterfoil/internal/hris"
)

// ActCreate is the directory action used.
const ActCreate = "directory.account.create"

// Pick returns every associate on notice (not terminated) and the first
// `active` active ones, each group in associate ID order.
func Pick(all []hris.Associate, active int) []hris.Associate {
	var notice, act []hris.Associate
	for _, a := range all {
		switch {
		case a.ID == "" || a.IsTerminated:
		case a.IsOnNotice:
			notice = append(notice, a)
		case strings.EqualFold(a.Status, "active"):
			act = append(act, a)
		}
	}
	byID := func(s []hris.Associate) { sort.Slice(s, func(i, j int) bool { return s[i].ID < s[j].ID }) }
	byID(notice)
	byID(act)
	if len(act) > active {
		act = act[:active]
	}
	return append(notice, act...)
}

// DummyDomain reports whether d is a domain no real organisation's mail
// uses: a reserved test name (.example, .test, .invalid, .localhost) or a
// tenant's own initial domain (name.onmicrosoft.com).
func DummyDomain(d string) bool {
	d = strings.ToLower(strings.TrimSpace(d))
	for _, s := range []string{".example", ".test", ".invalid", ".localhost"} {
		if strings.HasSuffix(d, s) && len(d) > len(s) {
			return true
		}
	}
	if name, ok := strings.CutSuffix(d, ".onmicrosoft.com"); ok && name != "" && !strings.Contains(name, ".") {
		return true
	}
	return false
}

// Line is one associate's outcome.
type Line struct {
	AssociateID string
	OnNotice    bool
	Outcome     string // would create, created, sent (unconfirmed), exists, error
	Detail      string
}

func (l Line) String() string {
	who := "active"
	if l.OnNotice {
		who = "on notice"
	}
	s := fmt.Sprintf("%-10s %-9s %s", l.AssociateID, who, l.Outcome)
	if l.Detail != "" {
		s += ": " + l.Detail
	}
	return s
}

// Intent is the create intent for one associate; its key depends only on
// the associate, so every run looks for the same reference.
func Intent(a hris.Associate) core.Intent {
	args := map[string]any{"employee_id": a.ID, "name": a.Name, "email": a.WorkEmail, "enabled": true}
	return core.Intent{Key: core.IntentKey("SEED-"+a.ID, "seed_entra", ActCreate, map[string]any{"employee_id": a.ID}),
		CaseID: "SEED-" + a.ID, StepID: "seed_entra", Action: ActCreate, Args: args}
}

// Run seeds the accounts through ad. domain is the directory's domain;
// anything but a dummy domain is refused before any call.
func Run(ctx context.Context, ad adapters.Adapter, people []hris.Associate, domain string, apply bool) ([]Line, error) {
	if !DummyDomain(domain) {
		return nil, fmt.Errorf("seed: %q is not a dummy domain (.example, .test, .invalid, .localhost or name.onmicrosoft.com); nothing was created", domain)
	}
	if _, ok := ad.Contract().Spec(ActCreate); !ok {
		return nil, fmt.Errorf("seed: the %s adapter has no %s", ad.Name(), ActCreate)
	}
	var out []Line
	for _, a := range people {
		in := Intent(a)
		l := Line{AssociateID: a.ID, OnNotice: a.IsOnNotice}
		_, found, err := ad.Find(ctx, in)
		switch {
		case err != nil:
			l.Outcome, l.Detail = "error", errText(err)
		case found:
			l.Outcome = "exists"
		case !apply:
			l.Outcome = "would create"
		default:
			if _, err := ad.Send(ctx, in); err != nil {
				l.Outcome, l.Detail = "error", errText(err)
			} else if v, err := ad.ReadBack(ctx, in, adapters.Reply{}); err != nil || v.State != adapters.StateApplied {
				l.Outcome, l.Detail = "sent", "not confirmed by the read-back yet (directory lag?); run again to check: "+v.Note
			} else {
				l.Outcome = "created"
			}
		}
		out = append(out, l)
	}
	return out, nil
}

func errText(err error) string {
	if errors.Is(err, adapters.ErrConflict) {
		return "an account with this employee id exists and is not ours; left alone"
	}
	return err.Error()
}
