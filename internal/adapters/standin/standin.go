// Package standin is the adapter for Counterfoil's own mock server. It carries
// the protocol the kernel spoke before adapters existed: a POST with
// Idempotency-Key and X-Client-Ref headers, then a read-back by client_ref.
package standin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
)

const (
	readBackTries  = 3
	readBackGap    = 150 * time.Millisecond
	defaultTimeout = 1500 * time.Millisecond // matches the kernel's default dispatch timeout
)

// Adapter talks to the mock server at baseURL.
type Adapter struct {
	base     string
	contract adapters.Contract
	client   *http.Client
}

var _ adapters.Adapter = (*Adapter)(nil)

// New builds the adapter. A nil httpClient gets a client with a short timeout.
func New(baseURL string, c adapters.Contract, httpClient *http.Client) *Adapter {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	return &Adapter{base: strings.TrimRight(baseURL, "/"), contract: c, client: httpClient}
}

func (a *Adapter) Name() string                { return a.contract.Adapter }
func (a *Adapter) Contract() adapters.Contract { return a.contract }

func (a *Adapter) params(action string) (map[string]string, error) {
	s, ok := a.contract.Spec(action)
	if !ok {
		return nil, fmt.Errorf("standin: action %q is not in the contract", action)
	}
	return s.Params, nil
}

// Send POSTs the arguments once. Transport failures are returned as errors;
// any HTTP status comes back in the Reply.
func (a *Adapter) Send(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	p, err := a.params(in.Action)
	if err != nil {
		return adapters.Reply{}, err
	}
	body, _ := json.Marshal(in.Args)
	req, err := http.NewRequestWithContext(ctx, "POST", a.base+p["path"], bytes.NewReader(body))
	if err != nil {
		return adapters.Reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", in.Key)
	req.Header.Set("X-Client-Ref", core.Short(in.Key))
	resp, err := a.client.Do(req)
	if err != nil {
		return adapters.Reply{}, err
	}
	var rb map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rb)
	resp.Body.Close()
	return adapters.Reply{Status: resp.StatusCode, ID: str(rb, "id"), Body: rb}, nil
}

// lookup lists the target's records carrying our reference, retrying on
// transport or decode errors.
func (a *Adapter) lookup(ctx context.Context, in core.Intent) ([]map[string]any, error) {
	return a.lookupRef(ctx, in.Action, core.Short(in.Key))
}

// List returns the records carrying ref (all records when ref is "").
func (a *Adapter) List(ctx context.Context, action, ref string) ([]adapters.Record, error) {
	recs, err := a.lookupRef(ctx, action, ref)
	if err != nil {
		return nil, err
	}
	out := make([]adapters.Record, len(recs))
	for i, r := range recs {
		out[i] = r
	}
	return out, nil
}

func (a *Adapter) lookupRef(ctx context.Context, action, ref string) ([]map[string]any, error) {
	p, err := a.params(action)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/%s?client_ref=%s", a.base, p["collection"], url.QueryEscape(ref))
	var lastErr string
	for try := 0; try < readBackTries; try++ {
		if try > 0 {
			select {
			case <-time.After(readBackGap):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			return nil, err
		}
		resp, err := a.client.Do(req)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		var recs []map[string]any
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&recs)
		resp.Body.Close()
		if err != nil {
			lastErr = "read-back decode: " + err.Error()
			continue
		}
		return recs, nil
	}
	return nil, fmt.Errorf("%s", lastErr)
}

// Find reports the single record carrying our reference. Zero or several
// records mean "not found".
func (a *Adapter) Find(ctx context.Context, in core.Intent) (adapters.Record, bool, error) {
	recs, err := a.lookup(ctx, in)
	if err != nil {
		return nil, false, err
	}
	if len(recs) == 1 {
		return adapters.Record(recs[0]), true, nil
	}
	return nil, false, nil
}

// ReadBack asks the target what stands, by our client reference, and grades
// the evidence. A reply that merely said OK is not consulted.
func (a *Adapter) ReadBack(ctx context.Context, in core.Intent, _ adapters.Reply) (adapters.Verdict, error) {
	if _, err := a.params(in.Action); err != nil {
		return adapters.Verdict{}, err
	}
	recs, err := a.lookup(ctx, in)
	if err != nil {
		return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
	}
	if len(recs) == 1 && fieldsMatch(recs[0], in.Args) {
		return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed,
			ExternalRef: str(recs[0], "id"),
			Note:        "the target's record carries our reference and the bound fields match"}, nil
	}
	if len(recs) > 1 {
		return adapters.Verdict{State: adapters.StateUnknown,
			Note: fmt.Sprintf("read-back by our reference found %d records", len(recs))}, nil
	}
	if ev, id, ok := a.probe(ctx, in); ok {
		return adapters.Verdict{State: adapters.StateApplied, Evidence: ev, ExternalRef: id,
			Note: "the record exists but cannot be tied to our request (observed, not attributed)"}, nil
	}
	return adapters.Verdict{State: adapters.StateNotApplied,
		Note: "the target's own records hold nothing for our reference"}, nil
}

// probe checks state-style targets (directory, cards) where the end state can
// exist without our reference on it. The record's probe_key field (default
// status) must hold probe_status; probe_ref_key (default last_action_ref)
// carrying our reference makes it attributed; with probe_attributed_only it
// is the only thing that counts. Any failure means "not found".
func (a *Adapter) probe(ctx context.Context, in core.Intent) (string, string, bool) {
	p, _ := a.params(in.Action) // ReadBack has already validated the action
	if p["probe"] == "" {
		return "", "", false
	}
	path := strings.ReplaceAll(p["probe"], "{field}", url.PathEscape(str(in.Args, p["probe_field"])))
	req, err := http.NewRequestWithContext(ctx, "GET", a.base+path, nil)
	if err != nil {
		return "", "", false
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return "", "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", "", false
	}
	var rec map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rec); err != nil {
		return "", "", false
	}
	stateKey, refKey := p["probe_key"], p["probe_ref_key"]
	if stateKey == "" {
		stateKey = "status"
	}
	if refKey == "" {
		refKey = "last_action_ref"
	}
	if str(rec, stateKey) != p["probe_status"] {
		return "", "", false
	}
	if str(rec, refKey) == core.Short(in.Key) {
		return core.EvAttributed, str(rec, "id"), true
	}
	if p["probe_attributed_only"] == "true" {
		// The end state alone may be left over from an earlier request
		// (a rehire's previous exit): only our own reference counts.
		return "", "", false
	}
	return core.EvObserved, str(rec, "id"), true
}

// Health pings /healthz; it is OK only on a 200.
func (a *Adapter) Health(ctx context.Context) adapters.Health {
	h := adapters.Health{Mode: a.contract.Mode, CheckedAt: time.Now().UTC()}
	req, err := http.NewRequestWithContext(ctx, "GET", a.base+"/healthz", nil)
	if err != nil {
		h.Detail = err.Error()
		return h
	}
	resp, err := a.client.Do(req)
	if err != nil {
		h.Detail = err.Error()
		return h
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	h.OK = resp.StatusCode == 200
	if !h.OK {
		h.Detail = fmt.Sprintf("healthz returned %d", resp.StatusCode)
	}
	return h
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func fieldsMatch(rec map[string]any, args map[string]any) bool {
	for k, want := range args {
		if k == "status" {
			continue
		}
		got, ok := rec[k]
		if !ok {
			continue // the target may not echo every field
		}
		wb, _ := json.Marshal(want)
		gb, _ := json.Marshal(got)
		if string(wb) != string(gb) {
			return false
		}
	}
	return true
}
