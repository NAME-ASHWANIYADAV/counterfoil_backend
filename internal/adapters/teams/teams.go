// Package teams is the chat adapter for Microsoft Teams channels through
// Microsoft Graph v1.0, built from Microsoft's public documentation only:
//
//   - POST /teams/{team-id}/channels/{channel-id}/messages sends a channel
//     message (201 and the chatMessage). Normal channel messages need a
//     delegated token (ChannelMessage.Send); application permissions are
//     for migration only, so this adapter posts as the seat's service user,
//     signed in once with `cfoil auth m365`.
//   - GET .../messages lists root messages (at most 50 a page, ordered by
//     the last change to the reply chain, @odata.nextLink for the next
//     page) and GET .../messages/{id} reads one; both need
//     ChannelMessage.Read.All (delegated).
//
// A channel message has no idempotency key and no custom property, so our
// reference (core.Short of the intent key) goes in the message body as a
// small footer, "cfoil:<ref>". Find looks for it in the channel's recent
// messages before any post; a message counts as ours only when it carries
// the footer AND was posted by our service user (GET /me), so a person
// pasting the footer is not taken for our post. The read-back reads the
// message by its id.
//
// Logical channel names (the digest's "celebrations") map to a team and
// channel id from config; a post to an unmapped channel is refused before
// anything is sent.
package teams

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/core"
)

// ActPost is the action this adapter serves.
const ActPost = "chat.post"

// ErrUnknownChannel is wrapped when the channel has no team and channel id.
var ErrUnknownChannel = errors.New("the chat channel is not mapped to a Teams team and channel: nothing was sent")

// Channel is one Teams channel.
type Channel struct {
	TeamID    string
	ChannelID string
}

// Config is the Graph root and the channel map.
type Config struct {
	Base     string             // https://graph.microsoft.com/v1.0
	Channels map[string]Channel // logical name -> team and channel
	Pages    int                // message pages Find reads (50 each); default 4
	MaxWait  time.Duration
}

// ParseChannels reads "name=team-id/channel-id,..." (CFOIL_TEAMS_CHANNELS).
func ParseChannels(s string) (map[string]Channel, error) {
	out := map[string]Channel{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, ids, ok := strings.Cut(part, "=")
		team, ch, ok2 := strings.Cut(ids, "/")
		if !ok || !ok2 || strings.TrimSpace(name) == "" || team == "" || ch == "" {
			return nil, fmt.Errorf("teams: channel entry %q is not name=team-id/channel-id", part)
		}
		out[strings.TrimSpace(name)] = Channel{TeamID: strings.TrimSpace(team), ChannelID: strings.TrimSpace(ch)}
	}
	return out, nil
}

// Adapter posts to mapped channels as the service user.
type Adapter struct {
	cfg      Config
	contract adapters.Contract
	auth     *oauth.Manager
	client   *http.Client

	mu sync.Mutex
	me string // the service user's object id
}

var _ adapters.Adapter = (*Adapter)(nil)

