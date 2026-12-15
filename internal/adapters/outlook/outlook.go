// Package outlook is the mail adapter for Outlook through Microsoft Graph
// v1.0, sending from one service mailbox with an app-only token, built
// from Microsoft's public documentation only:
//
//   - POST /users/{mailbox}/sendMail answers 202 with no body and saves
//     the message to Sent Items;
//   - a message may carry single-value extended properties; Sent Items is
//     filtered by one with
//     $filter=singleValueExtendedProperties/Any(ep: ep/id eq '…' and ep/value eq '…').
//
// sendMail returns no id and has no idempotency key, so our reference
// (core.Short of the intent key) goes in a string extended property, and
// Find looks for it in Sent Items before any send. The read-back is the
// sent message carrying our reference to the same recipient; Sent Items
// can lag the send, and the contract declares it.
//
// Mail goes only to the recipient allowlist. The kernel checks it before
// the ledger (O2); this adapter checks again, as a second line, and
// refuses one plain address that is not allowed, or anything else.
package outlook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"sort"
	"strings"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/core"
)

// ActSend is the action this adapter serves.
const ActSend = "mail.send"

// ErrNotAllowlisted is wrapped when a recipient is refused before sending.
var ErrNotAllowlisted = errors.New("the recipient is not on the allowlist in force: nothing was sent")

// Config is one sending mailbox.
type Config struct {
	Base    string // https://graph.microsoft.com/v1.0
	Mailbox string // the service mailbox's UPN
	// Allowed reports whether one plain, lower-cased address may receive
	// mail. Nil refuses every recipient.
	Allowed func(addr string) bool
	MaxWait time.Duration
}

// Adapter sends from one mailbox.
type Adapter struct {
	cfg      Config
	contract adapters.Contract
	auth     *oauth.Manager
	client   *http.Client
	refProp  string
	metaProp string
	folder   string
}

var _ adapters.Adapter = (*Adapter)(nil)

// New builds the adapter.
func New(cfg Config, c adapters.Contract, auth *oauth.Manager, hc *http.Client) (*Adapter, error) {
	if cfg.Base == "" || cfg.Mailbox == "" {
		return nil, fmt.Errorf("outlook: Graph base URL and sending mailbox are required")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.MaxWait == 0 {
		cfg.MaxWait = 5 * time.Second
	}
	cfg.Base = strings.TrimRight(cfg.Base, "/")
	s, _ := c.Spec(ActSend)
	a := &Adapter{cfg: cfg, contract: c, auth: auth, client: hc,
		refProp: s.Params["ref_property"], metaProp: s.Params["meta_property"], folder: s.Params["folder"]}
	if a.refProp == "" || a.metaProp == "" {
		return nil, fmt.Errorf("outlook: the contract must name ref_property and meta_property")
	}
	if a.folder == "" {
		a.folder = "SentItems"
	}
	return a, nil
}

func (a *Adapter) Name() string                { return a.contract.Adapter }
func (a *Adapter) Contract() adapters.Contract { return a.contract }

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func ref(in core.Intent) string { return core.Short(in.Key) }

// plainAddress is the address lower-cased when s is one plain address (no
// display name, list or comment); else "".
func plainAddress(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "<>,;()\" \t\r\n") || strings.Count(s, "@") != 1 {
		return ""
	}
	p, err := mail.ParseAddress(s)
	if err != nil || p.Name != "" || !strings.EqualFold(p.Address, s) {
		return ""
	}
	return strings.ToLower(p.Address)
}

func (a *Adapter) recipient(in core.Intent) (string, error) {
	addr := plainAddress(str(in.Args, "email"))
	if addr == "" || a.cfg.Allowed == nil || !a.cfg.Allowed(addr) {
		return "", fmt.Errorf("outlook: %w", ErrNotAllowlisted)
	}
	return addr, nil
}

func (a *Adapter) call(ctx context.Context, method, path string, body any) (int, map[string]any, error) {
	if a.auth == nil {
		return 0, nil, fmt.Errorf("outlook: no credentials configured")
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return 0, nil, err
		}
	}
	resp, err := oauth.DoLimited(ctx, a.auth, a.client, func() (*http.Request, error) {
		var rd io.Reader
		if payload != nil {
			rd = bytes.NewReader(payload)
		}
		req, err := http.NewRequest(method, a.cfg.Base+path, rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, nil
	}, a.cfg.MaxWait)
	if err != nil {
		return 0, nil, fmt.Errorf("outlook: %s %s: %w", method, strings.SplitN(path, "?", 2)[0], err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out)
	return resp.StatusCode, out, nil
}

// sent lists the messages in Sent Items carrying the reference.
func (a *Adapter) sent(ctx context.Context, r string) ([]map[string]any, error) {
	q := url.Values{
		"$filter": {fmt.Sprintf("singleValueExtendedProperties/Any(ep: ep/id eq '%s' and ep/value eq '%s')", a.refProp, r)},
		"$expand": {fmt.Sprintf("singleValueExtendedProperties($filter=id eq '%s')", a.refProp)},
		"$select": {"id,subject,toRecipients,sentDateTime"},
	}
	p := "/users/" + url.PathEscape(a.cfg.Mailbox) + "/mailFolders/" + a.folder + "/messages?" + q.Encode()
	st, body, err := a.call(ctx, "GET", p, nil)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		e, _ := body["error"].(map[string]any)
		return nil, fmt.Errorf("outlook: Sent Items answered %d %s: %s", st, str(e, "code"), str(e, "message"))
	}
	list, _ := body["value"].([]any)
	var out []map[string]any
	for _, x := range list {
		if m, ok := x.(map[string]any); ok && a.carries(m, r) {
			out = append(out, m)
		}
	}
	return out, nil
}

