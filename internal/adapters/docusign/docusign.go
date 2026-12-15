// Package docusign is the e-signature adapter for a real DocuSign account,
// built from DocuSign's public documentation only:
//
//   - JWT grant: an RS256 assertion (iss = integration key, sub = the
//     impersonated user's GUID, aud = the auth host, scope "signature
//     impersonation") posted to https://{auth host}/oauth/token; a user
//     who has not consented answers consent_required, which turns health
//     red until a person consents (oauth package, I2).
//   - GET https://{auth host}/oauth/userinfo lists the user's accounts;
//     the REST root is {base_uri}/restapi, and the account is the one
//     configured or else the default one.
//   - Envelopes: POST .../envelopes (status "sent"), GET .../envelopes
//     with from_date, custom_field=name=value and include=custom_fields,
//     recipients (listStatusChanges), GET .../envelopes/{id}, PUT
//     .../envelopes/{id} {"status":"voided"} and PUT .../recipients
//     ?resend_envelope=true, GET .../documents/combined (the signed PDF).
//
// The envelope shapes, our reference in the cfoil_ref text custom field,
// find-before-create and the read-backs are the esign package's, which the
// stand-in and the kernel already use; this package adds the token, the
// account's base URI and a check that the combined document is a PDF
// before the kernel hashes and stores it. Connect webhooks are verified by
// the kernel (HMAC, X-DocuSign-Signature-1).
package docusign

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/esign"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/core"
)

// Config names the auth host and, optionally, the account.
type Config struct {
	AuthHost  string // account-d.docusign.com (demo) or account.docusign.com
	AccountID string // empty: the user's default account
	// UserInfoURL overrides https://{AuthHost}/oauth/userinfo (tests).
	UserInfoURL string
	MaxWait     time.Duration
}

// Adapter is the esign adapter pointed at the account userinfo names.
type Adapter struct {
	cfg      Config
	contract adapters.Contract
	auth     *oauth.Manager
	client   *http.Client
	docs     esign.DocSource

	mu      sync.Mutex
	inner   *esign.Adapter
	baseURI string
}

var (
	_ adapters.Adapter    = (*Adapter)(nil)
	_ adapters.Lister     = (*Adapter)(nil)
	_ adapters.Getter     = (*Adapter)(nil)
	_ adapters.Documenter = (*Adapter)(nil)
)

// TokenURL is the JWT grant's token endpoint for an auth host.
func TokenURL(authHost string) string { return "https://" + authHost + "/oauth/token" }

// Scope is the JWT grant's scope for the eSignature API.
const Scope = "signature impersonation"

// New builds the adapter; the account is resolved on first use.
func New(cfg Config, c adapters.Contract, auth *oauth.Manager, hc *http.Client, docs esign.DocSource) (*Adapter, error) {
	if cfg.AuthHost == "" && cfg.UserInfoURL == "" {
		return nil, errors.New("docusign: the auth host is required")
	}
	if cfg.UserInfoURL == "" {
		cfg.UserInfoURL = "https://" + cfg.AuthHost + "/oauth/userinfo"
	}
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	return &Adapter{cfg: cfg, contract: c, auth: auth, client: hc, docs: docs}, nil
}

func (a *Adapter) Name() string                { return a.contract.Adapter }
func (a *Adapter) Contract() adapters.Contract { return a.contract }

// account resolves the account and its base URI once, from userinfo.
func (a *Adapter) account(ctx context.Context) (*esign.Adapter, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.inner != nil {
		return a.inner, nil
	}
	if a.auth == nil {
		return nil, errors.New("docusign: no JWT credentials configured")
	}
	resp, err := a.auth.Do(ctx, a.client, func() (*http.Request, error) {
		req, err := http.NewRequest("GET", a.cfg.UserInfoURL, nil)
		if err == nil {
			req.Header.Set("Accept", "application/json")
		}
		return req, err
	})
	if err != nil {
		return nil, fmt.Errorf("docusign: userinfo: %w", err)
	}
	defer resp.Body.Close()
	var ui struct {
		Accounts []struct {
			AccountID string `json:"account_id"`
			IsDefault bool   `json:"is_default"`
			BaseURI   string `json:"base_uri"`
		} `json:"accounts"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&ui); err != nil || resp.StatusCode != 200 {
		return nil, fmt.Errorf("docusign: userinfo answered %d", resp.StatusCode)
	}
	for _, acc := range ui.Accounts {
		if (a.cfg.AccountID != "" && acc.AccountID == a.cfg.AccountID) || (a.cfg.AccountID == "" && acc.IsDefault) {
			if !strings.HasPrefix(acc.BaseURI, "https://") && !strings.HasPrefix(acc.BaseURI, "http://127.0.0.1") {
				return nil, fmt.Errorf("docusign: account %s has no https base URI", acc.AccountID)
			}
			a.baseURI = strings.TrimRight(acc.BaseURI, "/")
			a.inner = esign.NewAuthed(a.baseURI+"/restapi", acc.AccountID, a.contract, a.client, a.docs, a.auth, a.cfg.MaxWait)
			return a.inner, nil
		}
	}
	if a.cfg.AccountID != "" {
		return nil, fmt.Errorf("docusign: the user has no account %s", a.cfg.AccountID)
	}
	return nil, errors.New("docusign: the user has no default account")
}

func (a *Adapter) Find(ctx context.Context, in core.Intent) (adapters.Record, bool, error) {
	e, err := a.account(ctx)
	if err != nil {
		return nil, false, err
	}
	return e.Find(ctx, in)
}

func (a *Adapter) Send(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	e, err := a.account(ctx)
	if err != nil {
		return adapters.Reply{}, err
	}
	return e.Send(ctx, in)
}

func (a *Adapter) ReadBack(ctx context.Context, in core.Intent, r adapters.Reply) (adapters.Verdict, error) {
	e, err := a.account(ctx)
	if err != nil {
		return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
	}
	return e.ReadBack(ctx, in, r)
}

func (a *Adapter) List(ctx context.Context, action, ref string) ([]adapters.Record, error) {
	e, err := a.account(ctx)
	if err != nil {
		return nil, err
	}
	return e.List(ctx, action, ref)
}

// Get reads an envelope's status by id (the status read-back).
func (a *Adapter) Get(ctx context.Context, action, id string) (adapters.Record, error) {
	e, err := a.account(ctx)
	if err != nil {
		return nil, err
	}
	return e.Get(ctx, action, id)
}

// Document downloads the combined signed PDF; anything that is not a PDF
// is refused before the kernel hashes and stores it.
func (a *Adapter) Document(ctx context.Context, id string) ([]byte, error) {
	e, err := a.account(ctx)
	if err != nil {
		return nil, err
	}
	b, err := e.Document(ctx, id)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(b, []byte("%PDF-")) {
		return nil, fmt.Errorf("docusign: the combined document of %s is not a PDF", id)
	}
	return b, nil
}

// Health reports the JWT grant and the account; it makes no call.
func (a *Adapter) Health(context.Context) adapters.Health {
	h := adapters.Health{Mode: a.contract.Mode, CheckedAt: time.Now().UTC()}
	if a.auth == nil {
		h.Detail = "no JWT credentials configured (" + strings.Join(a.contract.Env, ", ") + ")"
		return h
	}
	h.OK, h.Detail = a.auth.Health()
	a.mu.Lock()
	if a.baseURI != "" {
		h.Detail += "; account base " + a.baseURI
	}
	a.mu.Unlock()
	return h
}
