package kernel

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
)

// The readiness board (plan 3.8): per joiner case, the state of each step;
// Admin's open rows, the rows Admin marked Cannot do (F9), card numbers held
// by two people (F7) and rows carrying a Ref Counterfoil never issued (F3).
// Everything here is read: the board fixes nothing.

// ReadinessStep is one step's state on the board.
type ReadinessStep struct {
	ID, Title, Status, Evidence string
}

// ReadinessRow is one joiner case on the board.
type ReadinessRow struct {
	CaseID, EmployeeID, Name, ManagerID string
	DOJ, Unit, Location, Status         string
	Late, Urgent, Withdrawn             bool
	Steps                               []ReadinessStep
	SeatCard, SeatNo, CardNo, SeatDue   string
	Red                                 bool
	Why                                 []string
}

// SheetRow is one row of Admin's sheet as the board shows it.
type SheetRow struct {
	RowID, Ref, CaseID, EmployeeID, Name string
	Date, Location, Unit, Request        string
	Status, SeatNo, CardNo, AdminNote    string
	Due                                  string
	Overdue                              bool
}

// CardClash is a card number on more than one active person (F7).
type CardClash struct {
	CardNo  string
	Holders []string // "Name (ID)"
	Cases   []string
}

// Readiness is the whole board.
type Readiness struct {
	Today    string
	Rows     []ReadinessRow
	Open     []SheetRow
	CannotDo []SheetRow
	Clashes  []CardClash
	Unknown  []SheetRow
	SheetErr string
	Health   adapters.Health
}

// boardSteps are the steps the board shows, in journey order.
var boardSteps = []string{"kit_confirm", "it_ticket", "account", "seat_card", "seat_card_check", "welcome_mail", "day1_check", "enable"}

// Readiness builds the board from the cases, the ledger and one read of
// Admin's sheet.
func (a *App) Readiness() Readiness {
	today := fdate(a.today())
	out := Readiness{Today: today}
	// Our rows: Ref -> case, from every cards.issue intent on record.
	refCase := map[string]string{}
	for _, in := range a.ledger.All() {
		if in.Action == "cards.issue" {
			refCase[core.Short(in.Key)] = in.CaseID
		}
	}
	if ad, _, err := a.adapters.Resolve("cards.issue"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*a.cfg.DispatchTimeout)
		out.Health = ad.Health(ctx)
		cancel()
	}
	rows, err := a.sheetRows("cards.issue", "")
	if err != nil {
		out.SheetErr = "the Admin sheet could not be read: " + err.Error()
	}
	byCase := map[string]SheetRow{}
	cardHolders := map[string]map[string]bool{} // card -> "Name (ID)"
	cardCases := map[string][]string{}
	for _, r := range rows {
		sr := SheetRow{RowID: str(r, "id"), Ref: str(r, "ref"), EmployeeID: str(r, "employee_id"), Name: str(r, "name"),
			Date: str(r, "date"), Location: str(r, "location"), Unit: str(r, "unit"), Request: str(r, "request"),
			Status: strings.TrimSpace(str(r, "status")), SeatNo: strings.TrimSpace(str(r, "seat_no")),
			CardNo: strings.TrimSpace(str(r, "card_no")), AdminNote: str(r, "admin_note")}
		cid, ours := refCase[sr.Ref]
		if !ours {
			if sr.Ref != "" {
				out.Unknown = append(out.Unknown, sr) // F3: listed, otherwise ignored
			}
			continue
		}
		sr.CaseID = cid
		if c, ok := a.Case(cid); ok {
			sr.Due = factStr(c, "seat_card_due")
		}
		byCase[cid] = sr
		if sr.Request == "Cancelled" {
			continue
		}
		done := strings.EqualFold(sr.Status, "Done") && sr.SeatNo != "" && sr.CardNo != ""
		switch {
		case strings.EqualFold(sr.Status, "Cannot do"):
			out.CannotDo = append(out.CannotDo, sr)
		case !done:
			sr.Overdue = sr.Due != "" && sr.Due < today
			out.Open = append(out.Open, sr)
		}
		if sr.CardNo != "" {
			if cardHolders[sr.CardNo] == nil {
				cardHolders[sr.CardNo] = map[string]bool{}
			}
			cardHolders[sr.CardNo][fmt.Sprintf("%s (%s)", sr.Name, sr.EmployeeID)] = true
			cardCases[sr.CardNo] = append(cardCases[sr.CardNo], cid)
		}
	}
	// Cards already held by people on file count too.
	for _, e := range a.Employees() {
		if e.CardID != "" && cardHolders[e.CardID] != nil {
			cardHolders[e.CardID][fmt.Sprintf("%s (%s)", e.Name, e.ID)] = true
		}
	}
	clashCase := map[string]string{}
	for card, hs := range cardHolders {
		if len(hs) < 2 {
			continue
		}
		cl := CardClash{CardNo: card, Cases: cardCases[card]}
		for h := range hs {
			cl.Holders = append(cl.Holders, h)
		}
		sort.Strings(cl.Holders)
		out.Clashes = append(out.Clashes, cl)
		for _, cid := range cl.Cases {
			clashCase[cid] = card
		}
	}
	sort.Slice(out.Clashes, func(i, j int) bool { return out.Clashes[i].CardNo < out.Clashes[j].CardNo })

	for _, c := range a.Cases() {
		if c.Package != "onboarding" || c.Status != core.CaseOpen {
			continue
		}
		emp, _ := a.Employee(c.EmployeeID)
		rr := ReadinessRow{CaseID: c.ID, EmployeeID: c.EmployeeID, Name: emp.Name, ManagerID: emp.ManagerID,
			DOJ: factStr(c, "joining_date"), Unit: factStr(c, "l1_unit"), Location: emp.Location, Status: string(c.Status),
			Late: c.Facts["late_joiner"] == true, Urgent: c.Facts["urgent"] == true, Withdrawn: c.Facts["withdrawn"] == true,
			SeatCard: factStr(c, "seat_card_state"), SeatNo: factStr(c, "seat_no"), CardNo: factStr(c, "card_no"),
			SeatDue: factStr(c, "seat_card_due")}
		for _, id := range boardSteps {
			def, ok := a.stepDef(c.ID, id)
			st := c.Steps[id]
			if !ok || st == nil {
				continue
			}
			rr.Steps = append(rr.Steps, ReadinessStep{ID: id, Title: def.Title, Status: string(st.Status), Evidence: st.Evidence})
			if st.Status == core.StepInDoubt {
				rr.Red = true
				rr.Why = append(rr.Why, def.Title+": in doubt")
			}
		}
		if sr, ok := byCase[c.ID]; ok && strings.EqualFold(sr.Status, "Cannot do") {
			rr.Red = true
			rr.Why = append(rr.Why, "Admin: Cannot do — "+firstNonEmpty(sr.AdminNote, "no note"))
		}
		if card, ok := clashCase[c.ID]; ok {
			rr.Red = true
			rr.Why = append(rr.Why, "card "+card+" is held by another person")
		}
		if rr.SeatDue != "" && rr.SeatDue < today && rr.SeatCard != "done" && !rr.Withdrawn {
			rr.Why = append(rr.Why, "Admin's row is overdue (due "+rr.SeatDue+")")
		}
		out.Rows = append(out.Rows, rr)
	}
	sort.Slice(out.Rows, func(i, j int) bool {
		if out.Rows[i].DOJ != out.Rows[j].DOJ {
			return out.Rows[i].DOJ < out.Rows[j].DOJ
		}
		return out.Rows[i].CaseID < out.Rows[j].CaseID
	})
	return out
}