func (a *Adapter) carries(m map[string]any, r string) bool {
	props, _ := m["singleValueExtendedProperties"].([]any)
	for _, p := range props {
		pm, _ := p.(map[string]any)
		if strings.EqualFold(str(pm, "id"), a.refProp) && str(pm, "value") == r {
			return true
		}
	}
	return false
}

func recipients(m map[string]any) []string {
	var out []string
	list, _ := m["toRecipients"].([]any)
	for _, x := range list {
		rm, _ := x.(map[string]any)
		ea, _ := rm["emailAddress"].(map[string]any)
		out = append(out, strings.ToLower(str(ea, "address")))
	}
	return out
}

// Find reports the sent message carrying our reference; two or more are
// a conflict (nothing is sent; a person decides).
func (a *Adapter) Find(ctx context.Context, in core.Intent) (adapters.Record, bool, error) {
	msgs, err := a.sent(ctx, ref(in))
	if err != nil {
		return nil, false, err
	}
	switch len(msgs) {
	case 0:
		return nil, false, nil
	case 1:
		return adapters.Record(msgs[0]), true, nil
	}
	return nil, false, fmt.Errorf("outlook: %d sent messages carry our reference: %w", len(msgs), adapters.ErrConflict)
}

// Send sends the message once, to an allowed recipient only.
func (a *Adapter) Send(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	if in.Action != ActSend {
		return adapters.Reply{}, fmt.Errorf("outlook: action %q is not served", in.Action)
	}
	to, err := a.recipient(in)
	if err != nil {
		return adapters.Reply{}, err
	}
	subject := str(in.Args, "subject")
	if subject == "" {
		subject = fmt.Sprintf("%s: %s", strings.ReplaceAll(str(in.Args, "type"), "_", " "), str(in.Args, "name"))
	}
	content := str(in.Args, "body")
	if content == "" {
		content = fmt.Sprintf("%s\n\nName: %s\nDue: %s\n", subject, str(in.Args, "name"), str(in.Args, "due"))
	}
	// Every other field rides in a second property, so none is dropped.
	meta := map[string]any{}
	keys := make([]string, 0, len(in.Args))
	for k := range in.Args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k != "subject" && k != "body" && k != "email" {
			meta[k] = in.Args[k]
		}
	}
	mb, _ := json.Marshal(meta)
	msg := map[string]any{
		"subject":      subject,
		"body":         map[string]any{"contentType": "Text", "content": content},
		"toRecipients": []any{map[string]any{"emailAddress": map[string]any{"address": to}}},
		"singleValueExtendedProperties": []any{
			map[string]any{"id": a.refProp, "value": ref(in)},
			map[string]any{"id": a.metaProp, "value": string(mb)},
		},
	}
	p := "/users/" + url.PathEscape(a.cfg.Mailbox) + "/sendMail"
	st, body, err := a.call(ctx, "POST", p, map[string]any{"message": msg, "saveToSentItems": true})
	if err != nil {
		return adapters.Reply{}, err
	}
	return adapters.Reply{Status: st, Body: body}, nil
}

// ReadBack looks in Sent Items for the message carrying our reference,
// sent to our recipient.
func (a *Adapter) ReadBack(ctx context.Context, in core.Intent, _ adapters.Reply) (adapters.Verdict, error) {
	if in.Action != ActSend {
		return adapters.Verdict{}, fmt.Errorf("outlook: action %q is not served", in.Action)
	}
	msgs, err := a.sent(ctx, ref(in))
	if err != nil {
		return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
	}
	switch len(msgs) {
	case 0:
		return adapters.Verdict{State: adapters.StateNotApplied, Note: "Sent Items holds no message carrying our reference (yet: Sent Items can lag the send)"}, nil
	case 1:
	default:
		return adapters.Verdict{State: adapters.StateUnknown, Note: fmt.Sprintf("%d sent messages carry our reference", len(msgs))}, nil
	}
	m := msgs[0]
	want := plainAddress(str(in.Args, "email"))
	rs := recipients(m)
	if len(rs) != 1 || rs[0] != want {
		return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: str(m, "id"), Note: "the message carrying our reference went to other recipients"}, nil
	}
	if s := str(in.Args, "subject"); s != "" && str(m, "subject") != s {
		return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: str(m, "id"), Note: "the message carrying our reference has another subject"}, nil
	}
	return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: str(m, "id"),
		Note: "Sent Items holds the message carrying our reference, to our recipient"}, nil
}

// Health reports the grant; it makes no Graph call.
func (a *Adapter) Health(context.Context) adapters.Health {
	h := adapters.Health{Mode: a.contract.Mode, CheckedAt: time.Now().UTC()}
	if a.auth == nil {
		h.Detail = "no credentials configured (" + strings.Join(a.contract.Env, ", ") + ")"
		return h
	}
	h.OK, h.Detail = a.auth.Health()
	if a.cfg.Allowed == nil {
		h.OK = false
		h.Detail += "; no recipient allowlist: every send is refused"
	}
	return h
}
