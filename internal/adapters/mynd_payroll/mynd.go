// Package mynd_payroll is the payroll adapter for MYND (spec D-10), in
// stand-in mode only. MYND publishes no API documentation, so nothing here
// is MYND's: the F&F input and status shape is ours, served by the stand-in
// in internal/mocksrv, and every receipt carries the contract's "standin"
// mode. A real binding needs MYND's API or file spec, shared through TBO.
//
// payroll.stage submits the F&F input carrying our reference; MYND refuses
// a second input with the same reference, and Find looks for it before any
// submit. payroll.release releases that input under its own reference
// (still behind the RSV-6 mandate, which the kernel's gate checks). The
// status by reference (Received, Processed, Paid or Rejected, with MYND's
// statement number) is read through Get.
package mynd_payroll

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

// Actions this adapter serves.
const (
	ActStage   = "payroll.stage"
	ActRelease = "payroll.release"
)

// Adapter talks to a MYND-shaped F&F input API.
type Adapter struct {
	base     string // up to and including /mynd/v1
	contract adapters.Contract
	client   *http.Client
}

var (
	_ adapters.Adapter = (*Adapter)(nil)
	_ adapters.Getter  = (*Adapter)(nil)
)

// New builds the adapter. base is the API root (for the stand-in, the mock
// server followed by /mynd/v1).
func New(base string, c adapters.Contract, client *http.Client) *Adapter {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &Adapter{base: strings.TrimRight(base, "/"), contract: c, client: client}
}

func (a *Adapter) Name() string                { return a.contract.Adapter }
func (a *Adapter) Contract() adapters.Contract { return a.contract }

func (a *Adapter) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, err
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// byRef lists the inputs carrying ref.
func (a *Adapter) byRef(ctx context.Context, ref string) ([]adapters.Record, error) {
	code, b, err := a.do(ctx, "GET", "/ff-inputs?ref="+url.QueryEscape(ref), nil)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("mynd stand-in: list by ref returned %d", code)
	}
	var recs []adapters.Record
	if err := json.Unmarshal(b, &recs); err != nil {
		return nil, fmt.Errorf("mynd stand-in: decode list: %w", err)
	}
	return recs, nil
}

// Get reads one F&F input by MYND's id: its status and statement number.
func (a *Adapter) Get(ctx context.Context, _ string, id string) (adapters.Record, error) {
	code, b, err := a.do(ctx, "GET", "/ff-inputs/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("mynd stand-in: input %s returned %d", id, code)
	}
	var rec adapters.Record
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, fmt.Errorf("mynd stand-in: decode input %s: %w", id, err)
	}
	return rec, nil
}

func arg(in core.Intent, k string) string {
	s, _ := in.Args[k].(string)
	return s
}

