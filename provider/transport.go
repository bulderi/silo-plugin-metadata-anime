package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxRetryAfter = 1 * time.Hour

// newConfinedHTTPClient creates an HTTP client that rejects cross-origin and
// scheme-downgrading redirects so credentials such as X-MAL-CLIENT-ID and
// traffic stay confined to the configured upstream host (see SECURITY.md).
func newConfinedHTTPClient(timeout time.Duration, transport http.RoundTripper) *http.Client {
	return &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: confinedCheckRedirect,
	}
}

func confinedCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("stopped after 5 redirects")
	}
	if req.URL.User != nil {
		return errors.New("blocked redirect with userinfo")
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
		maxSecs := int(maxRetryAfter / time.Second)
		if secs >= maxSecs {
			return maxRetryAfter
		}
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(raw); err == nil {
		if d := at.Sub(now); d > 0 {
			return min(d, maxRetryAfter)
		}
	}
	return fallback
}

// isValidHeaderSecret reports whether v can be sent in a header. No real client
// ID is longer than 1024 bytes.
func isValidHeaderSecret(v string) bool {
	for i := range len(v) {
		if v[i] < 0x20 || v[i] >= 0x7f {
			return false
		}
	}
	return len(v) <= 1024
}

// redactSecret hides secret with any of its characters percent-encoded or
// escaped by %q, in any letter case. Go's HTTP errors quote what the server
// sent, so the server decides how an ID it echoes is written.
func redactSecret(msg, secret string) string {
	if secret == "" {
		return msg
	}
	var b strings.Builder
	b.WriteString("(?i)")
	for _, char := range []byte(secret) {
		fmt.Fprintf(&b, `(?:%%%02x|\\?%s`, char, regexp.QuoteMeta(string(rune(char))))
		if char == ' ' {
			b.WriteString(`|\+`)
		}
		b.WriteByte(')')
	}
	return regexp.MustCompile(b.String()).ReplaceAllLiteralString(msg, "[REDACTED]")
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

// Official MAL authentication failures are handled before this check.
func sourceUnavailable(status int) bool {
	return status >= 500 || status == http.StatusRequestTimeout || status == http.StatusForbidden
}

func maintenancePage(body []byte) bool {
	if http.DetectContentType(body) != "text/html; charset=utf-8" {
		return false
	}
	page := strings.ToLower(string(body))
	return strings.Contains(page, "maintenance") || strings.Contains(page, "service unavailable")
}

// readAnswer returns the body of a successful answer of at most maxBytes. The
// caller has already handled the statuses that mean something to it alone.
func readAnswer(resp *http.Response, source string, maxBytes int, secret string) ([]byte, error) {
	if sourceUnavailable(resp.StatusCode) {
		return nil, fmt.Errorf("%w: %s HTTP %d", ErrUnavailable, source, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s HTTP %d", ErrUnusableAnswer, source, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read %s body: %s", ErrUnavailable, source, redactSecret(err.Error(), secret))
	}
	if len(body) > maxBytes {
		return nil, fmt.Errorf("%w: %s response too large", ErrUnusableAnswer, source)
	}
	if maintenancePage(body) {
		return nil, fmt.Errorf("%w: %s maintenance page", ErrUnavailable, source)
	}
	return body, nil
}

// unmarshalAnswer decodes an upstream answer. It replaces NUL characters,
// which PostgreSQL rejects: one would keep Silo from saving the title at all.
func unmarshalAnswer(body []byte, v any) error {
	return json.Unmarshal(bytes.ReplaceAll(body, []byte(`\u0000`), []byte(`\ufffd`)), v)
}
