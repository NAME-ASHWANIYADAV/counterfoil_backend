package core

import "testing"

func TestSheetTextNeutralisesFormulaStarts(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`=HYPERLINK("http://x.example","y")`, `'=HYPERLINK("http://x.example","y")`},
		{"+1", "'+1"}, {"-2", "'-2"}, {"@SUM(A1)", "'@SUM(A1)"}, {"\tx", "'\tx"}, {"\rx", "'\rx"},
		{"Asha Verma", "Asha Verma"}, {"2027-01-04", "2027-01-04"}, {"", ""}, {"a=b", "a=b"},
	} {
		got := SheetText(c.in)
		if got != c.want {
			t.Errorf("SheetText(%q) = %q, want %q", c.in, got, c.want)
		}
		if back := SheetUntext(got); back != c.in {
			t.Errorf("SheetUntext(%q) = %q, want %q", got, back, c.in)
		}
	}
	// An apostrophe a person typed before ordinary text is kept.
	if SheetUntext("'tis") != "'tis" {
		t.Error("an ordinary leading apostrophe was dropped")
	}
}
