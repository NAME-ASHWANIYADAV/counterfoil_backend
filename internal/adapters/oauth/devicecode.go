package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DeviceCodeFlow is the Microsoft identity platform's device authorization
// grant (RFC 8628) as Microsoft documents it: POST {base}/{tenant}/oauth2/
// v2.0/devicecode with client_id and scope, show the user the message
// (verification URL and user code), then poll POST .../token with
// grant_type urn:ietf:params:oauth:grant-type:device_code, client_id and
// device_code every interval seconds. authorization_pending means poll
// again; slow_down means wait five seconds longer (RFC 8628 §3.5);
// authorization_declined, bad_verification_code and expired_token stop.
// A public client sends no secret. The scope must include offline_access
// for a refresh token to be issued.
type DeviceCodeFlow struct {
	LoginBase string // https://login.microsoftonline.com
	Tenant    string
	ClientID  string
	Scope     string
	Client    *http.Client
	// Show receives the sign-in instructions for the person (never a token).
	Show func(message string)
	// Sleep waits between polls (time.Sleep when nil; tests shorten it).
	Sleep func(time.Duration)
}

// ErrDeviceCodeStopped is wrapped when the sign-in was declined, expired
// or not recognised: a person must start again.
var ErrDeviceCodeStopped = errors.New("the device code sign-in stopped")

// Run signs the person in and returns the refresh token. The token is
// returned to the caller only; it never appears in an error or in Show.
func (f DeviceCodeFlow) Run(ctx context.Context) (string, error) {
	hc := f.Client
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	sleep := f.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	base := strings.TrimRight(f.LoginBase, "/") + "/" + url.PathEscape(f.Tenant) + "/oauth2/v2.0"
	var dc struct {
		DeviceCode string          `json:"device_code"`
		UserCode   string          `json:"user_code"`
		URI        string          `json:"verification_uri"`
		ExpiresIn  json.RawMessage `json:"expires_in"`
		Interval   json.RawMessage `json:"interval"`
		Message    string          `json:"message"`
		Error      string          `json:"error"`
		Desc       string          `json:"error_description"`
	}
	st, err := postForm(ctx, hc, base+"/devicecode", url.Values{"client_id": {f.ClientID}, "scope": {f.Scope}}, &dc)
	if err != nil {
		return "", err
	}
	if st != 200 || dc.DeviceCode == "" {
		return "", fmt.Errorf("oauth: device code request answered %d %s: %s", st, dc.Error, Redact(firstLine(dc.Desc)))
	}
	msg := dc.Message
	if msg == "" {
		msg = fmt.Sprintf("To sign in, open %s and enter the code %s", dc.URI, dc.UserCode)
	}
	if f.Show != nil {
		f.Show(msg)
	}
	interval := time.Duration(num(dc.Interval, 5)) * time.Second
	deadline := time.Now().Add(time.Duration(num(dc.ExpiresIn, 900)) * time.Second)
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
		"client_id": {f.ClientID}, "device_code": {dc.DeviceCode}}
	for {
		if time.Now().After(deadline) {
			return "", fmt.Errorf("oauth: %w: the code expired before the sign-in finished", ErrDeviceCodeStopped)
		}
		sleep(interval)
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var tr struct {
			RefreshToken string `json:"refresh_token"`
			AccessToken  string `json:"access_token"`
			Error        string `json:"error"`
			Desc         string `json:"error_description"`
		}
		st, err := postForm(ctx, hc, base+"/token", form, &tr)
		if err != nil {
			return "", err
		}
		switch {
		case st == 200 && tr.RefreshToken != "":
			return tr.RefreshToken, nil
		case st == 200:
			return "", errors.New("oauth: signed in, but no refresh token was issued: the scope must include offline_access")
		case tr.Error == "authorization_pending":
			continue
		case tr.Error == "slow_down":
			interval += 5 * time.Second
			continue
		case tr.Error == "authorization_declined", tr.Error == "expired_token", tr.Error == "bad_verification_code":
			return "", fmt.Errorf("oauth: %w: %s", ErrDeviceCodeStopped, tr.Error)
		default:
			return "", fmt.Errorf("oauth: token endpoint answered %d %s: %s", st, tr.Error, Redact(firstLine(tr.Desc)))
		}
	}
}

func postForm(ctx context.Context, hc *http.Client, u string, form url.Values, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", u, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, errors.New("oauth: bad sign-in URL")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return 0, errors.New("oauth: sign-in request: " + Redact(err.Error()))
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
	return resp.StatusCode, nil
}

func num(raw json.RawMessage, def int) int {
	n, err := strconv.Atoi(strings.Trim(string(raw), `"`))
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
