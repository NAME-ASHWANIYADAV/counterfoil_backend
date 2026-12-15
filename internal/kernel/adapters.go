package kernel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/admin_excel"
	"counterfoil/internal/adapters/darwinbox"
	"counterfoil/internal/adapters/docusign"
	"counterfoil/internal/adapters/entra"
	"counterfoil/internal/adapters/esign"
	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/adapters/mynd_payroll"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/adapters/outlook"
	"counterfoil/internal/adapters/standin"
	"counterfoil/internal/adapters/teams"
	"counterfoil/internal/adapters/zoho_desk"
)

// integrationsDir is where bindings.json and contracts/ live. By default it
// sits beside the extensions directory.
func integrationsDir(cfg Config) string {
	if cfg.IntegrationsDir != "" {
		return cfg.IntegrationsDir
	}
	return filepath.Join(filepath.Dir(cfg.ExtDir), "integrations")
}

// buildRegistry loads the bindings and every contract, builds one adapter
// per contract and wraps each in a fault injector. The injectors are
// returned by adapter name. allowed is the mail allowlist the outlook
// adapter checks again before sending (nil refuses every recipient).
func buildRegistry(cfg Config, allowed func(string) bool) (*adapters.Registry, map[string]*fault.Injector, error) {
	dir := integrationsDir(cfg)
	b, err := adapters.LoadBindings(filepath.Join(dir, "bindings.json"))
	if err != nil {
		return nil, nil, err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "contracts", "*.json"))
	if err != nil {
		return nil, nil, err
	}
	sort.Strings(paths)
	reg := adapters.NewRegistry(b)
	faults := map[string]*fault.Injector{}
	deps := &realDeps{cfg: cfg, allowed: allowed}
	for _, p := range paths {
		c, err := adapters.LoadContract(p)
		if err != nil {
			return nil, nil, err
		}
		var ad adapters.Adapter
		switch c.Adapter {
		case "standin":
			ad = standin.New(cfg.MocksURL, c, &http.Client{Timeout: cfg.DispatchTimeout})
		case "esign_standin":
			// The e-signature stand-in in the mock server; documents are
			// read from the kernel's store by the hash HR Admin approved.
			docs := DocStore{Dir: filepath.Join(cfg.DataDir, "documents")}
			ad = esign.New(strings.TrimRight(cfg.MocksURL, "/")+"/esign/restapi", "standin-account", c,
				&http.Client{Timeout: cfg.DispatchTimeout}, docs.Get)
		case "mynd_payroll":
			// Stand-in mode only (D-10): MYND publishes no API, so the
			// adapter talks to the MYND-shaped stand-in in the mock server.
			if c.Mode != adapters.ModeStandin {
				return nil, nil, fmt.Errorf("contract %s: mynd_payroll runs in stand-in mode only", p)
			}
			ad = mynd_payroll.New(strings.TrimRight(cfg.MocksURL, "/")+"/mynd/v1", c, &http.Client{Timeout: cfg.DispatchTimeout})
		case "darwinbox_standin":
			// The Darwinbox stand-in the intake poller reads (HRISURL).
			ad = darwinbox.New(cfg.HRISURL, cfg.HRISKey, c, &http.Client{Timeout: cfg.DispatchTimeout})
		case "zoho_desk", "entra", "outlook", "teams", "docusign", "admin_excel":
			// Real systems: credentials from the environment only.
			if ad, err = deps.build(c); err != nil {
				return nil, nil, fmt.Errorf("contract %s: %w", p, err)
			}
		default:
			return nil, nil, fmt.Errorf("contract %s: no adapter implementation for %q", p, c.Adapter)
		}
		inj := fault.Wrap(ad)
		if err := reg.Register(inj); err != nil {
			return nil, nil, err
		}
		faults[inj.Name()] = inj
	}
	return reg, faults, nil
}

// BindingResolver loads the bindings and contracts in dir and returns a
// function that reports whether an action resolves to a bound contract. It
// sends nothing anywhere; `cfoil check` uses it.
func BindingResolver(dir string) (func(action string) error, error) {
	reg, _, err := buildRegistry(Config{IntegrationsDir: dir}, nil)
	if err != nil {
		return nil, err
	}
	if err := reg.Validate(); err != nil {
		return nil, err
	}
	return registryResolver(reg), nil
}

func registryResolver(reg *adapters.Registry) func(string) error {
	return func(action string) error {
		_, _, err := reg.Resolve(action)
		return err
	}
}

// Adapters returns the registry effects are dispatched through.
func (a *App) Adapters() *adapters.Registry { return a.adapters }

// Fault returns the fault injector wrapping the named adapter. A registry
// supplied through Config.Registry has none.
func (a *App) Fault(name string) (*fault.Injector, bool) {
	f, ok := a.faults[name]
	return f, ok
}

// opCtx bounds one adapter call. Adapters may retry internally (the
// stand-in reads back up to three times), so allow several timeouts.
func (a *App) opCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 4*a.cfg.DispatchTimeout)
}

