package provider

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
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

// wrapWaitError maps rate-limiter wait errors cleanly: caller cancellations and
// deadlines stay context errors (mapped to Canceled / DeadlineExceeded at the
// gRPC boundary), while rate.Limiter refusing a wait that exceeds the deadline
// without ctx being done maps to ErrRateLimited.
func wrapWaitError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return fmt.Errorf("%w: %v", ErrRateLimited, err)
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
