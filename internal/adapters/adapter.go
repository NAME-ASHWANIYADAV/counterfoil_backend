// Package adapters defines the vendor-neutral boundary between the kernel and
// the outside systems it acts on. An adapter does the work; its JSON contract
// declares what it may send and how its effects are confirmed.
package adapters

import (
	"context"
	"errors"
	"time"

	"counterfoil/internal/core"
)

// Verdict states: what a read-back concluded about an effect.
const (
	StateApplied    = "applied"
	StateNotApplied = "not_applied"
	StateUnknown    = "unknown"
)

// Adapter is one connection to an outside system.
type Adapter interface {
	Name() string
	Contract() Contract
	// Find looks for an existing record matching the intent's identity.
	Find(ctx context.Context, in core.Intent) (Record, bool, error)
	// Send performs the write once per call; it does not decide whether to retry.
	Send(ctx context.Context, in core.Intent) (Reply, error)
	// ReadBack checks the target to learn whether the send took effect.
	ReadBack(ctx context.Context, in core.Intent, r Reply) (Verdict, error)
	Health(ctx context.Context) Health
}

// Record is a record read from the target system.
type Record map[string]any

// Reply is what the target said in answer to a send.
type Reply struct {
	Status int            `json:"status"`
	ID     string         `json:"id,omitempty"`
	Body   map[string]any `json:"body,omitempty"`
}

// Verdict is the outcome of a read-back. Evidence uses the core.Ev* levels.
type Verdict struct {
	State       string `json:"state"`
	Evidence    string `json:"evidence"`
	ExternalRef string `json:"external_ref,omitempty"`
	Note        string `json:"note,omitempty"`
}

// Health is a point-in-time report on an adapter's connection.
type Health struct {
	OK        bool      `json:"ok"`
	Mode      string    `json:"mode"`
	Detail    string    `json:"detail,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// Lister is an optional capability: list the target's records carrying a
// reference (every record when ref is ""). The Admin sheet needs it: rows
// are matched by Ref, never by position, and zero or several rows with our
// Ref are each a finding of their own.
type Lister interface {
	List(ctx context.Context, action, ref string) ([]Record, error)
}

// ErrConflict is wrapped by a Find that met a record for the same natural
// key that is not ours (it does not carry our reference). The dispatcher
// sends nothing and hands the step to a person, whatever the effect's
// retry safety.
var ErrConflict = errors.New("a record for this key exists and is not ours")

// ErrNotFound is returned by Getter.Get when the target itself says the
// record does not exist (not when it cannot be reached).
var ErrNotFound = errors.New("the target has no such record")

// ErrUnsupported is returned by a wrapper (the fault injector) whose
// wrapped adapter lacks the optional capability called.
var ErrUnsupported = errors.New("the adapter does not offer this capability")

// Documenter is an optional capability: download a record's document
// (an e-signature envelope's combined signed PDF, for example).
type Documenter interface {
	Document(ctx context.Context, id string) ([]byte, error)
}

// Getter is an optional capability: read one record by the target's own
// id (an e-signature envelope's status, for example).
type Getter interface {
	Get(ctx context.Context, action, id string) (Record, error)
}
