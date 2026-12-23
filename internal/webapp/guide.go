package webapp

import "counterfoil/internal/core"

// Plain-language help for people who have never seen Counterfoil. Every
// page opens with a short guide box: what this page is, and what to try.
// The words here avoid the product's internal vocabulary on purpose.

// PageGuide is the help box shown at the top of one page.
type PageGuide struct {
	What string // one sentence: what this page is for
	Try  string // one sentence: the first thing to do here
}

var pageGuides = map[string]PageGuide{
	"chat": {
		What: "This is where an employee talks to HR in plain words. Counterfoil records the request, explains the rules that apply, and passes it to the right person. Nothing becomes final until a named person approves it.",
		Try:  `Type "I want to resign, my last day is 30 January" or ask "What is my notice period?"`,
	},
	"myexit": {
		What: "Your exit from TBO, step by step: handover, laptop return, access removal, final pay. A tick means the team that owns that system has confirmed it is done.",
		Try:  "Read down the list to see what is finished, what is waiting, and who it is waiting on.",
	},
	"work": {
		What: "Everything waiting for you by name: approvals to decide and tasks to complete. Each one shows the facts you need to decide.",
		Try:  "Open the first item. Approving asks for your PIN, because your decision is binding.",
	},
	"cases": {
		What: "Every joining and exit in progress. A case is one person's journey, with every step and who did it.",
		Try:  "Open a case to see its steps, their status, and the receipt each step left.",
	},
	"case": {
		What: "One person's journey, every step in order. Diamonds are decisions a named person makes; a tick means the other team's own system confirmed the step.",
		Try:  "Scroll to the receipts and open one: it shows exactly what happened and who did it.",
	},
	"people": {
		What: "The employee directory (all people here are made up for the demo).",
		Try:  "Open a person to see their cases and key dates.",
	},
	"clocks": {
		What: "Deadlines set by law or policy, for example how many days final pay may take. Clocks keep running even when automation is paused, so nobody can quietly stretch a deadline.",
		Try:  "Check which deadlines are close and which case each one belongs to.",
	},
	"readiness": {
		What: "Is each new joiner ready for day one? Laptop, email account, seat and access card are each confirmed by the team that owns them.",
		Try:  "Look for anything not yet confirmed before a joiner's start date.",
	},
	"clearance": {
		What: "Exit clearance: before final pay, every team (IT, admin, finance) must clear the person leaving. This shows who has cleared and who has not.",
		Try:  "Find a leaver and see which teams still owe a clearance.",
	},
	"milestones": {
		What: "Birthdays and work anniversaries. Counterfoil sends the greeting on the day, and anyone can opt out.",
		Try:  "Run today's milestones to see who gets a greeting.",
	},
	"rules": {
		What: "Company rules such as notice periods, approvers and amounts. HR changes them here, not in code. A change is proposed by one person, confirmed by a second, and can be rolled back.",
		Try:  "Read the current rules, then propose a small change to see the two-person check.",
	},
	"indoubt": {
		What: "Steps that could not be confirmed. If Counterfoil asked another system to do something and cannot prove it happened, it never guesses: the step comes here for a person to check.",
		Try:  "Open an item, read what the other system holds, and choose how to resolve it.",
	},
	"dashboard": {
		What: "The big picture: open cases, how fast steps finish, what is stuck, and what the AI has cost.",
		Try:  "Scan for anything red, then open it.",
	},
	"admin": {
		What: "Safety controls and drills: pause all automation with one switch, and run drills that prove the safety checks really work.",
		Try:  "Run a drill and watch the system catch it.",
	},
	"adapters": {
		What: "The outside systems Counterfoil works with (IT tickets, email, e-signature, payroll), whether each is real or a demo stand-in, and whether it is healthy.",
		Try:  "Check each system's status.",
	},
	"mandates": {
		What: "Written permissions for automation. A mandate says what Counterfoil may do in another team's system, and its limits. With no mandate, nothing runs.",
		Try:  "Open a mandate to see exactly what it allows.",
	},
	"audit": {
		What: "The audit room. Every action left a numbered, signed receipt (a \"counterfoil\", like the stub you keep from a cheque book). An auditor can export them and check offline that none was changed.",
		Try:  "Run Verify to check the whole chain of receipts.",
	},
	"doctrine": {
		What: "The plain rules behind every decision: people decide, fixed rules compute dates and money, and the AI only helps write.",
		Try:  "Read it once. It explains why the product behaves as it does.",
	},
}

// guideFor returns the help box for a page, or nil when the page has none.
// The template's own entry wins over the nav section it sits under.
func guideFor(name, active string) *PageGuide {
	if g, ok := pageGuides[name]; ok {
		return &g
	}
	if g, ok := pageGuides[active]; ok {
		return &g
	}
	return nil
}

// roleBlurb says, in one line, what someone signed in with this role does.
func roleBlurb(role string) string {
	switch role {
	case "leaver":
		return "An employee who is leaving: resign through chat and follow your exit."
	case "manager":
		return "A team manager: approve a resignation and see your team."
	case "payroll":
		return "Payroll: check final pay and exit clearance."
	case "hrops":
		return "HR operations: run joiners, exits and milestones day to day."
	case "hradmin":
		return "HR admin: change company rules and safety controls."
	case "auditor":
		return "Internal audit: check that no record was ever changed."
	case "it":
		return "IT desk: hand out and collect laptops, open and close accounts."
	case "admin":
		return "Admin desk: assign seats and access cards."
	}
	return ""
}

// tourIDs is the four-person demo path, in the order a visitor walks it.
var tourIDs = []string{"riya", "arjun", "dev", "aud"}

// Tour splits the sign-in personas into the guided path and the rest.
type Tour struct {
	Path []core.User
	More []core.User
}

func tourOf(users []core.User) Tour {
	byID := map[string]core.User{}
	for _, u := range users {
		byID[u.ID] = u
	}
	var t Tour
	inPath := map[string]bool{}
	for _, id := range tourIDs {
		if u, ok := byID[id]; ok {
			t.Path = append(t.Path, u)
			inPath[id] = true
		}
	}
	for _, u := range users {
		if !inPath[u.ID] {
			t.More = append(t.More, u)
		}
	}
	return t
}
