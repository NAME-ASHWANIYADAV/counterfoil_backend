// Package hris is the Darwinbox stand-in: a reader for TBO's HR workbook,
// strict associate parsing with a data-quality report, and a store, HTTP
// API and client shaped after Darwinbox's public employee API documentation.
// It is ours and labelled as a stand-in; the workbook is never committed.
package hris

import (
	"archive/zip"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
)

// ReadSheet reads one worksheet of the xlsx file at path. The first row is
// the header (trimmed); each later non-empty row becomes a map keyed by
// header, with "" for a missing cell.
func ReadSheet(p, sheet string) (header []string, rows []map[string]string, err error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	return ReadSheetFrom(f, st.Size(), sheet)
}

// ReadSheetFrom is ReadSheet over an in-memory or already-open workbook.
func ReadSheetFrom(r io.ReaderAt, size int64, sheet string) (header []string, rows []map[string]string, err error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, nil, fmt.Errorf("xlsx: %w", err)
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}

	var wb struct {
		Sheets []struct {
			Name string `xml:"name,attr"`
			RID  string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
		} `xml:"sheets>sheet"`
	}
	if err := readXML(files, "xl/workbook.xml", &wb); err != nil {
		return nil, nil, err
	}
	var rels struct {
		Rels []struct {
			ID     string `xml:"Id,attr"`
			Type   string `xml:"Type,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	if err := readXML(files, "xl/_rels/workbook.xml.rels", &rels); err != nil {
		return nil, nil, err
	}
	target := func(t string) string {
		if strings.HasPrefix(t, "/") {
			return strings.TrimPrefix(t, "/")
		}
		return path.Clean("xl/" + t)
	}

	rid := ""
	var names []string
	for _, s := range wb.Sheets {
		names = append(names, strconv.Quote(s.Name))
		if s.Name == sheet {
			rid = s.RID
		}
	}
	if rid == "" {
		return nil, nil, fmt.Errorf("xlsx: sheet %q not found; available sheets: %s", sheet, strings.Join(names, ", "))
	}
	sheetPath, sharedPath := "", ""
	for _, rel := range rels.Rels {
		if rel.ID == rid {
			sheetPath = target(rel.Target)
		}
		if strings.HasSuffix(rel.Type, "/sharedStrings") {
			sharedPath = target(rel.Target)
		}
	}
	if sheetPath == "" {
		return nil, nil, fmt.Errorf("xlsx: sheet %q has no relationship %q", sheet, rid)
	}

	var shared []string
	if sharedPath != "" {
		var sst struct {
			SI []richText `xml:"si"`
		}
		if err := readXML(files, sharedPath, &sst); err != nil {
			return nil, nil, err
		}
		for _, si := range sst.SI {
			shared = append(shared, si.text())
		}
	}

	var ws struct {
		Rows []struct {
			Cells []struct {
				Ref    string    `xml:"r,attr"`
				Type   string    `xml:"t,attr"`
				Value  string    `xml:"v"`
				Inline *richText `xml:"is"`
			} `xml:"c"`
		} `xml:"sheetData>row"`
	}
	if err := readXML(files, sheetPath, &ws); err != nil {
		return nil, nil, err
	}

	for ri, row := range ws.Rows {
		var vals []string
		next := 0
		for _, c := range row.Cells {
			col := next
			if c.Ref != "" {
				if col, err = colIndex(c.Ref); err != nil {
					return nil, nil, fmt.Errorf("xlsx: sheet %q: %w", sheet, err)
				}
			}
			next = col + 1
			var v string
			switch c.Type {
			case "s":
				i, err := strconv.Atoi(strings.TrimSpace(c.Value))
				if err != nil || i < 0 || i >= len(shared) {
					return nil, nil, fmt.Errorf("xlsx: sheet %q cell %s: bad shared string index %q", sheet, c.Ref, c.Value)
				}
				v = shared[i]
			case "inlineStr":
				if c.Inline != nil {
					v = c.Inline.text()
				}
			default: // str, n, b, e, d and untyped: the raw text as written
				v = c.Value
			}
			for len(vals) <= col {
				vals = append(vals, "")
			}
			vals[col] = v
		}
		if ri == 0 {
			for _, h := range vals {
				header = append(header, strings.TrimSpace(h))
			}
			continue
		}
		empty := true
		for _, v := range vals {
			if strings.TrimSpace(v) != "" {
				empty = false
				break
			}
		}
		if empty {
			continue
		}
		m := make(map[string]string, len(header))
		for i, h := range header {
			if h == "" {
				continue
			}
			if i < len(vals) {
				m[h] = vals[i]
			} else {
				m[h] = ""
			}
		}
		rows = append(rows, m)
	}
	return header, rows, nil
}

// richText is a shared-string item or inline string: plain <t>, or runs of
// <r><t>. Phonetic runs (<rPh>) are ignored.
type richText struct {
	T    string `xml:"t"`
	Runs []struct {
		T string `xml:"t"`
	} `xml:"r"`
}

func (r richText) text() string {
	s := r.T
	for _, run := range r.Runs {
		s += run.T
	}
	return s
}

func readXML(files map[string]*zip.File, name string, v any) error {
	f, ok := files[name]
	if !ok {
		return fmt.Errorf("xlsx: missing part %s", name)
	}
	rc, err := f.Open()
	if err != nil {
		return fmt.Errorf("xlsx: %s: %w", name, err)
	}
	defer rc.Close()
	if err := xml.NewDecoder(rc).Decode(v); err != nil {
		return fmt.Errorf("xlsx: %s: %w", name, err)
	}
	return nil
}

// colIndex turns a cell reference such as "AB12" into a zero-based column.
func colIndex(ref string) (int, error) {
	n := 0
	i := 0
	for ; i < len(ref) && ref[i] >= 'A' && ref[i] <= 'Z'; i++ {
		n = n*26 + int(ref[i]-'A'+1)
	}
	if i == 0 {
		return 0, fmt.Errorf("bad cell reference %q", ref)
	}
	return n - 1, nil
}
