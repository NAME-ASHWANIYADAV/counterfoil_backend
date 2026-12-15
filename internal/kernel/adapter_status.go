package kernel

import (
	"context"
	"sort"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth"
)

// FamilyStatus is one bound action family on the adapter health page.
type FamilyStatus struct {
	Family    string
	Adapter   string
	Mode      string // standin or real
	System    string
	OK        bool
	Detail    string
	CheckedAt time.Time
}

// Modes lists each bound family's adapter and mode, without asking any
// adapter for its health (cheap: every page's banner uses it).
func (a *App) Modes() []FamilyStatus {
	var out []FamilyStatus
	for fam, name := range a.adapters.Families() {
		fs := FamilyStatus{Family: fam, Adapter: name, Mode: "unregistered"}
		if ad, ok := a.adapters.Adapter(name); ok {
			c := ad.Contract()
			fs.Mode, fs.System = c.Mode, c.System
		}
		out = append(out, fs)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Family < out[j].Family })
	return out
}

// AdapterStatus is Modes with each adapter's health. Health details are
// redacted again here: the page shows them to people.
func (a *App) AdapterStatus(ctx context.Context) []FamilyStatus {
	out := a.Modes()
	cache := map[string]adapters.Health{}
	for i := range out {
		ad, ok := a.adapters.Adapter(out[i].Adapter)
		if !ok {
			out[i].Detail = "bound but not registered"
			continue
		}
		h, seen := cache[out[i].Adapter]
		if !seen {
			c, cancel := context.WithTimeout(ctx, 2*a.cfg.DispatchTimeout)
			h = ad.Health(c)
			cancel()
			cache[out[i].Adapter] = h
		}
		out[i].OK, out[i].Detail, out[i].CheckedAt = h.OK, oauth.Redact(h.Detail), h.CheckedAt
	}
	return out
}
