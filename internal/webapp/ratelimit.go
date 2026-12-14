package webapp

import (
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Limits on /hooks/docusign. The Connect HMAC is checked first (it is
// cheap); only requests that fail it count against their source, so
// forged traffic cannot starve signed webhooks. DocuSign Connect sends far
// fewer than this per minute; a missed webhook is covered by the sweep.
const (
	hookPerMinute  = 120       // unverified posts per source per minute
	hookMaxSources = 1024      // sources remembered; when full, new sources are refused
	hookMaxBody    = 256 << 10 // bytes read from a webhook; Connect messages are far smaller
)

type hookWindow struct {
	start time.Time
	n     int
}

// ipLimiter is a fixed-window counter per source with a bounded map. A
// source still inside its window is never evicted: when the map is full
// of live windows a new source is refused instead.
type ipLimiter struct {
	mu   sync.Mutex
	wins map[string]*hookWindow
}

func newIPLimiter() *ipLimiter { return &ipLimiter{wins: map[string]*hookWindow{}} }

// over reports, without counting anything, whether key has already used
// its budget in its current window.
func (l *ipLimiter) over(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.wins[key]
	return w != nil && now.Sub(w.start) < time.Minute && w.n >= hookPerMinute
}

func (l *ipLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.wins[key]
	if w == nil {
		if len(l.wins) >= hookMaxSources {
			l.dropExpired(now)
			if len(l.wins) >= hookMaxSources {
				return false
			}
		}
		w = &hookWindow{start: now}
		l.wins[key] = w
	} else if now.Sub(w.start) >= time.Minute {
		w.start, w.n = now, 0
	}
	w.n++
	return w.n <= hookPerMinute
}

// dropExpired forgets sources whose window has closed. Called with l.mu
// held.
func (l *ipLimiter) dropExpired(now time.Time) {
	for k, w := range l.wins {
		if now.Sub(w.start) >= time.Minute {
			delete(l.wins, k)
		}
	}
}

func (l *ipLimiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.wins)
}

// hookSource is the key a request is limited under: the client address,
// IPv6 grouped by /64 (one host can hold a whole /64). X-Forwarded-For is
// read only when CFOIL_TRUSTED_PROXY is set (on Render), and then only its
// rightmost entry, the one our proxy appended; anything to its left is
// the client's own claim.
func hookSource(r *http.Request) string {
	addr := r.RemoteAddr
	if host, _, err := net.SplitHostPort(addr); err == nil {
		addr = host
	}
	if os.Getenv("CFOIL_TRUSTED_PROXY") != "" {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			parts := strings.Split(xff[len(xff)-1], ",")
			if last := strings.TrimSpace(parts[len(parts)-1]); last != "" {
				addr = last
			}
		}
	}
	ip := net.ParseIP(addr)
	if ip == nil {
		return addr
	}
	if ip.To4() != nil {
		return ip.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// tooMany answers 429.
func tooMany(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	http.Error(w, "too many requests", http.StatusTooManyRequests)
}
