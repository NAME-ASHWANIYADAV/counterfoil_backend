package kernel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"counterfoil/internal/core"
)

// synthetic offer terms; the values are made up.
func testTerms() OfferTerms {
	return OfferTerms{
		OfferRef: "OFFER-59729-1", CandidateName: "Asha Verma", Title: "Software Engineer",
		Location: "Gurugram", ManagerName: "Arjun Mehta", JoiningDate: "2027-01-11",
		MonthlyGross: 125000, IssuedOn: "2026-12-15",
	}
}

func TestOfferTemplatesFromConfig(t *testing.T) {
	ot, err := LoadOfferTemplates(filepath.Join("..", "..", "rules", "offers.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ot.Current == "" {
		t.Fatal("no current template version")
	}
	doc, hash, err := ot.Render(ot.Current, testTerms())
	if err != nil {
		t.Fatal(err)
	}
	if hash != core.Hash(doc) {
		t.Fatalf("hash %s is not the SHA-256 of the rendered bytes", hash)
	}
	for _, want := range []string{"Asha Verma", "Software Engineer", "OFFER-59729-1", "Mon 11 Jan 2027", "1,25,000"} {
		if !strings.Contains(string(doc), want) {
			t.Fatalf("rendered offer lacks %q", want)
		}
	}
	// Same terms, same version: the same bytes, so the same hash.
	_, again, _ := ot.Render(ot.Current, testTerms())
	if again != hash {
		t.Fatal("rendering is not deterministic")
	}
	// Any change to the terms changes the hash the approver signs.
	changed := testTerms()
	changed.MonthlyGross++
	if _, h2, _ := ot.Render(ot.Current, changed); h2 == hash {
		t.Fatal("a changed amount gave the same hash")
	}
	if _, _, err := ot.Render("offer-v999", testTerms()); err == nil {
		t.Fatal("an unknown version rendered")
	}
}

func TestOfferTemplateEscapesInput(t *testing.T) {
	ot, err := LoadOfferTemplates(filepath.Join("..", "..", "rules", "offers.json"))
	if err != nil {
		t.Fatal(err)
	}
	tm := testTerms()
	tm.CandidateName = `<script>alert(1)</script>`
	doc, _, err := ot.Render(ot.Current, tm)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(doc), "<script>") {
		t.Fatal("candidate name was not escaped")
	}
}

// A version is fixed once listed: a template file edited under the same
// version is refused at load, so an approved hash always means one text.
func TestOfferTemplateVersionPinned(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "offer_templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "<p>{{.CandidateName}} {{.OfferRef}}</p>\n"
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("offer_templates/v1.html", body)
	cfg := `{"format":"counterfoil.offers/v1","current":"v1","templates":[{"version":"v1","file":"offer_templates/v1.html","sha256":"` + core.Hash([]byte(body)) + `"}]}`
	write("offers.json", cfg)
	if _, err := LoadOfferTemplates(filepath.Join(dir, "offers.json")); err != nil {
		t.Fatalf("pinned template refused: %v", err)
	}
	// CRLF line endings (a Windows checkout) are the same text.
	write("offer_templates/v1.html", strings.ReplaceAll(body, "\n", "\r\n"))
	if _, err := LoadOfferTemplates(filepath.Join(dir, "offers.json")); err != nil {
		t.Fatalf("CRLF checkout refused: %v", err)
	}
	write("offer_templates/v1.html", "<p>{{.CandidateName}} edited</p>\n")
	if _, err := LoadOfferTemplates(filepath.Join(dir, "offers.json")); err == nil {
		t.Fatal("an edited template loaded under its old version")
	}
	write("offers.json", `{"format":"counterfoil.offers/v1","current":"v2","templates":[{"version":"v1","file":"offer_templates/v1.html","sha256":"x"}]}`)
	if _, err := LoadOfferTemplates(filepath.Join(dir, "offers.json")); err == nil {
		t.Fatal("a current version that is not listed loaded")
	}
}

// The document store is addressed by hash and refuses bytes that no
// longer match it.
func TestDocumentStoreByHash(t *testing.T) {
	ds := DocStore{Dir: t.TempDir()}
	doc := []byte("<p>offer</p>")
	h, err := ds.Put(doc)
	if err != nil || h != core.Hash(doc) {
		t.Fatalf("put: %s %v", h, err)
	}
	got, err := ds.Get(h)
	if err != nil || string(got) != string(doc) {
		t.Fatalf("get: %q %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(ds.Dir, h+".html"), []byte("<p>changed</p>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Get(h); err == nil {
		t.Fatal("a changed stored document was returned under its old hash")
	}
	if _, err := ds.Get("../../etc/passwd"); err == nil {
		t.Fatal("a non-hash name was read")
	}
}
