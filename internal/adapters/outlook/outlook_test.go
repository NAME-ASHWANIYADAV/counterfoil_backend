package outlook

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth/oauthtest"
	"counterfoil/internal/core"
)

// fakeMail mimics Graph's sendMail (202, no body; the message is saved to
// Sent Items) and the documented Sent Items filter on a string
// single-value extended property, with $expand of that property. Sent
// Items can lag behind the send.
type fakeMail struct {
	*httptest.Server
	mu    sync.Mutex
	tok   *oauthtest.Server
	sent  []map[string]any
	lag   int // listings that miss a new message
	miss  map[int]int
	sends int
	drop  bool // accept the send (202) and store nothing
}

var valueRe = regexp.MustCompile(`ep/id eq '([^']*)' and ep/value eq '([^']*)'`)

func newFakeMail(t *testing.T) *fakeMail {
	f := &fakeMail{tok: oauthtest.New(t), miss: map[int]int{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+f.tok.Current() {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken","message":"Access token has expired or is not yet valid."}}`))
			return
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/v1.0/users/hr-bot@cfoil.example/sendMail":
			f.sends++
			var body struct {
				Message map[string]any `json:"message"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if !f.drop {
				body.Message["id"] = "msg-" + string(rune('0'+len(f.sent)))
				f.miss[len(f.sent)] = f.lag
				f.sent = append(f.sent, body.Message)
			}
			w.WriteHeader(202)
		case r.Method == "GET" && r.URL.Path == "/v1.0/users/hr-bot@cfoil.example/mailFolders/SentItems/messages":
			m := valueRe.FindStringSubmatch(r.URL.Query().Get("$filter"))
			if m == nil || !strings.Contains(r.URL.Query().Get("$expand"), "singleValueExtendedProperties") {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":{"code":"BadRequest","message":"bad filter"}}`))
				return
			}
			var out []any
			for i, msg := range f.sent {
				props, _ := msg["singleValueExtendedProperties"].([]any)
				hit := false
				for _, p := range props {
					pm := p.(map[string]any)
					if pm["id"] == m[1] && strings.EqualFold(pm["value"].(string), m[2]) {
						hit = true
					}
				}
				if !hit {
					continue
				}
				if f.miss[i] > 0 {
					f.miss[i]--
					continue
				}
				out = append(out, msg)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"value": out})
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":{"code":"ErrorItemNotFound","message":"not found"}}`))
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func contract(t *testing.T) adapters.Contract {
	c, err := adapters.LoadContract(filepath.Join("..", "..", "..", "integrations", "contracts.real", "outlook.json"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func allow(addr string) bool { return addr == "team@cfoil.example" }

func newAdapter(t *testing.T, f *fakeMail) *Adapter {
	a, err := New(Config{Base: f.URL + "/v1.0", Mailbox: "hr-bot@cfoil.example", Allowed: allow}, contract(t), f.tok.Manager(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func mailIntent(key, to string) core.Intent {
	return core.Intent{Key: key, Action: ActSend, Args: map[string]any{"employee_id": "71002", "type": "joining_formalities",
		"name": "Asha Verma", "email": to, "due": "2026-12-20", "subject": "Welcome", "body": "Hello Asha", "template_version": "welcome@3"}}
}

var ctx = context.Background()

func TestSendCarriesRefAndIsFoundInSentItems(t *testing.T) {
	f := newFakeMail(t)
	a := newAdapter(t, f)
	in := mailIntent("k-mail-aaaaaaaaaaaa1", "team@cfoil.example")
	if _, found, err := a.Find(ctx, in); err != nil || found {
		t.Fatalf("find before: %v %v", found, err)
	}
	r, err := a.Send(ctx, in)
	if err != nil || r.Status != 202 {
		t.Fatalf("send %+v %v", r, err)
	}
	msg := f.sent[0]
	if msg["subject"] != "Welcome" || !strings.Contains(msg["body"].(map[string]any)["content"].(string), "Hello Asha") {
		t.Fatalf("message %v", msg)
	}
	props, _ := json.Marshal(msg["singleValueExtendedProperties"])
	if !strings.Contains(string(props), core.Short(in.Key)) || !strings.Contains(string(props), "welcome@3") {
		t.Fatalf("extended properties %s", props)
	}
	v, _ := a.ReadBack(ctx, in, r)
	if v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Fatalf("read-back %+v", v)
	}
	if _, found, err := a.Find(ctx, in); err != nil || !found {
		t.Fatalf("find after: %v %v", found, err)
	}
}

// Second line of O2: a recipient off the allowlist (or not one plain
// address) is refused by the adapter itself; nothing is sent.
func TestNotAllowlistedRefused(t *testing.T) {
	f := newFakeMail(t)
	a := newAdapter(t, f)
	for _, to := range []string{"asha.personal@gmail.example", "Team <team@cfoil.example>", "team@cfoil.example, x@evil.example", ""} {
		if _, err := a.Send(ctx, mailIntent("k-mail-aaaaaaaaaaaa2", to)); !errors.Is(err, ErrNotAllowlisted) {
			t.Fatalf("%q: %v", to, err)
		}
	}
	b, _ := New(Config{Base: f.URL + "/v1.0", Mailbox: "hr-bot@cfoil.example"}, contract(t), f.tok.Manager(), nil)
	if _, err := b.Send(ctx, mailIntent("k-mail-aaaaaaaaaaaa3", "team@cfoil.example")); !errors.Is(err, ErrNotAllowlisted) {
		t.Fatalf("no allowlist: %v", err)
	}
	if f.sends != 0 {
		t.Fatalf("sends = %d", f.sends)
	}
}

// I5 and I6: a 202 with nothing in Sent Items is not applied (the kernel
// waits out the declared lag); a lagging Sent Items is found later.
func TestAcceptedButNotStoredAndLag(t *testing.T) {
	f := newFakeMail(t)
	f.drop = true
	a := newAdapter(t, f)
	in := mailIntent("k-mail-aaaaaaaaaaaa4", "team@cfoil.example")
	r, _ := a.Send(ctx, in)
	if v, _ := a.ReadBack(ctx, in, r); v.State != adapters.StateNotApplied {
		t.Fatalf("dropped: %+v", v)
	}
	f.drop, f.lag = false, 1
	in2 := mailIntent("k-mail-aaaaaaaaaaaa5", "team@cfoil.example")
	r, _ = a.Send(ctx, in2)
	if v, _ := a.ReadBack(ctx, in2, r); v.State != adapters.StateNotApplied {
		t.Fatalf("lagging first read: %+v", v)
	}
	if v, _ := a.ReadBack(ctx, in2, r); v.State != adapters.StateApplied {
		t.Fatalf("lagging second read: %+v", v)
	}
}

// I7: two sent messages carry our reference: unknown, and Find refuses.
func TestTwoMessagesWithOurRef(t *testing.T) {
	f := newFakeMail(t)
	a := newAdapter(t, f)
	in := mailIntent("k-mail-aaaaaaaaaaaa6", "team@cfoil.example")
	_, _ = a.Send(ctx, in)
	_, _ = a.Send(ctx, in)
	if _, _, err := a.Find(ctx, in); !errors.Is(err, adapters.ErrConflict) {
		t.Fatalf("find: %v", err)
	}
	if v, _ := a.ReadBack(ctx, in, adapters.Reply{}); v.State != adapters.StateUnknown {
		t.Fatalf("read-back: %+v", v)
	}
}

func TestRevokedGrantHealthRed(t *testing.T) {
	f := newFakeMail(t)
	f.tok.Fail("invalid_grant")
	a := newAdapter(t, f)
	if _, err := a.Send(ctx, mailIntent("k-mail-aaaaaaaaaaaa7", "team@cfoil.example")); err == nil {
		t.Fatal("sent")
	}
	if h := a.Health(ctx); h.OK || h.Mode != adapters.ModeReal {
		t.Fatalf("health %+v", h)
	}
}