// refusalReason turns a CheckArgs error into a sentence for people.
func refusalReason(err error, adapter string) string {
	var fe *adapters.FieldError
	if errors.As(err, &fe) {
		noun, verb := "field", "is"
		if len(fe.Refused) > 1 {
			noun, verb = "fields", "are"
		}
		return fmt.Sprintf("%s %s %s outside the %s contract", noun, strings.Join(fe.Refused, ", "), verb, adapter)
	}
	return err.Error()
}

// needEnv returns the named variables' values, or an error naming every
// one that is empty (names only, never values).
func needEnv(names ...string) (map[string]string, error) {
	out := map[string]string{}
	var missing []string
	for _, n := range names {
		v := strings.TrimSpace(os.Getenv(n))
		if v == "" {
			missing = append(missing, n)
		}
		out[n] = v
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("real adapter needs %s (see .env.example)", strings.Join(missing, ", "))
	}
	return out, nil
}

// persistRefresh keeps a refresh token the server rotates under the data
// directory (tokens/<name>.json, mode 0600), so a restart does not lose it.
// With no data directory (`cfoil check`) the token is kept in memory only.
func persistRefresh(cfg Config, m *oauth.Manager, name string) error {
	if cfg.DataDir == "" {
		return nil
	}
	return m.PersistTo(filepath.Join(cfg.DataDir, "tokens", name+".json"))
}

// realDeps builds the real adapters of one registry. The delegated
// Microsoft 365 sign-in (the service user's, from cfoil auth m365) is one
// token manager shared by Teams and the Admin sheet, so a refresh token one
// of them rotates is the one the other uses.
type realDeps struct {
	cfg     Config
	allowed func(string) bool
	m365    *oauth.Manager
}

// m365Token is the shared delegated token manager: a public client (no
// secret), refresh token from the environment, rotated tokens kept under
// the data directory.
func (d *realDeps) m365Token(hc *http.Client) (*oauth.Manager, error) {
	if d.m365 != nil {
		return d.m365, nil
	}
	e, err := needEnv("CFOIL_ENTRA_TENANT_ID", "CFOIL_M365_CLIENT_ID", "CFOIL_M365_REFRESH_TOKEN")
	if err != nil {
		return nil, err
	}
	u := envOr("CFOIL_ENTRA_LOGIN_URL", "https://login.microsoftonline.com") + "/" + url.PathEscape(e["CFOIL_ENTRA_TENANT_ID"]) + "/oauth2/v2.0/token"
	m := oauth.RefreshToken(u, e["CFOIL_M365_CLIENT_ID"], "", e["CFOIL_M365_REFRESH_TOKEN"], M365Scopes(), hc)
	if err := persistRefresh(d.cfg, m, "m365"); err != nil {
		return nil, err
	}
	d.m365 = m
	return m, nil
}

// BuildRealAdapter builds one real adapter from its contract in
// integrations/contracts.real and the environment, outside any registry
// (for one-off commands such as cfoil seed-entra). Nothing is bound.
func BuildRealAdapter(cfg Config, name string) (adapters.Adapter, error) {
	c, err := adapters.LoadContract(filepath.Join(integrationsDir(cfg), "contracts.real", name+".json"))
	if err != nil {
		return nil, err
	}
	d := &realDeps{cfg: cfg, allowed: func(string) bool { return false }}
	return d.build(c)
}

// M365Scopes are the delegated scopes of the service user's sign-in:
// Teams channel posts and reads, and the Admin sheet. CFOIL_M365_SCOPES
// replaces the default (for example to add Files.ReadWrite.All when the
// spike shows Sites.Selected alone is not enough).
func M365Scopes() string {
	return envOr("CFOIL_M365_SCOPES", "offline_access User.Read ChannelMessage.Send ChannelMessage.Read.All Sites.Selected")
}

