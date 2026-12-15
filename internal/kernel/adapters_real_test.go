package kernel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"counterfoil/internal/adapters"
)

// realEnv sets every variable the real contracts name, with test values.
func realEnv(t *testing.T) {
	for _, k := range []string{"CFOIL_ZOHO_CLIENT_ID", "CFOIL_ZOHO_CLIENT_SECRET", "CFOIL_ZOHO_REFRESH_TOKEN", "CFOIL_ZOHO_ORG_ID",
		"CFOIL_ZOHO_DEPARTMENT_ID", "CFOIL_ZOHO_CONTACT_EMAIL", "CFOIL_ZOHO_CONTACT_ID", "CFOIL_ZOHO_API_USER_ID", "CFOIL_REF_HMAC_KEY",
		"CFOIL_ENTRA_TENANT_ID", "CFOIL_ENTRA_CLIENT_ID", "CFOIL_ENTRA_CLIENT_SECRET", "CFOIL_ENTRA_DOMAIN", "CFOIL_OUTLOOK_SENDER"} {
		t.Setenv(k, "test-"+strings.ToLower(k))
	}
	t.Setenv("CFOIL_ENTRA_DOMAIN", "cfoil.example")
	t.Setenv("CFOIL_OUTLOOK_SENDER", "hr-bot@cfoil.example")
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
	for action, want := range map[string]string{"itsm.ticket.create": "zoho_desk", "directory.sessions.revoke": "entra", "directory.disable": "entra", "mail.send": "outlook"} {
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
