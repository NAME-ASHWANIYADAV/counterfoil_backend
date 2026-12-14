package webapp

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// Limits on /hooks/docusign, applied per source address before anything
// is verified. DocuSign Connect sends far fewer than this per minute; a
// missed webhook is covered by the sweep.
const (
	hookPerMinute  = 120  // posts per source address per minute
	hookMaxSources = 1024 // addresses remembered; the oldest window is evicted
)

type hookWindow struct {
	start time.Time
	n     int
}

// ipLimiter is a fixed-window counter per address with a bounded map.
type ipLimiter struct {
	mu   sync.Mutex
	wins map[string]*hookWindow
}

func newIPLimiter() *ipLimiter { return &ipLimiter{wins: map[string]*hookWindow{}} }

func (l *ipLimiter) allow(addr string, now time.Time) bool {
	ip, _, err := net.SplitHostPort(addr)
	if err != nil {
		ip = addr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.wins[ip]
	if w == nil || now.Sub(w.start) >= time.Minute {
		if w == nil && len(l.wins) >= hookMaxSources {
			l.evictOldest()
		}
		w = &hookWindow{start: now}
		l.wins[ip] = w
	}
	w.n++
	return w.n <= hookPerMinute
}

// evictOldest drops the address whose window started first. Called with
// l.mu held.
func (l *ipLimiter) evictOldest() {
	var oldest string
	var t time.Time
	for ip, w := range l.wins {
		if oldest == "" || w.start.Before(t) {
			oldest, t = ip, w.start
		}
	}
	delete(l.wins, oldest)
}

func (l *ipLimiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.wins)
}

// limitHook answers 429 when the caller's address is over its limit.
func (s *Server) limitHook(w http.ResponseWriter, r *http.Request) bool {
	if s.hookLimiter.allow(r.RemoteAddr, time.Now()) {
		return true
	}
	w.Header().Set("Retry-After", "60")
	http.Error(w, "too many requests", http.StatusTooManyRequests)
	return false
}
