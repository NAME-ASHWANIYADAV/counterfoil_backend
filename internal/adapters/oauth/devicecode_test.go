package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// deviceServer mimics the documented devicecode and token endpoints: the
// token endpoint answers each entry of answers in turn.
func deviceServer(t *testing.T, answers []map[string]any) (*httptest.Server, *[]string) {
	var mu sync.Mutex
	var grants []string
	i := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/tenant-1/oauth2/v2.0/devicecode"):
			if r.PostForm.Get("client_id") != "public-app" || !strings.Contains(r.PostForm.Get("scope"), "offline_access") {
				w.WriteHeader(400)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_request"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "dev-code-1", "user_code": "ABCD-EFGH",
				"verification_uri": "https://microsoft.com/devicelogin", "expires_in": 900, "interval": 1,
				"message": "To sign in, use a web browser to open https://microsoft.com/devicelogin and enter the code ABCD-EFGH"})
		case strings.HasSuffix(r.URL.Path, "/tenant-1/oauth2/v2.0/token"):
			mu.Lock()
			defer mu.Unlock()
			grants = append(grants, r.PostForm.Get("grant_type")+"|"+r.PostForm.Get("device_code")+"|"+r.PostForm.Get("client_secret"))
			a := answers[min(i, len(answers)-1)]
			i++
			if _, isErr := a["error"]; isErr {
				w.WriteHeader(400)
			}
			_ = json.NewEncoder(w).Encode(a)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &grants
}

func flow(srv *httptest.Server, shown *[]string, slept *[]time.Duration) DeviceCodeFlow {
	return DeviceCodeFlow{LoginBase: srv.URL, Tenant: "tenant-1", ClientID: "public-app",
		Scope: "offline_access ChannelMessage.Send", Show: func(m string) { *shown = append(*shown, m) },
		Sleep: func(d time.Duration) { *slept = append(*slept, d) }}
}

func TestDeviceCodePollsUntilSignedIn(t *testing.T) {
	srv, grants := deviceServer(t, []map[string]any{
		{"error": "authorization_pending"},
		{"error": "slow_down"},
		{"token_type": "Bearer", "access_token": "at-secret", "refresh_token": "rt-secret", "expires_in": 3599},
	})
	var shown []string
	var slept []time.Duration
	rt, err := flow(srv, &shown, &slept).Run(context.Background())
	if err != nil || rt != "rt-secret" {
		t.Fatalf("rt = %q, err = %v", rt, err)
	}
	if len(shown) != 1 || !strings.Contains(shown[0], "ABCD-EFGH") || strings.Contains(shown[0], "secret") {
		t.Fatalf("shown = %v", shown)
	}
	// interval 1 s, then 1 s, then 6 s after slow_down.
	if len(slept) != 3 || slept[0] != time.Second || slept[2] != 6*time.Second {
		t.Fatalf("waits = %v", slept)
	}
	for _, g := range *grants {
		if g != "urn:ietf:params:oauth:grant-type:device_code|dev-code-1|" {
			t.Fatalf("token request %q: want the device_code grant, no client secret", g)
		}
	}
}

func TestDeviceCodeStopsWhenDeclinedOrExpired(t *testing.T) {
	for _, code := range []string{"authorization_declined", "expired_token", "bad_verification_code"} {
		srv, _ := deviceServer(t, []map[string]any{{"error": code, "error_description": "AADSTS: stopped"}})
		var shown []string
		var slept []time.Duration
		_, err := flow(srv, &shown, &slept).Run(context.Background())
		if !errors.Is(err, ErrDeviceCodeStopped) {
			t.Fatalf("%s: err = %v", code, err)
		}
	}
}

func TestDeviceCodeWithoutOfflineAccessIsRefused(t *testing.T) {
	srv, _ := deviceServer(t, []map[string]any{{"access_token": "at-secret", "expires_in": 3599}})
	var shown []string
	var slept []time.Duration
	_, err := flow(srv, &shown, &slept).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "offline_access") || strings.Contains(err.Error(), "at-secret") {
		t.Fatalf("err = %v", err)
	}
}
