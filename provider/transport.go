package provider

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// newConfinedHTTPClient creates an HTTP client that rejects cross-origin and
// scheme-downgrading redirects so credentials such as X-MAL-CLIENT-ID and
// traffic stay confined to the configured upstream host (see SECURITY.md).
func newConfinedHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: confinedCheckRedirect,
	}
}

func confinedCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("stopped after 5 redirects")
	}
	if len(via) == 0 || via[0] == nil || via[0].URL == nil {
		return nil
	}
	orig := via[0].URL
	if !strings.EqualFold(req.URL.Scheme, orig.Scheme) || !strings.EqualFold(req.URL.Host, orig.Host) {
		return fmt.Errorf("blocked cross-origin redirect from %s://%s to %s://%s", orig.Scheme, orig.Host, req.URL.Scheme, req.URL.Host)
	}
	return nil
}

func parseRetryAfter(raw string, now time.Time, fallback time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(raw); err == nil {
		if d := at.Sub(now); d > 0 {
			return d
		}
	}
	return fallback
}

// pauseGate tracks a monotonic rate-limit pause window and logs each pause
// episode once until it expires or is reset.
type pauseGate struct {
	mu     sync.Mutex
	until  time.Time
	logged bool
	label  string
}

func (g *pauseGate) check(now time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Before(g.until) {
		return ErrRateLimited
	}
	g.logged = false
	return nil
}

func (g *pauseGate) pauseUntil(until time.Time, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if until.After(g.until) {
		g.until = until
	}
	if !g.logged {
		g.logged = true
		log.Printf("anime-metadata: %s paused until %s (%s)", g.label, g.until.UTC().Format(time.RFC3339), reason)
	}
}

func (g *pauseGate) reset() {
	g.mu.Lock()
	g.until = time.Time{}
	g.logged = false
	g.mu.Unlock()
}