// build builds a real adapter from its contract and the environment.
// Secrets are read here and held only by the token manager.
func (d *realDeps) build(c adapters.Contract) (adapters.Adapter, error) {
	cfg, allowed := d.cfg, d.allowed
	hc := &http.Client{Timeout: 10 * time.Second}
	graph := envOr("CFOIL_GRAPH_URL", "https://graph.microsoft.com/v1.0")
	msToken := func() (*oauth.Manager, error) {
		e, err := needEnv("CFOIL_ENTRA_TENANT_ID", "CFOIL_ENTRA_CLIENT_ID", "CFOIL_ENTRA_CLIENT_SECRET")
		if err != nil {
			return nil, err
		}
		u := envOr("CFOIL_ENTRA_LOGIN_URL", "https://login.microsoftonline.com") + "/" + url.PathEscape(e["CFOIL_ENTRA_TENANT_ID"]) + "/oauth2/v2.0/token"
		return oauth.ClientCredentials(u, e["CFOIL_ENTRA_CLIENT_ID"], e["CFOIL_ENTRA_CLIENT_SECRET"], "https://graph.microsoft.com/.default", hc), nil
	}
	switch c.Adapter {
	case "zoho_desk":
		e, err := needEnv("CFOIL_ZOHO_CLIENT_ID", "CFOIL_ZOHO_CLIENT_SECRET", "CFOIL_ZOHO_REFRESH_TOKEN", "CFOIL_ZOHO_ORG_ID",
			"CFOIL_ZOHO_DEPARTMENT_ID", "CFOIL_ZOHO_CONTACT_EMAIL", "CFOIL_REF_HMAC_KEY")
		if err != nil {
			return nil, err
		}
		tok := oauth.RefreshToken(envOr("CFOIL_ZOHO_ACCOUNTS_URL", "https://accounts.zoho.in")+"/oauth/v2/token",
			e["CFOIL_ZOHO_CLIENT_ID"], e["CFOIL_ZOHO_CLIENT_SECRET"], e["CFOIL_ZOHO_REFRESH_TOKEN"], "", hc)
		if err := persistRefresh(cfg, tok, "zoho"); err != nil {
			return nil, err
		}
		return zoho_desk.New(zoho_desk.Config{
			Base: envOr("CFOIL_ZOHO_DESK_URL", "https://desk.zoho.in"), OrgID: e["CFOIL_ZOHO_ORG_ID"],
			DepartmentID: e["CFOIL_ZOHO_DEPARTMENT_ID"], ContactEmail: e["CFOIL_ZOHO_CONTACT_EMAIL"],
			ContactID: os.Getenv("CFOIL_ZOHO_CONTACT_ID"), APIUserID: os.Getenv("CFOIL_ZOHO_API_USER_ID"),
			RefMode: os.Getenv("CFOIL_ZOHO_REF_MODE"), Channel: os.Getenv("CFOIL_ZOHO_CHANNEL"), RefKey: []byte(e["CFOIL_REF_HMAC_KEY"]),
		}, c, tok, hc)
	case "entra":
		e, err := needEnv("CFOIL_ENTRA_DOMAIN")
		if err != nil {
			return nil, err
		}
		tok, err := msToken()
		if err != nil {
			return nil, err
		}
		return entra.New(entra.Config{Base: graph, Domain: e["CFOIL_ENTRA_DOMAIN"]}, c, tok, hc)
	case "outlook":
		e, err := needEnv("CFOIL_OUTLOOK_SENDER")
		if err != nil {
			return nil, err
		}
		tok, err := msToken()
		if err != nil {
			return nil, err
		}
		return outlook.New(outlook.Config{Base: graph, Mailbox: e["CFOIL_OUTLOOK_SENDER"], Allowed: allowed}, c, tok, hc)
	case "teams":
		e, err := needEnv("CFOIL_TEAMS_CHANNELS")
		if err != nil {
			return nil, err
		}
		chans, err := teams.ParseChannels(e["CFOIL_TEAMS_CHANNELS"])
		if err != nil {
			return nil, err
		}
		tok, err := d.m365Token(hc)
		if err != nil {
			return nil, err
		}
		return teams.New(teams.Config{Base: graph, Channels: chans}, c, tok, hc)
	case "admin_excel":
		e, err := needEnv("CFOIL_ADMIN_SITE", "CFOIL_ADMIN_PATH")
		if err != nil {
			return nil, err
		}
		tok, err := d.m365Token(hc)
		if err != nil {
			return nil, err
		}
		return admin_excel.New(admin_excel.Config{Base: graph, Site: e["CFOIL_ADMIN_SITE"], Path: e["CFOIL_ADMIN_PATH"],
			Table: os.Getenv("CFOIL_ADMIN_TABLE")}, c, tok, hc)
	case "docusign":
		e, err := needEnv("CFOIL_DOCUSIGN_AUTH_HOST", "CFOIL_DOCUSIGN_INTEGRATION_KEY", "CFOIL_DOCUSIGN_USER_ID", "CFOIL_DOCUSIGN_RSA_KEY_FILE")
		if err != nil {
			return nil, err
		}
		pemBytes, err := os.ReadFile(e["CFOIL_DOCUSIGN_RSA_KEY_FILE"])
		if err != nil {
			return nil, errors.New("docusign: the RSA key file named by CFOIL_DOCUSIGN_RSA_KEY_FILE cannot be read")
		}
		key, err := oauth.ParseRSAPrivateKey(pemBytes)
		if err != nil {
			return nil, err
		}
		host := e["CFOIL_DOCUSIGN_AUTH_HOST"]
		tok := oauth.JWTBearer(docusign.TokenURL(host), oauth.JWTClaims{Issuer: e["CFOIL_DOCUSIGN_INTEGRATION_KEY"],
			Subject: e["CFOIL_DOCUSIGN_USER_ID"], Audience: host, Scope: docusign.Scope}, key, hc)
		docs := DocStore{Dir: filepath.Join(cfg.DataDir, "documents")}
		return docusign.New(docusign.Config{AuthHost: host, AccountID: os.Getenv("CFOIL_DOCUSIGN_ACCOUNT_ID")}, c, tok,
			&http.Client{Timeout: 30 * time.Second}, docs.Get)
	}
	return nil, fmt.Errorf("no real adapter %q", c.Adapter)
}