// New builds the adapter.
func New(cfg Config, c adapters.Contract, auth *oauth.Manager, hc *http.Client) (*Adapter, error) {
	if cfg.Base == "" {
		return nil, errors.New("teams: the Graph base URL is required")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.Pages <= 0 {
		cfg.Pages = 4
	}
	if cfg.MaxWait == 0 {
		cfg.MaxWait = 5 * time.Second
	}
	cfg.Base = strings.TrimRight(cfg.Base, "/")
	return &Adapter{cfg: cfg, contract: c, auth: auth, client: hc}, nil
}

func (a *Adapter) Name() string                { return a.contract.Adapter }
func (a *Adapter) Contract() adapters.Contract { return a.contract }

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func ref(in core.Intent) string { return core.Short(in.Key) }

// Marker is the footer text that carries our reference.
func Marker(r string) string { return "cfoil:" + r }

func (a *Adapter) channel(in core.Intent) (Channel, error) {
	ch, ok := a.cfg.Channels[str(in.Args, "channel")]
	if !ok {
		return Channel{}, fmt.Errorf("teams: %w", ErrUnknownChannel)
	}
	return ch, nil
}

func (a *Adapter) messagesPath(ch Channel) string {
	return "/teams/" + url.PathEscape(ch.TeamID) + "/channels/" + url.PathEscape(ch.ChannelID) + "/messages"
}

// call sends one Graph request. A full URL (a nextLink) is followed only
// when it is under the configured Graph root, so the token never goes to
// another host.
func (a *Adapter) call(ctx context.Context, method, pathOrURL string, body any) (int, map[string]any, error) {
	if a.auth == nil {
		return 0, nil, errors.New("teams: no delegated sign-in configured")
	}
	u := pathOrURL
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		u = a.cfg.Base + pathOrURL
	} else if !strings.HasPrefix(u, a.cfg.Base+"/") {
		return 0, nil, errors.New("teams: a next-page link outside the Graph root was not followed")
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
		req, err := http.NewRequest(method, u, rd)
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
		return 0, nil, fmt.Errorf("teams: %s %s: %w", method, strings.SplitN(strings.TrimPrefix(u, a.cfg.Base), "?", 2)[0], err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out)
	return resp.StatusCode, out, nil
}

func graphErr(what string, st int, body map[string]any) error {
	e, _ := body["error"].(map[string]any)
	return fmt.Errorf("teams: %s answered %d %s: %s", what, st, str(e, "code"), oauth.Redact(str(e, "message")))
}

// serviceUser is the signed-in user's object id, read once.
func (a *Adapter) serviceUser(ctx context.Context) (string, error) {
	a.mu.Lock()
	me := a.me
	a.mu.Unlock()
	if me != "" {
		return me, nil
	}
	st, body, err := a.call(ctx, "GET", "/me?$select=id", nil)
	if err != nil {
		return "", err
	}
	if st != 200 || str(body, "id") == "" {
		return "", graphErr("GET /me", st, body)
	}
	a.mu.Lock()
	a.me = str(body, "id")
	a.mu.Unlock()
	return str(body, "id"), nil
}

func content(m map[string]any) string {
	b, _ := m["body"].(map[string]any)
	return str(b, "content")
}

func author(m map[string]any) string {
	f, _ := m["from"].(map[string]any)
	u, _ := f["user"].(map[string]any)
	return str(u, "id")
}

func deleted(m map[string]any) bool {
	v, ok := m["deletedDateTime"]
	return ok && v != nil && v != ""
}

// ours lists the channel's recent root messages carrying our footer and
// posted by our service user.
func (a *Adapter) ours(ctx context.Context, ch Channel, r string) ([]map[string]any, error) {
	me, err := a.serviceUser(ctx)
	if err != nil {
		return nil, err
	}
	next := a.messagesPath(ch) + "?$top=50"
	var out []map[string]any
	for page := 0; page < a.cfg.Pages && next != ""; page++ {
		st, body, err := a.call(ctx, "GET", next, nil)
		if err != nil {
			return nil, err
		}
		if st != 200 {
			return nil, graphErr("list channel messages", st, body)
		}
		list, _ := body["value"].([]any)
		for _, x := range list {
			m, ok := x.(map[string]any)
			if ok && !deleted(m) && strings.Contains(content(m), Marker(r)) && author(m) == me {
				out = append(out, m)
			}
		}
		next = str(body, "@odata.nextLink")
	}
	return out, nil
}

// Find reports the post carrying our reference; two or more are a conflict.
func (a *Adapter) Find(ctx context.Context, in core.Intent) (adapters.Record, bool, error) {
	ch, err := a.channel(in)
	if err != nil {
		return nil, false, err
	}
	msgs, err := a.ours(ctx, ch, ref(in))
	if err != nil {
		return nil, false, err
	}
	switch len(msgs) {
	case 0:
		return nil, false, nil
	case 1:
		return adapters.Record(msgs[0]), true, nil
	}
	return nil, false, fmt.Errorf("teams: %d channel messages carry our reference: %w", len(msgs), adapters.ErrConflict)
}

// Body is the HTML a post sends: the text, escaped, then our footer.
func Body(text, r string) string {
	lines := strings.Split(html.EscapeString(text), "\n")
	return "<p>" + strings.Join(lines, "<br>") + "</p><p><small>" + Marker(r) + "</small></p>"
}

// textPrefix is the start of the text's first line as the body carries it
// (escaped), for a read-back that tolerates Teams re-rendering the HTML.
func textPrefix(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	r := []rune(line)
	if len(r) > 40 {
		r = r[:40]
	}
	return html.EscapeString(string(r))
}

// Send posts the message once.
func (a *Adapter) Send(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	if in.Action != ActPost {
		return adapters.Reply{}, fmt.Errorf("teams: action %q is not served", in.Action)
	}
	ch, err := a.channel(in)
	if err != nil {
		return adapters.Reply{}, err
	}
	msg := map[string]any{"body": map[string]any{"contentType": "html", "content": Body(str(in.Args, "text"), ref(in))}}
	st, body, err := a.call(ctx, "POST", a.messagesPath(ch), msg)
	if err != nil {
		return adapters.Reply{}, err
	}
	if st != 201 && st != 200 {
		return adapters.Reply{Status: st}, graphErr("post channel message", st, body)
	}
	return adapters.Reply{Status: st, ID: str(body, "id"), Body: map[string]any{"id": str(body, "id")}}, nil
}

// ReadBack finds our post, then reads it by its id: attributed when it
// carries our reference, was posted by our service user and holds our text.
func (a *Adapter) ReadBack(ctx context.Context, in core.Intent, _ adapters.Reply) (adapters.Verdict, error) {
	if in.Action != ActPost {
		return adapters.Verdict{}, fmt.Errorf("teams: action %q is not served", in.Action)
	}
	ch, err := a.channel(in)
	if err != nil {
		return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
	}
	msgs, err := a.ours(ctx, ch, ref(in))
	if err != nil {
		return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
	}
	switch len(msgs) {
	case 0:
		return adapters.Verdict{State: adapters.StateNotApplied, Note: "no channel message carries our reference (the list can lag the post)"}, nil
	case 1:
	default:
		return adapters.Verdict{State: adapters.StateUnknown, Note: fmt.Sprintf("%d channel messages carry our reference", len(msgs))}, nil
	}
	id := str(msgs[0], "id")
	st, m, err := a.call(ctx, "GET", a.messagesPath(ch)+"/"+url.PathEscape(id), nil)
	if err != nil {
		return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
	}
	if st != 200 {
		return adapters.Verdict{State: adapters.StateUnknown, Note: graphErr("get channel message", st, m).Error()}, nil
	}
	me, _ := a.serviceUser(ctx)
	switch {
	case deleted(m):
		return adapters.Verdict{State: adapters.StateNotApplied, ExternalRef: id, Note: "our channel message was deleted in Teams"}, nil
	case author(m) != me || !strings.Contains(content(m), Marker(ref(in))):
		return adapters.Verdict{State: adapters.StateUnknown, ExternalRef: id, Note: "the message read by id no longer carries our reference or author"}, nil
	case !strings.Contains(content(m), textPrefix(str(in.Args, "text"))):
		return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: id,
			Note: "our channel message stands, but its text was edited in Teams (the target wins for its own text)"}, nil
	}
	return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: id,
		Note: "the channel message read by id carries our reference and was posted by our service user"}, nil
}

// Health reports the delegated sign-in and the channel map; it makes no
// Graph call.
func (a *Adapter) Health(context.Context) adapters.Health {
	h := adapters.Health{Mode: a.contract.Mode, CheckedAt: time.Now().UTC()}
	if a.auth == nil {
		h.Detail = "no delegated sign-in configured (run cfoil auth m365; " + strings.Join(a.contract.Env, ", ") + ")"
		return h
	}
	h.OK, h.Detail = a.auth.Health()
	if len(a.cfg.Channels) == 0 {
		h.OK = false
		h.Detail += "; no channel is mapped: every post is refused"
	}
	return h
}
