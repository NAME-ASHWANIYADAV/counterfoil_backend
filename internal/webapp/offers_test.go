package webapp

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/kernel"
)

// newOfferServer is a server whose esign family goes to a fake, with the
// offers package active and one offer drafted by HR Ops.
func newOfferServer(t *testing.T) (*Server, *kernel.App, string) {
	t.Helper()
	f := adaptertest.New("esignfake", "esign.envelope.create")
	spec := f.Spec.Actions["esign.envelope.create"]
	spec.WriteFields = []string{"employee_id", "offer_ref", "signer_name", "signer_email", "document_hash", "template_version", "subject"}
	f.Spec.Actions["esign.envelope.create"] = spec
	reg := adapters.NewRegistry(adapters.Bindings{Format: adapters.BindingsFormat, Families: map[string]string{"esign": f.Name()}})
	if err := reg.Register(f); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join("..", "..")
	app, err := kernel.New(kernel.Config{
		DataDir: t.TempDir(), SignerURL: "http://127.0.0.1:1",
		ExtDir:     filepath.Join(root, "extensions"),
		PolicyPath: filepath.Join(root, "policy", "reserved.json"),
		RulesPath:  filepath.Join(root, "rules", "rulepack.json"), UsersPath: filepath.Join(root, "rules", "users.json"),
		EmployeesPath: filepath.Join(root, "rules", "employees.json"), DispatchTimeout: 2 * time.Second, Registry: reg,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	if err := app.Activate("offers", "meera", "dev"); err != nil {
		t.Fatal(err)
	}
	id, err := app.StartOffer("dev", kernel.OfferDraft{
		AssociateID: "59729", Name: "Asha Verma", PersonalEmail: "asha.verma@mail.example",
		Title: "Software Engineer", Location: "Gurugram", ManagerID: "EMP-0870",
		JoiningDate: "2027-01-11", MonthlyGross: 125000,
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(app)
	if err != nil {
		t.Fatal(err)
	}
	return s, app, id
}

// Offer pages are deny by default: HR Ops drafts and edits; HR Ops and HR
// Admin read the document; no other role opens any of them.
func TestOfferPagesRoles(t *testing.T) {
	s, _, id := newOfferServer(t)
	for _, user := range []string{"meera", "arjun", "kavita", "aud", "sunita", "riya"} {
		c := signIn(t, s, user)
		for _, p := range []string{"/offers/new", "/offers/" + id + "/edit"} {
			if rec := get(s, c, p); rec.Code != http.StatusForbidden {
				t.Fatalf("%s GET %s = %d, want 403", user, p, rec.Code)
			}
		}
	}
	for _, user := range []string{"arjun", "kavita", "aud", "sunita", "riya"} {
		if rec := get(s, signIn(t, s, user), "/offers/"+id+"/document"); rec.Code != http.StatusForbidden {
			t.Fatalf("%s read the offer document: %d", user, rec.Code)
		}
	}
	for _, user := range []string{"dev", "meera"} {
		rec := get(s, signIn(t, s, user), "/offers/"+id+"/document")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Asha Verma") {
			t.Fatalf("%s GET document = %d", user, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox") {
			t.Fatal("the offer document is served without a sandbox")
		}
	}
	if rec := get(s, signIn(t, s, "dev"), "/offers/new"); rec.Code != http.StatusOK {
		t.Fatalf("hrops GET /offers/new = %d", rec.Code)
	}
}

// /hooks/docusign takes no session (DocuSign has none): it is
// authenticated by the Connect HMAC alone, and an unsigned call is 401,
// never a page and never a redirect to the login.
func TestDocuSignHookNeedsHMACNotSession(t *testing.T) {
	s, _, _ := newOfferServer(t)
	for _, c := range []*http.Cookie{nil, signIn(t, s, "dev")} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/docusign", strings.NewReader(`{"data":{"envelopeId":"x"}}`))
		if c != nil {
			req.AddCookie(c)
		}
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unsigned webhook = %d, want 401", rec.Code)
		}
	}
	if rec := get(s, nil, "/hooks/docusign"); rec.Code == http.StatusOK {
		t.Fatal("GET /hooks/docusign answered")
	}
}
