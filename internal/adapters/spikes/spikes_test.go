//go:build integration

// Package spikes holds the Phase 2.1 spikes: tests that run the real
// adapters against the team's sandbox accounts. They are built only with
// -tags integration and skip unless CFOIL_SPIKE=1 and the system's
// variables are set; credentials come from the environment only and are
// never logged. What each proves, and how to run it:
// docs/superpowers/notes/2026-12-16-spikes.md.
package spikes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/admin_excel"
	"counterfoil/internal/adapters/docusign"
	"counterfoil/internal/adapters/entra"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/adapters/outlook"
	"counterfoil/internal/adapters/teams"
	"counterfoil/internal/adapters/zoho_desk"
	"counterfoil/internal/core"
)

// need skips unless the spike is switched on and every variable is set.
func need(t *testing.T, names ...string) map[string]string {
	t.Helper()
	if os.Getenv("CFOIL_SPIKE") != "1" {
		t.Skip("set CFOIL_SPIKE=1 to run the spikes against the sandboxes")
	}
	out := map[string]string{}
	var missing []string
	for _, n := range names {
		if out[n] = os.Getenv(n); out[n] == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		t.Skip("not set: " + strings.Join(missing, ", "))
	}
	return out
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func contract(t *testing.T, name string) adapters.Contract {
	c, err := adapters.LoadContract(filepath.Join("..", "..", "..", "integrations", "contracts.real", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// key is a fresh intent key for one spike run.
func key(what string) string {
	return core.Hash([]byte(fmt.Sprintf("spike|%s|%d", what, time.Now().UnixNano())))
}

// until polls f until it is true or the limit passes, and returns how long
// it took (the lag the contract must declare).
func until(t *testing.T, limit time.Duration, f func() bool) (time.Duration, bool) {
	start := time.Now()
	for wait := 500 * time.Millisecond; time.Since(start) < limit; wait = min(2*wait, 8*time.Second) {
		if f() {
			return time.Since(start), true
		}
		time.Sleep(wait)
	}
	return time.Since(start), false
}

func msToken(e map[string]string) *oauth.Manager {
	u := env("CFOIL_ENTRA_LOGIN_URL", "https://login.microsoftonline.com") + "/" + e["CFOIL_ENTRA_TENANT_ID"] + "/oauth2/v2.0/token"
	return oauth.ClientCredentials(u, e["CFOIL_ENTRA_CLIENT_ID"], e["CFOIL_ENTRA_CLIENT_SECRET"], "https://graph.microsoft.com/.default", nil)
}

// Zoho: create, search by our ref, get; the search-index lag; whether the
// custom field is kept on this plan.
func TestSpikeZohoDesk(t *testing.T) {
	e := need(t, "CFOIL_ZOHO_CLIENT_ID", "CFOIL_ZOHO_CLIENT_SECRET", "CFOIL_ZOHO_REFRESH_TOKEN", "CFOIL_ZOHO_ORG_ID",
		"CFOIL_ZOHO_DEPARTMENT_ID", "CFOIL_ZOHO_CONTACT_EMAIL", "CFOIL_REF_HMAC_KEY")
	tok := oauth.RefreshToken(env("CFOIL_ZOHO_ACCOUNTS_URL", "https://accounts.zoho.in")+"/oauth/v2/token",
		e["CFOIL_ZOHO_CLIENT_ID"], e["CFOIL_ZOHO_CLIENT_SECRET"], e["CFOIL_ZOHO_REFRESH_TOKEN"], "", nil)
	a, err := zoho_desk.New(zoho_desk.Config{Base: env("CFOIL_ZOHO_DESK_URL", "https://desk.zoho.in"), OrgID: e["CFOIL_ZOHO_ORG_ID"],
		DepartmentID: e["CFOIL_ZOHO_DEPARTMENT_ID"], ContactEmail: e["CFOIL_ZOHO_CONTACT_EMAIL"],
		ContactID: os.Getenv("CFOIL_ZOHO_CONTACT_ID"), APIUserID: os.Getenv("CFOIL_ZOHO_API_USER_ID"),
		RefMode: os.Getenv("CFOIL_ZOHO_REF_MODE"), RefKey: []byte(e["CFOIL_REF_HMAC_KEY"])}, contract(t, "zoho_desk"), tok, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	in := core.Intent{Key: key("zoho"), Action: zoho_desk.ActCreate, Args: map[string]any{"employee_id": "SPIKE", "type": "spike",
		"name": "Counterfoil spike (safe to close)", "due": time.Now().AddDate(0, 0, 7).Format("2006-01-02"), "asset": "none"}}
	r, err := a.Send(ctx, in)
	if err != nil || r.Status/100 != 2 {
		t.Fatalf("create: status %d, %v, body %v", r.Status, err, r.Body)
	}
	t.Logf("created ticket %s", r.ID)
	cf, _ := r.Body["cf"].(map[string]any)
	t.Logf("custom field kept on this plan: %v (if false, set CFOIL_ZOHO_REF_MODE=subject_tag)", cf != nil && cf["cf_counterfoil_ref"] == a.Ref(in))
	if v, _ := a.ReadBack(ctx, in, r); v.State != adapters.StateApplied {
		t.Errorf("read-back by id: %+v", v)
	}
	lag, ok := until(t, 5*time.Minute, func() bool { _, found, err := a.Find(ctx, in); return err == nil && found })
	t.Logf("search-index lag: %s (found: %v); contract lag_seconds must cover it", lag.Round(time.Second), ok)
	used, limit := a.Credits()
	t.Logf("API calls this run: %d (declared daily credits %d)", used, limit)
	cancel := core.Intent{Key: key("zoho-close"), Action: zoho_desk.ActCancel, Args: map[string]any{"employee_id": "SPIKE", "ticket_id": r.ID, "status": "closed", "note": "spike: closed"}}
	if _, err := a.Send(ctx, cancel); err != nil {
		t.Errorf("close: %v", err)
	}
}

// Graph users: create, get, patch and delete a user; the replication lag;
// the revoke's sessions-valid-from time.
func TestSpikeGraphUsers(t *testing.T) {
	e := need(t, "CFOIL_ENTRA_TENANT_ID", "CFOIL_ENTRA_CLIENT_ID", "CFOIL_ENTRA_CLIENT_SECRET", "CFOIL_ENTRA_DOMAIN")
	a, err := entra.New(entra.Config{Base: env("CFOIL_GRAPH_URL", "https://graph.microsoft.com/v1.0"), Domain: e["CFOIL_ENTRA_DOMAIN"]}, contract(t, "entra"), msToken(e), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	emp := fmt.Sprintf("SPIKE%d", time.Now().Unix())
	args := map[string]any{"employee_id": emp, "email": "", "name": "Cfoil Spike " + emp[5:], "enabled": false}
	create := core.Intent{Key: key("entra-create"), Action: entra.ActCreate, Args: args}
	r, err := a.Send(ctx, create)
	if err != nil || r.Status != 201 {
		t.Fatalf("create: status %d, %v", r.Status, err)
	}
	t.Logf("created user %s", r.ID)
	if v, _ := a.ReadBack(ctx, create, r); v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Errorf("read-back by id: %+v (does the tenant keep onPremisesExtensionAttributes on a cloud-only user?)", v)
	}
	lag, ok := until(t, 3*time.Minute, func() bool { _, found, err := a.Find(ctx, create); return err == nil && found })
	t.Logf("replication lag (employeeId filter): %s (found: %v)", lag.Round(time.Second), ok)
	small := map[string]any{"employee_id": emp, "email": ""}
	for _, act := range []string{entra.ActEnable, entra.ActRevoke, entra.ActDisable, entra.ActDelete} {
		in := core.Intent{Key: key("entra-" + act), Action: act, Args: small}
		r, err := a.Send(ctx, in)
		if err != nil || r.Status/100 != 2 {
			t.Fatalf("%s: status %d, %v, body %v", act, r.Status, err, r.Body)
		}
		lag, ok := until(t, 3*time.Minute, func() bool {
			v, _ := a.ReadBack(ctx, in, r)
			return v.State == adapters.StateApplied && v.Evidence == core.EvAttributed
		})
		t.Logf("%s read back attributed after %s (%v)", act, lag.Round(time.Second), ok)
	}
}

// Graph mail: sendMail, then find the message in Sent Items by our
// extended property; the Sent Items lag.
func TestSpikeGraphMail(t *testing.T) {
	e := need(t, "CFOIL_ENTRA_TENANT_ID", "CFOIL_ENTRA_CLIENT_ID", "CFOIL_ENTRA_CLIENT_SECRET", "CFOIL_OUTLOOK_SENDER", "CFOIL_SPIKE_MAIL_TO")
	to := strings.ToLower(e["CFOIL_SPIKE_MAIL_TO"]) // one of the team's allowlisted mailboxes
	a, err := outlook.New(outlook.Config{Base: env("CFOIL_GRAPH_URL", "https://graph.microsoft.com/v1.0"), Mailbox: e["CFOIL_OUTLOOK_SENDER"],
		Allowed: func(addr string) bool { return addr == to }}, contract(t, "outlook"), msToken(e), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	in := core.Intent{Key: key("mail"), Action: outlook.ActSend, Args: map[string]any{"employee_id": "SPIKE", "type": "spike",
		"name": "Spike", "email": to, "due": "", "subject": "Counterfoil spike (safe to delete)", "body": "A spike of the mail adapter.", "template_version": "spike"}}
	r, err := a.Send(ctx, in)
	if err != nil || r.Status != 202 {
		t.Fatalf("sendMail: status %d, %v, body %v", r.Status, err, r.Body)
	}
	lag, ok := until(t, 3*time.Minute, func() bool { v, _ := a.ReadBack(ctx, in, r); return v.State == adapters.StateApplied })
	t.Logf("found in Sent Items by the extended property after %s (%v)", lag.Round(time.Second), ok)
	if !ok {
		t.Error("the sent message was not found by its extended property")
	}
}

// DocuSign: the JWT grant (RS256) yields a token for the developer account.
func TestSpikeDocuSignJWT(t *testing.T) {
	e := need(t, "CFOIL_DOCUSIGN_INTEGRATION_KEY", "CFOIL_DOCUSIGN_USER_ID", "CFOIL_DOCUSIGN_RSA_KEY_FILE")
	pemBytes, err := os.ReadFile(e["CFOIL_DOCUSIGN_RSA_KEY_FILE"])
	if err != nil {
		t.Fatal("read the RSA key file: ", err)
	}
	key, err := oauth.ParseRSAPrivateKey(pemBytes)
	if err != nil {
		t.Fatal(err)
	}
	host := env("CFOIL_DOCUSIGN_AUTH_HOST", "account-d.docusign.com")
	m := oauth.JWTBearer("https://"+host+"/oauth/token", oauth.JWTClaims{Issuer: e["CFOIL_DOCUSIGN_INTEGRATION_KEY"],
		Subject: e["CFOIL_DOCUSIGN_USER_ID"], Audience: host, Scope: "signature impersonation"}, key, nil)
	if _, err := m.Token(context.Background()); err != nil {
		t.Fatalf("JWT grant: %v (consent_required: grant consent once for the integration key)", err)
	}
	t.Log("JWT grant returned an access token")
}

// m365Delegated is the service user's delegated token (cfoil auth m365).
func m365Delegated(e map[string]string) *oauth.Manager {
	u := env("CFOIL_ENTRA_LOGIN_URL", "https://login.microsoftonline.com") + "/" + e["CFOIL_ENTRA_TENANT_ID"] + "/oauth2/v2.0/token"
	scopes := env("CFOIL_M365_SCOPES", "offline_access User.Read ChannelMessage.Send ChannelMessage.Read.All Sites.Selected")
	return oauth.RefreshToken(u, e["CFOIL_M365_CLIENT_ID"], "", e["CFOIL_M365_REFRESH_TOKEN"], scopes, nil)
}

// Teams: a delegated channel post as the service user, found among the
// channel's messages by our footer, read back by id; the list lag.
func TestSpikeTeamsPost(t *testing.T) {
	e := need(t, "CFOIL_ENTRA_TENANT_ID", "CFOIL_M365_CLIENT_ID", "CFOIL_M365_REFRESH_TOKEN", "CFOIL_TEAMS_CHANNELS")
	chans, err := teams.ParseChannels(e["CFOIL_TEAMS_CHANNELS"])
	if err != nil {
		t.Fatal(err)
	}
	var name string
	for n := range chans {
		name = n
		break
	}
	a, err := teams.New(teams.Config{Base: env("CFOIL_GRAPH_URL", "https://graph.microsoft.com/v1.0"), Channels: chans},
		contract(t, "teams"), m365Delegated(e), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	in := core.Intent{Key: key("teams"), Action: teams.ActPost, Args: map[string]any{"channel": name,
		"date": time.Now().Format("2006-01-02"), "text": "Counterfoil spike (safe to delete)"}}
	if _, found, err := a.Find(ctx, in); err != nil || found {
		t.Fatalf("find before post: found=%v err=%v", found, err)
	}
	r, err := a.Send(ctx, in)
	if err != nil || r.Status != 201 {
		t.Fatalf("post: status %d, %v", r.Status, err)
	}
	lag, ok := until(t, 2*time.Minute, func() bool { v, _ := a.ReadBack(ctx, in, r); return v.State == adapters.StateApplied })
	t.Logf("message %s found by our footer after %s (%v)", r.ID, lag.Round(time.Second), ok)
	if !ok {
		t.Error("the posted message was not found among the channel's messages by our footer")
	}
}

// Admin sheet: add a row to the table, find it by Ref after a sort, update
// our columns only, read Admin's back. The spike row stays (never deleted);
// mark it in the sheet as a spike.
func TestSpikeAdminSheet(t *testing.T) {
	e := need(t, "CFOIL_ENTRA_TENANT_ID", "CFOIL_M365_CLIENT_ID", "CFOIL_M365_REFRESH_TOKEN", "CFOIL_ADMIN_SITE", "CFOIL_ADMIN_PATH")
	a, err := admin_excel.New(admin_excel.Config{Base: env("CFOIL_GRAPH_URL", "https://graph.microsoft.com/v1.0"),
		Site: e["CFOIL_ADMIN_SITE"], Path: e["CFOIL_ADMIN_PATH"], Table: os.Getenv("CFOIL_ADMIN_TABLE")},
		contract(t, "admin_excel"), m365Delegated(e), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	args := map[string]any{"employee_id": "SPIKE", "type": "Issue", "name": "=Spike row (safe to ignore)", "date": "2099-01-01",
		"location": "Spike", "unit": "Spike", "requested_on": time.Now().Format("2006-01-02"), "request": "Open", "request_note": "spike"}
	in := core.Intent{Key: key("sheet"), Action: admin_excel.ActIssue, Args: args}
	if _, err := a.Send(ctx, in); err != nil {
		t.Fatalf("add row: %v", err)
	}
	if v, _ := a.ReadBack(ctx, in, adapters.Reply{}); v.State != adapters.StateApplied {
		t.Fatalf("read back: %+v (a name starting with = must read back as text)", v)
	}
	t.Log("row added and read back by Ref; now sort the table in Excel for the web and keep the file open while the update runs")
	up := core.Intent{Key: key("sheet-up"), Action: admin_excel.ActUpdate, Args: map[string]any{"employee_id": "SPIKE",
		"ref": core.Short(in.Key), "date": "2099-01-02", "request": "Changed", "request_note": "spike update"}}
	_, err = a.Send(ctx, up)
	var rl *oauth.RateLimited
	switch {
	case errors.As(err, &rl):
		t.Logf("update answered busy/locked, wait %s: record which innerError code (accessConflict?)", rl.RetryAfter)
	case err != nil:
		t.Fatalf("update: %v", err)
	default:
		if v, _ := a.ReadBack(ctx, up, adapters.Reply{}); v.State != adapters.StateApplied {
			t.Errorf("update read back: %+v", v)
		}
	}
}

// DocuSign: an envelope to an allowlisted signer, found by the cfoil_ref
// custom field with listStatusChanges, its status read back, then voided.
func TestSpikeDocuSignEnvelope(t *testing.T) {
	e := need(t, "CFOIL_DOCUSIGN_INTEGRATION_KEY", "CFOIL_DOCUSIGN_USER_ID", "CFOIL_DOCUSIGN_RSA_KEY_FILE", "CFOIL_SPIKE_MAIL_TO")
	pemBytes, err := os.ReadFile(e["CFOIL_DOCUSIGN_RSA_KEY_FILE"])
	if err != nil {
		t.Fatal("read the RSA key file: ", err)
	}
	k, err := oauth.ParseRSAPrivateKey(pemBytes)
	if err != nil {
		t.Fatal(err)
	}
	host := env("CFOIL_DOCUSIGN_AUTH_HOST", "account-d.docusign.com")
	tok := oauth.JWTBearer(docusign.TokenURL(host), oauth.JWTClaims{Issuer: e["CFOIL_DOCUSIGN_INTEGRATION_KEY"],
		Subject: e["CFOIL_DOCUSIGN_USER_ID"], Audience: host, Scope: docusign.Scope}, k, nil)
	doc := []byte("<html><body><p>Counterfoil spike offer (safe to void).</p></body></html>")
	h := core.Hash(doc)
	a, err := docusign.New(docusign.Config{AuthHost: host, AccountID: os.Getenv("CFOIL_DOCUSIGN_ACCOUNT_ID")}, contract(t, "docusign"), tok, nil,
		func(want string) ([]byte, error) {
			if want != h {
				return nil, fmt.Errorf("no document %s", want)
			}
			return doc, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	in := core.Intent{Key: key("envelope"), Action: "esign.envelope.create", Args: map[string]any{"employee_id": "SPIKE",
		"offer_ref": "SPIKE-OFFER", "signer_name": "Spike Signer", "signer_email": e["CFOIL_SPIKE_MAIL_TO"], "document_hash": h,
		"template_version": "spike", "subject": "Counterfoil spike (safe to void)"}}
	r, err := a.Send(ctx, in)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	lag, ok := until(t, 2*time.Minute, func() bool { v, _ := a.ReadBack(ctx, in, r); return v.State == adapters.StateApplied })
	t.Logf("envelope %s found by cfoil_ref after %s (%v)", r.ID, lag.Round(time.Second), ok)
	if rec, err := a.Get(ctx, "esign.envelope.create", r.ID); err == nil {
		t.Logf("status read-back: %v", rec["status"])
	}
	void := core.Intent{Key: key("void"), Action: "esign.envelope.void", Args: map[string]any{"employee_id": "SPIKE",
		"offer_ref": "SPIKE-OFFER", "envelope_id": r.ID, "reason": "spike"}}
	if _, err := a.Send(ctx, void); err != nil {
		t.Errorf("void: %v", err)
	}
}
