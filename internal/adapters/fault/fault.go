// Package fault wraps an adapter with a switchable fault, for drills and
// demos: a reply that never arrives after the write happened, a timeout
// before the write, a success that never touched the target, a slow read-back.
package fault

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
)

// Fault modes.
const (
	DropReplyAfterSend = "drop_reply_after_send" // Send happens, the reply is discarded and an error returned
	TimeoutBeforeSend  = "timeout_before_send"   // Send never reaches the inner adapter; a timeout error returned
	FakeSuccessNoSend  = "fake_success_no_send"  // Send reports 201 without reaching the inner adapter
	SlowReadback       = "slow_readback"         // ReadBack waits Delay before answering
	// DuplicateWebhook has the webhook receiver handle the next verified
	// delivery twice, as a provider redelivering it would. A real provider
	// cannot be made to send twice, so the duplicate is made on our side.
	DuplicateWebhook = "duplicate_webhook"
)

// ErrInjected is wrapped by every error the injector produces.
var ErrInjected = errors.New("injected fault")

// Fault describes one active fault.
type Fault struct {
	Mode      string        `json:"mode"`
	Delay     time.Duration `json:"delay,omitempty"`     // used by slow_readback
	Remaining int           `json:"remaining,omitempty"` // >0: clears itself after that many uses; 0: until cleared
}

// Injector wraps an adapter and applies the active fault, if any. It is safe
// for concurrent use.
type Injector struct {
	inner adapters.Adapter

	mu     sync.Mutex
	active Fault
	on     bool
}

// Wrap returns an Injector around a, with no fault active.
func Wrap(a adapters.Adapter) *Injector { return &Injector{inner: a} }

// Set activates a fault, replacing any current one.
func (i *Injector) Set(f Fault) error {
	switch f.Mode {
	case DropReplyAfterSend, TimeoutBeforeSend, FakeSuccessNoSend, SlowReadback, DuplicateWebhook:
	default:
		return fmt.Errorf("fault: unknown mode %q", f.Mode)
	}
	if f.Delay < 0 {
		return fmt.Errorf("fault: negative delay %v for mode %q", f.Delay, f.Mode)
	}
	if f.Remaining < 0 {
		return fmt.Errorf("fault: negative remaining %d for mode %q", f.Remaining, f.Mode)
	}
	i.mu.Lock()
	i.active, i.on = f, true
	i.mu.Unlock()
	return nil
}

// Clear removes any active fault.
func (i *Injector) Clear() {
	i.mu.Lock()
	i.active, i.on = Fault{}, false
	i.mu.Unlock()
}

// Active returns a copy of the active fault.
func (i *Injector) Active() (Fault, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.active, i.on
}

// take reports the active fault if its mode is one of modes, and counts the use.
func (i *Injector) take(modes ...string) (Fault, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.on {
		return Fault{}, false
	}
	for _, m := range modes {
		if i.active.Mode != m {
			continue
		}
		f := i.active
		if i.active.Remaining > 0 {
			i.active.Remaining--
			if i.active.Remaining == 0 {
				i.active, i.on = Fault{}, false
			}
		}
		return f, true
	}
	return Fault{}, false
}

func (i *Injector) Name() string                { return i.inner.Name() }
func (i *Injector) Contract() adapters.Contract { return i.inner.Contract() }

func (i *Injector) Find(ctx context.Context, in core.Intent) (adapters.Record, bool, error) {
	return i.inner.Find(ctx, in)
}

func (i *Injector) Send(ctx context.Context, in core.Intent) (adapters.Reply, error) {
	f, ok := i.take(DropReplyAfterSend, TimeoutBeforeSend, FakeSuccessNoSend)
	if !ok {
		return i.inner.Send(ctx, in)
	}
	switch f.Mode {
	case DropReplyAfterSend:
		_, err := i.inner.Send(ctx, in)
		if err != nil {
			return adapters.Reply{}, fmt.Errorf("%w: reply dropped after send (inner error also: %w)", ErrInjected, err)
		}
		return adapters.Reply{}, fmt.Errorf("%w: reply dropped after send", ErrInjected)
	case TimeoutBeforeSend:
		return adapters.Reply{}, fmt.Errorf("%w: timeout before send: %w", ErrInjected, context.DeadlineExceeded)
	default: // FakeSuccessNoSend
		return adapters.Reply{Status: 201, ID: "FAKE-" + core.Short(in.Key)}, nil
	}
}

func (i *Injector) ReadBack(ctx context.Context, in core.Intent, r adapters.Reply) (adapters.Verdict, error) {
	if f, ok := i.take(SlowReadback); ok && f.Delay > 0 {
		t := time.NewTimer(f.Delay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return adapters.Verdict{}, ctx.Err()
		}
	}
	return i.inner.ReadBack(ctx, in, r)
}

func (i *Injector) Health(ctx context.Context) adapters.Health {
	h := i.inner.Health(ctx)
	if f, ok := i.Active(); ok {
		note := "(fault: " + f.Mode + ")"
		if h.Detail != "" {
			note = " " + note
		}
		h.Detail += note
	}
	return h
}

// List passes through to the wrapped adapter when it can list.
func (i *Injector) List(ctx context.Context, action, ref string) ([]adapters.Record, error) {
	l, ok := i.inner.(adapters.Lister)
	if !ok {
		return nil, fmt.Errorf("adapter %s cannot list records: %w", i.inner.Name(), adapters.ErrUnsupported)
	}
	return l.List(ctx, action, ref)
}

// Get passes through to the wrapped adapter when it can read by id.
func (i *Injector) Get(ctx context.Context, action, id string) (adapters.Record, error) {
	g, ok := i.inner.(adapters.Getter)
	if !ok {
		return nil, fmt.Errorf("adapter %s cannot read records by id: %w", i.inner.Name(), adapters.ErrUnsupported)
	}
	return g.Get(ctx, action, id)
}

// Document passes through to the wrapped adapter when it can download
// documents.
func (i *Injector) Document(ctx context.Context, id string) ([]byte, error) {
	d, ok := i.inner.(adapters.Documenter)
	if !ok {
		return nil, fmt.Errorf("adapter %s cannot download documents: %w", i.inner.Name(), adapters.ErrUnsupported)
	}
	return d.Document(ctx, id)
}

// TakeDuplicateWebhook reports whether the next verified webhook should be
// handled twice, and counts the use.
func (i *Injector) TakeDuplicateWebhook() bool {
	_, ok := i.take(DuplicateWebhook)
	return ok
}