// Find looks for our earlier write before any send: an input carrying our
// reference (stage), or the input released under our reference (release).
// Several inputs with our reference are an error: a person must look.
func (a *Adapter) Find(ctx context.Context, in core.Intent) (adapters.Record, bool, error) {
	ref := core.Short(in.Key)
	switch in.Action {
	case ActStage:
		recs, err := a.byRef(ctx, ref)
		if err != nil {
			return nil, false, err
		}
		switch len(recs) {
		case 0:
			return nil, false, nil
		case 1:
			return recs[0], true, nil
		}
		return nil, false, fmt.Errorf("mynd stand-in: %d inputs carry our reference %s", len(recs), ref)
	case ActRelease:
		rec, err := a.Get(ctx, in.Action, arg(in, "input_id"))
		if err != nil {
			return nil, false, err
		}
		if str(rec, "release_ref") == ref {
			return rec, true, nil
		}
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("mynd stand-in: no find for %q", in.Action)
}

// Send performs the write once.
func (a *Adapter) Send(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	if _, ok := a.contract.Spec(in.Action); !ok {
		return adapters.Reply{}, fmt.Errorf("mynd stand-in: action %q is not in the contract", in.Action)
	}
	var code int
	var b []byte
	var err error
	switch in.Action {
	case ActStage:
		code, b, err = a.do(ctx, "POST", "/ff-inputs", map[string]any{
			"ref": core.Short(in.Key), "employee_id": in.Args["employee_id"], "payroll_id": in.Args["payroll_id"],
			"amount_inr": in.Args["amount_inr"], "period": in.Args["period"],
		})
	case ActRelease:
		code, b, err = a.do(ctx, "POST", "/ff-inputs/"+url.PathEscape(arg(in, "input_id"))+"/release", map[string]any{
			"release_ref": core.Short(in.Key), "amount_inr": in.Args["amount_inr"], "period": in.Args["period"],
		})
	default:
		return adapters.Reply{}, fmt.Errorf("mynd stand-in: no send for %q", in.Action)
	}
	if err != nil {
		return adapters.Reply{Status: code}, err
	}
	var body map[string]any
	_ = json.Unmarshal(b, &body)
	return adapters.Reply{Status: code, ID: str(body, "id"), Body: body}, nil
}

func sameAmount(rec adapters.Record, in core.Intent) bool {
	return fmt.Sprint(rec["amount_inr"]) == fmt.Sprint(in.Args["amount_inr"]) &&
		fmt.Sprint(rec["period"]) == fmt.Sprint(in.Args["period"])
}

// ReadBack asks the stand-in whether our write landed; what MYND then does
// with the input (its status) is read separately, through Get.
//   - stage: one input carries our reference with our amount and period:
//     applied, attributed (whatever its status, which the note names).
//   - release: the input carries our release reference and our amount:
//     applied, attributed.
func (a *Adapter) ReadBack(ctx context.Context, in core.Intent, _ adapters.Reply) (adapters.Verdict, error) {
	ref := core.Short(in.Key)
	var rec adapters.Record
	switch in.Action {
	case ActStage:
		recs, err := a.byRef(ctx, ref)
		if err != nil {
			return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
		}
		switch {
		case len(recs) == 0:
			return adapters.Verdict{State: adapters.StateNotApplied, Note: "no F&F input carries our reference (MYND stand-in)"}, nil
		case len(recs) > 1:
			return adapters.Verdict{State: adapters.StateUnknown, Note: fmt.Sprintf("%d F&F inputs carry our reference (MYND stand-in)", len(recs))}, nil
		}
		rec = recs[0]
	case ActRelease:
		r, err := a.Get(ctx, in.Action, arg(in, "input_id"))
		if err != nil {
			return adapters.Verdict{State: adapters.StateUnknown, Note: err.Error()}, nil
		}
		if str(r, "release_ref") != ref {
			return adapters.Verdict{State: adapters.StateNotApplied, Note: "the F&F input is not released under our reference (MYND stand-in)"}, nil
		}
		rec = r
	default:
		return adapters.Verdict{}, fmt.Errorf("mynd stand-in: no read-back for %q", in.Action)
	}
	if !sameAmount(rec, in) {
		return adapters.Verdict{State: adapters.StateNotApplied,
			Note: "an F&F input carries our reference but not our amount and period (MYND stand-in)"}, nil
	}
	note := "the F&F input carries our reference (MYND stand-in), status " + str(rec, "status")
	if s := str(rec, "statement_no"); s != "" {
		note += ", statement " + s
	}
	return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed, ExternalRef: str(rec, "id"), Note: note}, nil
}

// Health is OK only when the stand-in answers its health check.
func (a *Adapter) Health(ctx context.Context) adapters.Health {
	h := adapters.Health{Mode: a.contract.Mode, CheckedAt: time.Now().UTC(), Detail: "MYND payroll stand-in"}
	code, _, err := a.do(ctx, "GET", "/health", nil)
	if err != nil {
		h.Detail = err.Error()
		return h
	}
	h.OK = code == 200
	return h
}
