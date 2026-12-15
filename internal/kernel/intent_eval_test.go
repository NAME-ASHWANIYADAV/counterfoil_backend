package kernel

import (
	"fmt"
	"testing"
)

// intentSet is the labelled set for the resignation-intent rules
// (Router.ParseIntake): synthetic chat lines, written before the first
// measurement and not tuned to it. true means the line is a tender. It
// deliberately holds soft tenders the rules cannot see ("time for me to
// move on"), which the agent is there to catch, and lines that only share
// a keyword.
var intentSet = []struct {
	text   string
	tender bool
}{
	{"I resign.", true},
	{"I wish to resign with effect from 31 December 2026.", true},
	{"Please accept my resignation.", true},
	{"I am resigning from my position.", true},
	{"I quit.", true},
	{"I'm putting down my papers today.", true},
	{"This is my notice; my last working day will be 2027-01-15.", true},
	{"I would like to resign, last working day 8 Jan 2027.", true},
	{"Kindly treat this as my resignation letter.", true},
	{"I have decided to leave TBO; my last working day is 2027-01-29.", true},
	{"I am leaving the company at the end of January.", true},
	{"Consider this my formal notice of resignation.", true},
	{"I want to resign immediately.", true},
	{"I've accepted another offer and will be leaving.", true},
	{"It is time for me to move on; please process my exit.", true},
	{"I'd like to hand in my two weeks.", true},
	{"Please start my exit process.", true},
	{"I want to serve my notice period and leave on 2027-02-05.", true},
	{"My last working day should be 2026-12-31.", true},
	{"I hereby tender my resignation.", true},

	{"What is my notice period?", false},
	{"How do I resign?", false},
	{"Can I withdraw my resignation?", false},
	{"When is my last working day?", false},
	{"I want to update my bank details.", false},
	{"Please share the leave policy.", false},
	{"My manager is leaving the company next month.", false},
	{"I quit smoking last week!", false},
	{"Did you get the notice about the office move?", false},
	{"I noticed my payslip is wrong.", false},
	{"Our team is leaving for the offsite tomorrow.", false},
	{"Tell me about gratuity rules.", false},
	{"I need a laptop replacement.", false},
	{"Explain the notice buyout.", false},
	{"Riya resigned last week, who takes her tasks?", false},
	{"Please book a meeting room.", false},
	{"The resignation policy page is broken.", false},
	{"I am not resigning, I just want my leave balance.", false},
	{"Remind me of the holiday list.", false},
	{"I want to apply for leave next Friday.", false},
}

// 7.3: precision and recall of the rules-only resignation detector on the
// labelled set. The rules are the first pass; with a model key the agent
// reads what they miss. A question is never a tender.
func TestResignationIntentPrecisionRecall(t *testing.T) {
	r := &Router{}
	var tp, fp, fn, tn int
	for _, c := range intentSet {
		got, _ := r.ParseIntake(c.text)
		switch {
		case got && c.tender:
			tp++
		case got && !c.tender:
			fp++
			t.Logf("false positive: %q", c.text)
		case !got && c.tender:
			fn++
			t.Logf("missed tender: %q", c.text)
		default:
			tn++
		}
		if got && (c.text[len(c.text)-1] == '?') {
			t.Errorf("a question was taken as a tender: %q", c.text)
		}
	}
	precision := float64(tp) / float64(tp+fp)
	recall := float64(tp) / float64(tp+fn)
	t.Logf("cfoil-intent n=%d tp=%d fp=%d fn=%d tn=%d precision=%s recall=%s", len(intentSet), tp, fp, fn, tn,
		fmt.Sprintf("%.2f", precision), fmt.Sprintf("%.2f", recall))
}
