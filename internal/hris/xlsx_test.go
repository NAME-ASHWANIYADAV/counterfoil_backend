package hris

import (
	"archive/zip"
	"bytes"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testSheet is one worksheet of a synthetic workbook: its name and the raw
// <sheetData> XML.
type testSheet struct {
	Name string
	Data string
}

// buildWorkbook writes a minimal xlsx (zip of SpreadsheetML parts) in memory.
func buildWorkbook(t *testing.T, shared []string, sheets ...testSheet) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	put := func(name, body string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	var wb, rels strings.Builder
	wb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets>`)
	rels.WriteString(`<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	for i, s := range sheets {
		// Relationship ids deliberately do not follow sheet order.
		id := fmt.Sprintf("rId%d", 10+len(sheets)-i)
		fmt.Fprintf(&wb, `<sheet name="%s" sheetId="%d" r:id="%s"/>`, html.EscapeString(s.Name), i+1, id)
		fmt.Fprintf(&rels, `<Relationship Id="%s" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, id, i+1)
		put(fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1),
			`<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`+s.Data+`</sheetData></worksheet>`)
	}
	wb.WriteString(`</sheets></workbook>`)
	rels.WriteString(`<Relationship Id="rId99" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/sharedStrings" Target="sharedStrings.xml"/></Relationships>`)
	put("xl/workbook.xml", wb.String())
	put("xl/_rels/workbook.xml.rels", rels.String())
	var ss strings.Builder
	ss.WriteString(`<?xml version="1.0" encoding="UTF-8"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)
	for _, s := range shared {
		fmt.Fprintf(&ss, `<si><t>%s</t></si>`, html.EscapeString(s))
	}
	ss.WriteString(`</sst>`)
	put("xl/sharedStrings.xml", ss.String())
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// inlineRows renders rows as inline-string cells; a "" value is left out,
// which makes the row sparse the way Excel writes it.
func inlineRows(rows [][]string) string {
	var b strings.Builder
	for r, row := range rows {
		fmt.Fprintf(&b, `<row r="%d">`, r+1)
		for c, v := range row {
			if v == "" {
				continue
			}
			fmt.Fprintf(&b, `<c r="%s%d" t="inlineStr"><is><t>%s</t></is></c>`, colName(c), r+1, html.EscapeString(v))
		}
		b.WriteString(`</row>`)
	}
	return b.String()
}

func colName(i int) string {
	s := ""
	for i++; i > 0; i = (i - 1) / 26 {
		s = string(rune('A'+(i-1)%26)) + s
	}
	return s
}

func readBytes(t *testing.T, b []byte, sheet string) ([]string, []map[string]string, error) {
	t.Helper()
	return ReadSheetFrom(bytes.NewReader(b), int64(len(b)), sheet)
}

const mixedSheet = `<row r="1">` +
	`<c r="A1" t="s"><v>0</v></c>` +
	`<c r="B1" t="inlineStr"><is><t> Amount </t></is></c>` +
	`<c r="C1" t="s"><v>1</v></c>` +
	`</row>` +
	`<row r="2">` +
	`<c r="A2" t="s"><v>2</v></c>` +
	`<c r="B2"><v>49990</v></c>` +
	`<c r="C2" t="inlineStr"><is><r><t>Rich </t></r><r><t>text</t></r></is></c>` +
	`</row>` +
	`<row r="3">` +
	`<c r="A3" t="str"><v>formula text</v></c>` +
	`<c r="B3" t="n"><v>7</v></c>` +
	`</row>`

func TestReadSheetSharedAndInlineStrings(t *testing.T) {
	b := buildWorkbook(t, []string{"Name", "C header", "Asha Example"},
		testSheet{"Other", inlineRows([][]string{{"x"}})},
		testSheet{"Data", mixedSheet})
	header, rows, err := readBytes(t, b, "Data")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(header, "|") != "Name|Amount|C header" {
		t.Fatalf("header = %q", header)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if rows[0]["Name"] != "Asha Example" || rows[0]["C header"] != "Rich text" || rows[1]["Name"] != "formula text" {
		t.Fatalf("rows = %v", rows)
	}
}

func TestReadSheetNumberIsRawText(t *testing.T) {
	b := buildWorkbook(t, []string{"Name", "C header", "Asha Example"}, testSheet{"Data", mixedSheet})
	_, rows, err := readBytes(t, b, "Data")
	if err != nil {
		t.Fatal(err)
	}
	if rows[0]["Amount"] != "49990" {
		t.Fatalf("Amount = %q, want 49990", rows[0]["Amount"])
	}
}

func TestReadSheetSparseRow(t *testing.T) {
	b := buildWorkbook(t, []string{"Name", "C header", "Asha Example"}, testSheet{"Data", mixedSheet})
	_, rows, err := readBytes(t, b, "Data")
	if err != nil {
		t.Fatal(err)
	}
	v, ok := rows[1]["C header"]
	if !ok || v != "" {
		t.Fatalf(`row["C header"] = %q, present=%v; want "" present`, v, ok)
	}
}

func TestReadSheetUnknownSheetListsAvailable(t *testing.T) {
	b := buildWorkbook(t, nil, testSheet{"Read Me", ""}, testSheet{"Master Data", ""})
	_, _, err := readBytes(t, b, "Nope")
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"Nope", "Read Me", "Master Data"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}

func TestReadSheetFromPath(t *testing.T) {
	b := buildWorkbook(t, nil, testSheet{"S", inlineRows([][]string{{"H1", "H2"}, {"a", "b"}})})
	p := filepath.Join(t.TempDir(), "w.xlsx")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	_, rows, err := ReadSheet(p, "S")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0]["H2"] != "b" {
		t.Fatalf("rows = %v", rows)
	}
}
