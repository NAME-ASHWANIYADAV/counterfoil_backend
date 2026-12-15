package teams

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/adapters/oauth/oauthtest"
	"counterfoil/internal/core"
)

const (
	teamID = "fbe2bf47-16c8-47cf-b4a5-4b9b187c508b"
	chanID = "19:4a95f7d8db4c4e7fae857bcebe0623e6@thread.tacv2"
	meID   = "8ea0e38b-efb3-4757-924a-5f94061cf8c2"
)

// fakeGraph mimics the documented channel message endpoints: POST answers
// 201 with the chatMessage, the list is newest first in pages of $top
// with @odata.nextLink, and GET by id reads one; /me names the user.
type fakeGraph struct {
	*httptest.Server
	mu       sync.Mutex
	tok      *oauthtest.Server
	msgs     []map[string]any
	posts    int
	lag      int // lists that miss the newest message
	drop     bool
	throttle int // POSTs answered 429
	nextOut  string
}

func newFakeGraph(t *testing.T) *fakeGraph {
	g := &fakeGraph{tok: oauthtest.New(t)}
	base := "/v1.0/teams/" + teamID + "/channels/" + chanID + "/messages"
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+g.tok.Current() {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken","message":"Access token has expired."}}`))
			return
		}
		p := r.URL.EscapedPath()
		p, _ = urlUnescape(p)
		switch {
		case r.Method == "GET" && p == "/v1.0/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": meID})
		case r.Method == "POST" && p == base:
			g.posts++
			if g.throttle > 0 {
				g.throttle--
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(429)
				_, _ = w.Write([]byte(`{"error":{"code":"TooManyRequests","message":"throttled"}}`))
				return
			}
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			m["id"] = fmt.Sprintf("16169900%05d", len(g.msgs))
			m["from"] = map[string]any{"user": map[string]any{"id": meID, "displayName": "HR Bot"}}
			m["deletedDateTime"] = nil
			if !g.drop {
				g.msgs = append(g.msgs, m)
			}
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(m)
		case r.Method == "GET" && p == base:
			top := 20
			fmt.Sscan(r.URL.Query().Get("$top"), &top)
			skip := 0
			fmt.Sscan(r.URL.Query().Get("$skiptoken"), &skip)
			var all []any
			n := len(g.msgs)
			if g.lag > 0 {
				g.lag--
				n--
			}
			for i := n - 1; i >= 0; i-- { // newest first
				all = append(all, g.msgs[i])
			}
			out := map[string]any{}
			end := min(skip+top, len(all))
			if skip < len(all) {
				out["value"] = all[skip:end]
			} else {
				out["value"] = []any{}
			}
			if end < len(all) {
				out["@odata.nextLink"] = fmt.Sprintf("%s%s?$top=%d&$skiptoken=%d", g.URL, r.URL.Path, top, end)
			}
			if g.nextOut != "" {
				out["@odata.nextLink"] = g.nextOut
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == "GET" && strings.HasPrefix(p, base+"/"):
			id := strings.TrimPrefix(p, base+"/")
			for _, m := range g.msgs {
				if m["id"] == id {
					_ = json.NewEncoder(w).Encode(m)
					return
				}
			}
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":{"code":"NotFound","message":"no message"}}`))
		default:
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"code":"BadRequest","message":"unexpected ` + r.Method + ` ` + p + `"}}`))
		}
	}))
	t.Cleanup(g.Close)
	return g
}

func urlUnescape(p string) (string, error) {
	return strings.NewReplacer("%3A", ":", "%3a", ":", "%40", "@").Replace(p), nil
}

func contract(t *testing.T) adapters.Contract {
	c, err := adapters.LoadContract(filepath.Join("..", "..", "..", "integrations", "contracts.real", "teams.json"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newAdapter(t *testing.T, g *fakeGraph) *Adapter {
	ad, err := New(Config{Base: g.URL + "/v1.0", Channels: map[string]Channel{"celebrations": {teamID, chanID}}},
		contract(t), g.tok.Manager(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return ad
}

func post(day string) core.Intent {
	args := map[string]any{"channel": "celebrations", "date": day, "text": "Today: 2 birthdays & 1 work anniversary <3"}
	return core.Intent{Key: core.IntentKey("MS-DIGEST-"+day, "post", ActPost, args), Action: ActPost, Args: args}
}

var ctx = context.Background()

func TestPostFindAndReadBack(t *testing.T) {
	g := newFakeGraph(t)
	ad := newAdapter(t, g)
	in := post("2026-12-16")
	if _, found, err := ad.Find(ctx, in); err != nil || found {
		t.Fatalf("find before post: found=%v err=%v", found, err)
	}
	rep, err := ad.Send(ctx, in)
	if err != nil || rep.Status != 201 || rep.ID == "" {
		t.Fatalf("send: %+v %v", rep, err)
	}
	body := g.msgs[0]["body"].(map[string]any)
	if body["contentType"] != "html" || !strings.Contains(body["content"].(string), Marker(core.Short(in.Key))) ||
		!strings.Contains(body["content"].(string), "&amp; 1 work anniversary &lt;3") {
		t.Fatalf("posted body = %v", body)
	}
	v, err := ad.ReadBack(ctx, in, adapters.Reply{})
	if err != nil || v.State != adapters.StateApplied || v.Evidence != core.EvAttributed || v.ExternalRef != rep.ID {
		t.Fatalf("readback = %+v %v", v, err)
	}
	if _, found, _ := ad.Find(ctx, in); !found {
		t.Fatal("Find after the post did not find it: a retry would post twice")
	}
}

// Find reads past the first page, and a message carrying our footer but
// posted by someone else is not ours.
func TestFindPagesAndIgnoresOtherAuthors(t *testing.T) {
	g := newFakeGraph(t)
	ad := newAdapter(t, g)
	in := post("2026-12-17")
	if _, err := ad.Send(ctx, in); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 70; i++ { // push ours to the second page
		g.msgs = append(g.msgs, map[string]any{"id": fmt.Sprint("x", i), "from": map[string]any{"user": map[string]any{"id": "someone"}},
			"body": map[string]any{"content": "chat " + Marker(core.Short(in.Key))}})
	}
	rec, found, err := ad.Find(ctx, in)
	if err != nil || !found || rec["id"] != "1616990000000" {
		t.Fatalf("find = %v %v %v", rec, found, err)
	}
}

func TestTwoPostsCarryingOurRefAreAConflict(t *testing.T) {
	g := newFakeGraph(t)
	ad := newAdapter(t, g)
	in := post("2026-12-18")
	_, _ = ad.Send(ctx, in)
	_, _ = ad.Send(ctx, in)
	if _, _, err := ad.Find(ctx, in); !errors.Is(err, adapters.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if v, _ := ad.ReadBack(ctx, in, adapters.Reply{}); v.State != adapters.StateUnknown {
		t.Fatalf("readback = %+v, want unknown (I7)", v)
	}
}

// I5: a 201 with nothing stored reads back as not applied; I6: the list
// lag is a not-applied the kernel re-reads within lag_seconds.
func TestDroppedPostReadsBackNotApplied(t *testing.T) {
	g := newFakeGraph(t)
	g.drop = true
	ad := newAdapter(t, g)
	in := post("2026-12-19")
	if _, err := ad.Send(ctx, in); err != nil {
		t.Fatal(err)
	}
	if v, _ := ad.ReadBack(ctx, in, adapters.Reply{}); v.State != adapters.StateNotApplied {
		t.Fatalf("readback = %+v", v)
	}
	if s, _ := ad.Contract().Spec(ActPost); s.LagSeconds <= 0 {
		t.Fatal("the contract declares no lag for the channel list")
	}
}

// A deleted post (a person removed it) is not applied; the target wins.
func TestDeletedPostIsNotApplied(t *testing.T) {
	g := newFakeGraph(t)
	ad := newAdapter(t, g)
	in := post("2026-12-20")
	_, _ = ad.Send(ctx, in)
	v1, _ := ad.ReadBack(ctx, in, adapters.Reply{})
	g.msgs[0]["deletedDateTime"] = "2026-12-20T10:00:00Z"
	v, _ := ad.ReadBack(ctx, in, adapters.Reply{})
	if v1.State != adapters.StateApplied || v.State != adapters.StateNotApplied {
		t.Fatalf("before %+v, after delete %+v", v1, v)
	}
}

func TestUnmappedChannelSendsNothing(t *testing.T) {
	g := newFakeGraph(t)
	ad := newAdapter(t, g)
	in := post("2026-12-21")
	in.Args["channel"] = "general"
	if _, err := ad.Send(ctx, in); !errors.Is(err, ErrUnknownChannel) || g.posts != 0 {
		t.Fatalf("err = %v, posts = %d", err, g.posts)
	}
}

// I3: a 429 comes back as RateLimited with the target's Retry-After, for
// the kernel to queue; I1: an expired token is refreshed once.
func TestThrottleAndExpiredToken(t *testing.T) {
	g := newFakeGraph(t)
	g.throttle = 1
	ad := newAdapter(t, g)
	in := post("2026-12-22")
	_, err := ad.Send(ctx, in)
	var rl *oauth.RateLimited
	if !errors.As(err, &rl) || rl.RetryAfter.Seconds() != 30 {
		t.Fatalf("err = %v, want RateLimited after 30 s", err)
	}
	// The token server issues a newer token: ours now gets a 401.
	if resp, err := http.PostForm(g.tok.URL, nil); err == nil {
		resp.Body.Close()
	}
	calls := g.tok.Calls
	if _, err := ad.Send(ctx, in); err != nil {
		t.Fatalf("send after the token expired: %v", err)
	}
	if g.tok.Calls != calls+1 {
		t.Fatalf("token requests = %d, want one refresh", g.tok.Calls-calls)
	}
}

// I2: a refused delegated grant turns health red and nothing is sent.
func TestRevokedSignInTurnsHealthRed(t *testing.T) {
	g := newFakeGraph(t)
	ad := newAdapter(t, g)
	g.tok.Fail("invalid_grant")
	if _, err := ad.Send(ctx, post("2026-12-23")); !errors.Is(err, oauth.ErrGrantRevoked) {
		t.Fatalf("err = %v", err)
	}
	if h := ad.Health(ctx); h.OK || h.Mode != adapters.ModeReal {
		t.Fatalf("health = %+v", h)
	}
	if g.posts != 0 {
		t.Fatalf("posts = %d", g.posts)
	}
}

// A next-page link to another host is not followed: the token stays home.
func TestNextLinkOffGraphIsNotFollowed(t *testing.T) {
	g := newFakeGraph(t)
	ad := newAdapter(t, g)
	g.nextOut = "https://evil.example/steal"
	if _, _, err := ad.Find(ctx, post("2026-12-24")); err == nil || !strings.Contains(err.Error(), "outside the Graph root") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseChannels(t *testing.T) {
	m, err := ParseChannels("celebrations=" + teamID + "/" + chanID + ", hr=t2/c2")
	if err != nil || m["celebrations"].ChannelID != chanID || m["hr"].TeamID != "t2" {
		t.Fatalf("%v %v", m, err)
	}
	if _, err := ParseChannels("broken"); err == nil {
		t.Fatal("a broken entry was accepted")
	}
}
