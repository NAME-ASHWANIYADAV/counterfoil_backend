package core

import "strings"

// formulaStarts are the first characters that make a spreadsheet read a
// cell as a formula (or, for tab and carriage return, that CSV importers
// treat the same way).
const formulaStarts = "=+-@\t\r"

// SheetText returns s as it is to be written to a spreadsheet cell: a
// value that would start a formula (= + - @ tab CR) gets Excel's
// apostrophe text marker, so names, notes and locations that come from
// HRIS or a candidate are stored as text and never run. Other values are
// unchanged.
func SheetText(s string) string {
	if s != "" && strings.ContainsRune(formulaStarts, rune(s[0])) {
		return "'" + s
	}
	return s
}

// SheetUntext undoes SheetText: a leading apostrophe followed by a formula
// start is the text marker and is dropped. Any other apostrophe is part of
// the value and is kept.
func SheetUntext(s string) string {
	if len(s) >= 2 && s[0] == '\'' && strings.ContainsRune(formulaStarts, rune(s[1])) {
		return s[1:]
	}
	return s
}
