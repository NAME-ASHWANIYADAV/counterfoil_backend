package kernel

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
)

// realEnv sets every variable the real contracts name, with test values.
func realEnv(t *testing.T) {
	for _, k := range []string{"CFOIL_ZOHO_CLIENT_ID", "CFOIL_ZOHO_CLIENT_SECRET", "CFOIL_ZOHO_REFRESH_TOKEN", "CFOIL_ZOHO_ORG_ID",
		"CFOIL_ZOHO_DEPARTMENT_ID", "CFOIL_ZOHO_CONTACT_EMAIL", "CFOIL_ZOHO_CONTACT_ID", "CFOIL_ZOHO_API_USER_ID", "CFOIL_REF_HMAC_KEY",
		"CFOIL_ENTRA_TENANT_ID", "CFOIL_ENTRA_CLIENT_ID", "CFOIL_ENTRA_CLIENT_SECRET", "CFOIL_ENTRA_DOMAIN", "CFOIL_OUTLOOK_SENDER",
		"CFOIL_M365_CLIENT_ID", "CFOIL_M365_REFRESH_TOKEN"} {
		t.Setenv(k, "test-"+strings.ToLower(k))
	}
	t.Setenv("CFOIL_ENTRA_DOMAIN", "cfoil.example")
	t.Setenv("CFOIL_OUTLOOK_SENDER", "hr-bot@cfoil.example")
	t.Setenv("CFOIL_TEAMS_CHANNELS", "celebrations=team-1/19:chan-1@thread.tacv2")
	t.Setenv("CFOIL_ADMIN_SITE", "contoso.sharepoint.com:/sites/Admin")
	t.Setenv("CFOIL_ADMIN_PATH", "Shared Documents/Seat Requests.xlsx")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	kf := filepath.Join(t.TempDir(), "docusign.pem")
	writeFile(t, kf, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	t.Setenv("CFOIL_DOCUSIGN_AUTH_HOST", "account-d.docusign.com")
	t.Setenv("CFOIL_DOCUSIGN_INTEGRATION_KEY", "test-integration-key")
	t.Setenv("CFOIL_DOCUSIGN_USER_ID", "test-user-guid")
	t.Setenv("CFOIL_DOCUSIGN_RSA_KEY_FILE", kf)
}

// switchedDir is an integrations directory after the documented switch:
// the real contracts beside the stand-ins', and the example bindings.
func switchedDir(t *testing.T) string {
	src := filepath.Join("..", "..", "integrations")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "contracts"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"contracts", "contracts.real"} {
		paths, _ := filepath.Glob(filepath.Join(src, sub, "*.json"))
		for _, p := range paths {
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "contracts", filepath.Base(p)), string(b))
		}
	}
	b, err := os.ReadFile(filepath.Join(src, "bindings.real.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "bindings.json"), string(b))
	return dir
}

// The documented switch builds: each family resolves to its real adapter,
// in real mode, and nothing is sent anywhere.
func TestSwitchedBindingsBuildRealAdapters(t *testing.T) {
	realEnv(t)
	reg, _, err := buildRegistry(Config{IntegrationsDir: switchedDir(t)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Validate(); err != nil {
		t.Fatal(err)
	}
	for action, want := range map[string]string{"itsm.ticket.create": "zoho_desk", "directory.sessions.revoke": "entra", "directory.disable": "entra", "mail.send": "outlook", "chat.post": "teams", "esign.envelope.create": "docusign", "cards.issue": "admin_excel"} {
		ad, _, err := reg.Resolve(action)
		if err != nil || ad.Name() != want || ad.Contract().Mode != adapters.ModeReal {
			t.Fatalf("%s resolves to %v (%v)", action, ad, err)
		}
	}
}

// A missing variable stops the build, naming the variable and never a value.
func TestSwitchedBindingsNeedTheirEnvironment(t *testing.T) {
	realEnv(t)
	t.Setenv("CFOIL_REF_HMAC_KEY", "")
	_, _, err := buildRegistry(Config{IntegrationsDir: switchedDir(t)}, nil)
	if err == nil || !strings.Contains(err.Error(), "CFOIL_REF_HMAC_KEY") || strings.Contains(err.Error(), "test-cfoil_zoho_client_secret") {
		t.Fatalf("err = %v", err)
	}
}

// A refresh token the server rotates is kept under the data directory
// (tokens/zoho.json), never beside the code, and never the seed itself.
func TestRotatedRefreshTokenKeptUnderDataDir(t *testing.T) {
	realEnv(t)
	tokSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "expires_in": 3600, "refresh_token": "rotated-zoho-rt"})
	}))
	defer tokSrv.Close()
	desk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer desk.Close()
	t.Setenv("CFOIL_ZOHO_ACCOUNTS_URL", tokSrv.URL)
	t.Setenv("CFOIL_ZOHO_DESK_URL", desk.URL)
	data := t.TempDir()
	reg, _, err := buildRegistry(Config{IntegrationsDir: switchedDir(t), DataDir: data}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ad, _, err := reg.Resolve("itsm.ticket.create")
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = ad.Find(context.Background(), core.Intent{Key: "k", Action: "itsm.ticket.create", Args: map[string]any{"employee_id": "1"}})
	b, err := os.ReadFile(filepath.Join(data, "tokens", "zoho.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "rotated-zoho-rt") || strings.Contains(string(b), "test-cfoil_zoho_refresh_token") {
		t.Fatalf("tokens/zoho.json = %s", b)
	}
}
