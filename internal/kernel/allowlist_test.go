package kernel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"counterfoil/internal/core"
)

// O2: a mail goes out only to a recipient on the allowlist in force. One
// outside it is refused before the ledger, with a receipt that carries the
// recipient's hash, never the address, and HR Ops gets the item.
func TestAllowlistRefusesMailOutsideIt(t *testing.T) {
	a, srv := newTestApp(t)
	const notify = "admin.desk@corp.example" // rules/joiners.json
	c := openTestCase(t, a, "JOIN-AL1", "onboarding", exitEmp)
	def, _ := a.stepDef(c.ID, "seat_card_note")
	a.runEffect(c, def)
	if s := caseStepStatus(mustCase(t, a, c.ID), def.ID); s != core.StepDone {
		t.Fatalf("mail to an allowlisted mailbox: step %s", s)
	}
	sent := len(mockRecords(t, srv, "mail/messages", ""))

	proposeAndConfirm(t, a, "rules", "allowlist",
		`{"format": "counterfoil.allowlist/v1", "mailboxes": ["demo.team@corp.example"], "domains": ["team.example"], "channels": []}`)
	c2 := openTestCase(t, a, "JOIN-AL2", "onboarding", exitEmp)
	a.runEffect(c2, def)
	if s := caseStepStatus(mustCase(t, a, c2.ID), def.ID); s != core.StepInDoubt {
		t.Fatalf("mail outside the allowlist: step %s, want in doubt", s)
	}
	if n := len(mockRecords(t, srv, "mail/messages", "")); n != sent {
		t.Fatalf("messages = %d, want %d: a mail went outside the allowlist", n, sent)
	}
	var refused *core.Receipt
	for _, r := range a.Receipts(0, c2.ID) {
		if r.Action == "effect.refused" {
			refused = &r
		}
	}
	if refused == nil || str(refused.Data, "recipient_hash") != core.Hash([]byte(notify)) ||
		!strings.Contains(str(refused.Data, "reason"), "allowlist") {
		t.Fatalf("refusal receipt = %+v", refused)
	}
	b, err := os.ReadFile(filepath.Join(a.cfg.DataDir, "receipts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), notify) {
		t.Fatal("a receipt carries the recipient's address")
	}
	var item bool
	for _, it := range a.InDoubt(true) {
		if it.CaseID == c2.ID && it.OwnerRole == "hrops" && !strings.Contains(it.Reason, notify) {
			item = true
		}
	}
	if !item {
		t.Fatal("no HR Ops item for the refused mail")
	}
}

// O2: every kind of send is checked: a mail (by mailbox or domain), an
// e-signature envelope's signer, and a chat post's channel. No allowlist
// in force means nothing may go out.
func TestAllowlistCoversEverySend(t *testing.T) {
	al := &Allowlist{Mailboxes: []string{"demo.team@corp.example"}, Domains: []string{"team.example"}, Channels: []string{"TBO Celebrations"}}
	for _, tc := range []struct {
		action string
		args   map[string]any
		ok     bool
	}{
		{"mail.send", map[string]any{"email": "Demo.Team@corp.example"}, true},
		{"mail.send", map[string]any{"email": "someone@team.example"}, true},
		{"mail.send", map[string]any{"email": "someone@sub.team.example"}, false},
		{"mail.send", map[string]any{"email": "someone@corp.example"}, false},
		{"mail.send", map[string]any{"email": ""}, false},
		{"mail.send", map[string]any{}, false},
		{"esign.envelope.create", map[string]any{"signer_email": "cand@team.example"}, true},
		{"esign.envelope.correct", map[string]any{"signer_email": "cand@gmail.example"}, false},
		{"chat.post", map[string]any{"channel": "TBO Celebrations"}, true},
		{"chat.post", map[string]any{"channel": "General"}, false},
		{"itsm.ticket.create", map[string]any{"email": "x@y.example"}, true}, // not a message
	} {
		why, _ := recipientRefusal(al, tc.action, tc.args)
		if (why == "") != tc.ok {
			t.Errorf("%s %v: refusal %q, want allowed=%v", tc.action, tc.args, why, tc.ok)
		}
	}
	if why, _ := recipientRefusal(nil, "mail.send", map[string]any{"email": "demo.team@corp.example"}); why == "" {
		t.Error("with no allowlist in force a mail went out")
	}
}

// bypassForms are recipient strings whose last '@' names an allowlisted
// domain while the mail could go elsewhere, or that are not one plain
// address at all.
var bypassForms = []string{
	"x@evil.com, y@tbo.example",
	"x@evil.com;y@tbo.example",
	"evil@x.com <a@tbo.example>",
	"Name <a@tbo.example>",
	"<a@tbo.example>",
	"\"a b\"@tbo.example",
	"a b@tbo.example",
	"a@tbo.example\r\nBcc: z@evil.com",
	"a@tbo.example\x00",
	"a\t@tbo.example",
	"a@b@tbo.example",
	"@tbo.example",
	"a@",
	"tbo.example",
	"a@tbo.example (comment)",
}

// O2: only one plain address passes; every bypass form is refused, even
// when its last domain is on the allowlist.
func TestAllowlistRefusesBypassForms(t *testing.T) {
	al := &Allowlist{Mailboxes: []string{"a@tbo.example"}, Domains: []string{"tbo.example"}}
	for _, s := range bypassForms {
		if _, err := strictEmail(s); err == nil {
			t.Errorf("strictEmail(%q) accepted", s)
		}
		if why, _ := recipientRefusal(al, "mail.send", map[string]any{"email": s}); why == "" {
			t.Errorf("mail to %q went out", s)
		}
		if why, _ := recipientRefusal(al, "esign.envelope.create", map[string]any{"signer_email": s}); why == "" {
			t.Errorf("envelope to %q went out", s)
		}
	}
	for _, s := range []string{"a@tbo.example", "A.B+c@TBO.example"} {
		if _, err := strictEmail(s); err != nil {
			t.Errorf("strictEmail(%q): %v", s, err)
		}
		if why, _ := recipientRefusal(al, "mail.send", map[string]any{"email": s}); why != "" {
			t.Errorf("mail to %q refused: %s", s, why)
		}
	}
	if _, err := parseAllowlist(nil, []byte(`{"format": "counterfoil.allowlist/v1", "mailboxes": ["x@evil.com, a@tbo.example"]}`)); err == nil {
		t.Error("an allowlist mailbox that is not one plain address was accepted")
	}
}

// Every place an address is first accepted refuses the bypass forms: an
// offer's signer, an onboarding entry and a joiner's personal address (a
// corrected signer address goes through the same check).
func TestAddressesAcceptedStrictly(t *testing.T) {
	a, _ := newTestApp(t)
	if err := a.Activate("onboarding", "meera", "dev"); err != nil {
		t.Fatal(err)
	}
	for _, s := range bypassForms {
		if _, err := a.cleanDraft(OfferDraft{AssociateID: "79001", Name: "Kiran", Title: "Engineer", PersonalEmail: s}); err == nil {
			t.Errorf("offer draft accepted %q", s)
		}
		if _, err := a.StartOnboarding("dev", OfferInput{Name: "Kiran", Email: s, Title: "Engineer", MonthlyGross: 1}); err == nil {
			t.Errorf("onboarding accepted %q", s)
		}
		if err := a.OpenJoinerCase(JoinerInput{CaseID: "JOIN-X", EmployeeID: "79001", Name: "Kiran", PersonalEmail: s,
			ManagerID: "EMP-0870", Location: "Gurugram", DOJ: "2026-12-24", MonthlyGross: 1, Band: "B3",
			L1Unit: "Technology", ContractType: "Employee", Source: "test"}); err == nil {
			t.Errorf("joiner accepted personal address %q", s)
		}
	}
	// The control: a plain address passes the same entry points.
	if err := a.OpenJoinerCase(JoinerInput{CaseID: "JOIN-OK", EmployeeID: "79001", Name: "Kiran", PersonalEmail: "kiran@mail.example",
		ManagerID: "EMP-0870", Location: "Gurugram", DOJ: "2026-12-24", MonthlyGross: 1, Band: "B3",
		L1Unit: "Technology", ContractType: "Employee", Source: "test"}); err != nil {
		t.Fatalf("joiner with a plain address: %v", err)
	}
}
