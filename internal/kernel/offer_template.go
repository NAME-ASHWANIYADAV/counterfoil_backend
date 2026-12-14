package kernel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"counterfoil/internal/core"
)

// Offer letters are rendered from versioned HTML templates listed in
// rules/offers.json. A version is fixed once listed: its file's SHA-256 is
// pinned beside it, so a template edited under an old version is refused
// at load and an approved document hash always stands for one text. A new
// wording is a new version.

// OfferTemplates is rules/offers.json, loaded and checked.
type OfferTemplates struct {
	Format    string          `json:"format"`
	Note      string          `json:"note,omitempty"`
	Current   string          `json:"current"`
	Templates []OfferTemplate `json:"templates"`

	parsed map[string]*template.Template
	sums   map[string]string
}

// OfferTemplate is one listed version.
type OfferTemplate struct {
	Version string `json:"version"`
	File    string `json:"file"`   // relative to the config file
	SHA256  string `json:"sha256"` // of the file with LF line endings
	Note    string `json:"note,omitempty"`
}

// OfferTerms are the typed terms an offer is rendered from. HR Ops enters
// them; a model never fills them.
type OfferTerms struct {
	OfferRef      string
	CandidateName string
	Title         string
	Location      string
	ManagerName   string
	JoiningDate   string // YYYY-MM-DD
	MonthlyGross  float64
	IssuedOn      string // YYYY-MM-DD (the demo clock)
}

// offerView is what a template sees: the terms, with dates and money
// already formatted, so templates hold no logic.
type offerView struct {
	OfferTerms
	JoiningDateDisplay string
	IssuedOnDisplay    string
	MonthlyGrossINR    string
	AnnualGrossINR     string
	TemplateVersion    string
}

// LoadOfferTemplates reads the config and every template it lists. A file
// whose hash differs from its pinned one, or a current version that is not
// listed, is an error.
func LoadOfferTemplates(path string) (*OfferTemplates, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var ot OfferTemplates
	if err := json.Unmarshal(b, &ot); err != nil {
		return nil, fmt.Errorf("offers %s: %w", path, err)
	}
	if ot.Format != "counterfoil.offers/v1" {
		return nil, fmt.Errorf("offers %s: format must be counterfoil.offers/v1", path)
	}
	ot.parsed, ot.sums = map[string]*template.Template{}, map[string]string{}
	for _, tv := range ot.Templates {
		if tv.Version == "" || ot.parsed[tv.Version] != nil {
			return nil, fmt.Errorf("offers %s: template versions must be unique and non-empty (%q)", path, tv.Version)
		}
		raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), filepath.FromSlash(tv.File)))
		if err != nil {
			return nil, fmt.Errorf("offers %s: template %s: %w", path, tv.Version, err)
		}
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		if sum := core.Hash([]byte(text)); sum != tv.SHA256 {
			return nil, fmt.Errorf("offers %s: template %s has changed since it was versioned (sha256 %s, pinned %s): list the new text as a new version",
				path, tv.Version, core.Short(sum), core.Short(tv.SHA256))
		}
		t, err := template.New(tv.Version).Option("missingkey=error").Parse(text)
		if err != nil {
			return nil, fmt.Errorf("offers %s: template %s: %w", path, tv.Version, err)
		}
		ot.parsed[tv.Version], ot.sums[tv.Version] = t, tv.SHA256
	}
	if ot.parsed[ot.Current] == nil {
		return nil, fmt.Errorf("offers %s: current version %q is not listed", path, ot.Current)
	}
	return &ot, nil
}

// TemplateHash returns the pinned hash of a version.
func (ot *OfferTemplates) TemplateHash(version string) string { return ot.sums[version] }

// Render fills a version with the terms and returns the document and its
// SHA-256. The same terms and version always give the same bytes.
func (ot *OfferTemplates) Render(version string, t OfferTerms) ([]byte, string, error) {
	tpl := ot.parsed[version]
	if tpl == nil {
		return nil, "", fmt.Errorf("unknown offer template version %q (rules/offers.json)", version)
	}
	v := offerView{
		OfferTerms: t, JoiningDateDisplay: FDisplay(t.JoiningDate), IssuedOnDisplay: FDisplay(t.IssuedOn),
		MonthlyGrossINR: inrGroup(t.MonthlyGross), AnnualGrossINR: inrGroup(t.MonthlyGross * 12),
		TemplateVersion: version,
	}
	var buf bytes.Buffer
	if err := tpl.Execute(&buf, v); err != nil {
		return nil, "", fmt.Errorf("render %s: %w", version, err)
	}
	doc := buf.Bytes()
	return doc, core.Hash(doc), nil
}

// inrGroup formats a rupee amount with Indian digit grouping and no paise:
// 1250000 -> "₹12,50,000".
func inrGroup(f float64) string {
	s := fmt.Sprintf("%.0f", f)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	if len(s) > 3 {
		head, tail := s[:len(s)-3], s[len(s)-3:]
		var parts []string
		for len(head) > 2 {
			parts = append([]string{head[len(head)-2:]}, parts...)
			head = head[:len(head)-2]
		}
		if head != "" {
			parts = append([]string{head}, parts...)
		}
		s = strings.Join(parts, ",") + "," + tail
	}
	if neg {
		s = "-" + s
	}
	return "₹" + s
}

// DocStore keeps rendered documents by their SHA-256, beside the receipts
// but out of them: a receipt carries the hash, the store the bytes.
type DocStore struct {
	Dir string
	Ext string // file extension; "" means .html
}

func (d DocStore) path(hash string) string {
	ext := d.Ext
	if ext == "" {
		ext = ".html"
	}
	return filepath.Join(d.Dir, hash+ext)
}

var hexHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Put stores a document and returns its hash. Storing the same bytes
// twice is a no-op.
func (d DocStore) Put(doc []byte) (string, error) {
	h := core.Hash(doc)
	if err := os.MkdirAll(d.Dir, 0o755); err != nil {
		return "", err
	}
	p := d.path(h)
	if _, err := os.Stat(p); err == nil {
		return h, nil
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, doc, 0o644); err != nil {
		return "", err
	}
	return h, os.Rename(tmp, p)
}

// Get returns the document with this hash, and refuses bytes that no
// longer hash to it.
func (d DocStore) Get(hash string) ([]byte, error) {
	if !hexHash.MatchString(hash) {
		return nil, fmt.Errorf("not a document hash: %q", hash)
	}
	b, err := os.ReadFile(d.path(hash))
	if err != nil {
		return nil, err
	}
	if got := core.Hash(b); got != hash {
		return nil, fmt.Errorf("stored document %s no longer matches its hash (now %s)", core.Short(hash), core.Short(got))
	}
	return b, nil
}
