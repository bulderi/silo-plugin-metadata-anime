package provider

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

func TestConfinedCheckRedirectRejectsSchemeDowngradeUserinfoAndLoop(t *testing.T) {
	t.Parallel()

	mustReq := func(rawURL string) *http.Request {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", rawURL, err)
		}
		return req
	}

	orig := mustReq("https://api.myanimelist.net/v2/anime/1")

	if err := confinedCheckRedirect(mustReq("https://api.myanimelist.net/v2/anime/2"), []*http.Request{orig}); err != nil {
		t.Fatalf("same-origin redirect unexpectedly rejected: %v", err)
	}
	if err := confinedCheckRedirect(mustReq("http://api.myanimelist.net/v2/anime/1"), []*http.Request{orig}); err == nil {
		t.Fatal("scheme-downgrading redirect was allowed")
	}
	if err := confinedCheckRedirect(mustReq("https://evil.example/v2/anime/1"), []*http.Request{orig}); err == nil {
		t.Fatal("cross-origin redirect was allowed")
	}
	if err := confinedCheckRedirect(mustReq("https://api.myanimelist.net:8443/v2/anime/1"), []*http.Request{orig}); err == nil {
		t.Fatal("port-changing redirect was allowed")
	}
	if err := confinedCheckRedirect(mustReq("https://attacker:pw@api.myanimelist.net/v2/anime/1"), []*http.Request{orig}); err == nil {
		t.Fatal("userinfo redirect was allowed")
	}
	if err := confinedCheckRedirect(nil, []*http.Request{orig}); err == nil {
		t.Fatal("nil redirect request was allowed")
	}
	if err := confinedCheckRedirect(&http.Request{}, []*http.Request{orig}); err == nil {
		t.Fatal("redirect request with nil URL was allowed")
	}

	via5 := []*http.Request{orig, orig, orig, orig, orig}
	if err := confinedCheckRedirect(mustReq("https://api.myanimelist.net/v2/anime/6"), via5); err == nil {
		t.Fatal("redirect chain of length 5 was allowed")
	}
}

type failingRoundTripper struct {
	err error
}

func (f failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, f.err
}

func TestMALClientRedactsClientIDInErrorsAndRejectsInvalidChars(t *testing.T) {
	t.Parallel()

	t.Run("cross-origin redirect echoing secret in Location", func(t *testing.T) {
		t.Parallel()
		const secret = "mal-secret+value/12345"
		var evilHits atomic.Int32
		evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			evilHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer evilSrv.Close()

		redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, evilSrv.URL+"/leak?raw="+secret+"&enc="+url.QueryEscape(secret), http.StatusFound)
		}))
		defer redirSrv.Close()

		client := NewMALClient(WithMALBaseURL(redirSrv.URL))
		_, err := client.Fetch(context.Background(), 1, secret)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Fetch redirect error = %v, want ErrUnavailable", err)
		}
		if evilHits.Load() != 0 {
			t.Fatalf("evil server received %d hit(s), want 0", evilHits.Load())
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), url.QueryEscape(secret)) {
			t.Fatalf("error leaked MAL client ID: %q", err.Error())
		}
	})

	t.Run("transport error containing secret is redacted", func(t *testing.T) {
		t.Parallel()
		const secret = "mal-secret-transport-999"
		hc := &http.Client{
			Transport: failingRoundTripper{err: errors.New("proxy rejected token " + secret)},
		}
		client := NewMALClient(
			WithMALBaseURL("https://api.myanimelist.net/v2"),
			WithMALHTTPClient(hc),
		)
		_, err := client.Fetch(context.Background(), 1, secret)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Fetch transport error = %v, want ErrUnavailable", err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("transport error leaked MAL client ID: %q", err.Error())
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("transport error missing [REDACTED] marker: %q", err.Error())
		}
	})

	t.Run("invalid header characters rejected before network call", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		client := NewMALClient(
			WithMALBaseURL(srv.URL),
			WithMALHTTPClient(srv.Client()),
		)
		for _, bad := range []string{"secret\r\nX-Evil: 1", "secret\x00tail", "secret\x7f"} {
			_, err := client.Fetch(context.Background(), 1, bad)
			if !errors.Is(err, ErrKeyRejected) {
				t.Fatalf("Fetch(%q) error = %v, want ErrKeyRejected", bad, err)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "X-Evil") {
				t.Fatalf("invalid client ID error leaked secret: %q", err.Error())
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("server received %d request(s) for invalid client IDs, want 0", hits.Load())
		}
	})

	t.Run("invalid client ID returns ErrKeyRejected while paused and spares limiter quota", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1,"title":"Test Anime"}`))
		}))
		defer srv.Close()

		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		client := NewMALClient(
			WithMALBaseURL(srv.URL),
			WithMALHTTPClient(srv.Client()),
			WithMALClock(func() time.Time { return now }),
		)
		// Give the limiter a single burst token with a 1-hour refill interval and
		// pause the gate so both checks would fail if validation ran after them.
		client.malLimiter = rate.NewLimiter(rate.Every(time.Hour), 1)
		client.gate.pauseUntil(now.Add(time.Minute), "test 429")

		for _, bad := range []string{"bad\r\nX-Injected: 1", "bad\x00id", "bad\x7f"} {
			if _, err := client.Fetch(context.Background(), 1, bad); !errors.Is(err, ErrKeyRejected) {
				t.Fatalf("Fetch(%q) while paused = %v, want ErrKeyRejected", bad, err)
			}
			if _, _, err := client.doGet(context.Background(), srv.URL+"/anime/1", client.malLimiter, bad, "MAL API"); !errors.Is(err, ErrKeyRejected) {
				t.Fatalf("doGet(%q) while paused = %v, want ErrKeyRejected", bad, err)
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("server received %d request(s) while paused with invalid client IDs, want 0", hits.Load())
		}

		// Lifting the pause must still allow an immediate valid Fetch using the
		// single untouched burst token (proving invalid calls consumed no quota).
		client.ResetPause()
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		media, err := client.Fetch(ctx, 1, "valid-client-id")
		if err != nil || media == nil || media.ID != 1 {
			t.Fatalf("Fetch(valid) after invalid calls = (%+v, %v), want media ID 1 using untouched limiter token", media, err)
		}
		if hits.Load() != 1 {
			t.Fatalf("server received %d request(s), want 1", hits.Load())
		}

		// Even with zero limiter burst (where Wait fails immediately), invalid
		// client IDs still return ErrKeyRejected instead of ErrRateLimited.
		client.malLimiter = rate.NewLimiter(0, 0)
		if _, err := client.Fetch(context.Background(), 2, "bad\nid"); !errors.Is(err, ErrKeyRejected) {
			t.Fatalf("Fetch(invalid) with zero-burst limiter = %v, want ErrKeyRejected", err)
		}
	})
}

func TestRedactSecretCoversRawQueryAndPathEncoding(t *testing.T) {
	t.Parallel()

	t.Run("spaces encoded as raw, plus, and percent-20", func(t *testing.T) {
		t.Parallel()
		const secret = "mal secret token"
		msg := "raw=" + secret + " query=" + url.QueryEscape(secret) + " path=" + url.PathEscape(secret)
		got := redactSecret(msg, secret)
		want := "raw=[REDACTED] query=[REDACTED] path=[REDACTED]"
		if got != want {
			t.Fatalf("redactSecret() = %q, want %q", got, want)
		}
	})

	t.Run("special characters and percent prefix overlap", func(t *testing.T) {
		t.Parallel()
		for _, secret := range []string{"tok+1/2=3&4%5", "my secret+val/1%2", "secret%"} {
			msg := "raw=" + secret + " query=" + url.QueryEscape(secret) + " path=" + url.PathEscape(secret)
			got := redactSecret(msg, secret)
			want := "raw=[REDACTED] query=[REDACTED] path=[REDACTED]"
			if got != want {
				t.Fatalf("redactSecret(%q) = %q, want %q", secret, got, want)
			}
		}
	})

	t.Run("secret substring of redacted marker does not re-match", func(t *testing.T) {
		t.Parallel()
		for _, secret := range []string{"[", "[R", "ED]"} {
			msg := "raw=" + secret + " query=" + url.QueryEscape(secret) + " path=" + url.PathEscape(secret)
			got := redactSecret(msg, secret)
			want := "raw=[REDACTED] query=[REDACTED] path=[REDACTED]"
			if got != want {
				t.Fatalf("redactSecret(%q) = %q, want %q", secret, got, want)
			}
		}
	})

	t.Run("empty secret leaves message unchanged", func(t *testing.T) {
		t.Parallel()
		const msg = "unchanged error message"
		if got := redactSecret(msg, ""); got != msg {
			t.Fatalf("redactSecret(empty) = %q, want %q", got, msg)
		}
	})
}

func newOversizedServer(t *testing.T, totalBytes int64) *httptest.Server {
	t.Helper()
	chunk := bytes.Repeat([]byte("a"), 64*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		var written int64
		for written < totalBytes {
			toWrite := chunk
			if rem := totalBytes - written; rem < int64(len(toWrite)) {
				toWrite = toWrite[:rem]
			}
			n, err := w.Write(toWrite)
			written += int64(n)
			if err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOversizedResponseBodiesRejected(t *testing.T) {
	t.Parallel()

	t.Run("AniList body over limit", func(t *testing.T) {
		t.Parallel()
		srv := newOversizedServer(t, anilistMaxBodyBytes+1024)
		client := NewAniListClient(
			WithAniListEndpoint(srv.URL),
			WithAniListHTTPClient(srv.Client()),
			WithAniListBatchWindow(5*time.Millisecond),
		)
		_, err := client.FetchMany(context.Background(), []int{1})
		if !errors.Is(err, ErrUnusableAnswer) {
			t.Fatalf("AniList oversized error = %v, want ErrUnusableAnswer", err)
		}
	})

	t.Run("MAL and Jikan bodies over limit", func(t *testing.T) {
		t.Parallel()
		srv := newOversizedServer(t, malMaxBodyBytes+1024)
		client := NewMALClient(
			WithMALBaseURL(srv.URL),
			WithJikanBaseURL(srv.URL),
			WithMALHTTPClient(srv.Client()),
		)
		if _, err := client.Fetch(context.Background(), 1, "official-key"); !errors.Is(err, ErrUnusableAnswer) {
			t.Fatalf("MAL official oversized error = %v, want ErrUnusableAnswer", err)
		}
		if _, err := client.Fetch(context.Background(), 2, ""); !errors.Is(err, ErrUnusableAnswer) {
			t.Fatalf("Jikan oversized error = %v, want ErrUnusableAnswer", err)
		}
	})

	t.Run("IDMapper body over limit", func(t *testing.T) {
		t.Parallel()
		srv := newOversizedServer(t, mappingMaxBytes+1024)
		mapper := NewIDMapper(
			WithMappingURL(srv.URL),
			WithMappingHTTPClient(srv.Client()),
			WithMappingCachePath(""),
			WithMappingMinEntries(1),
		)
		_, err := mapper.Lookup(context.Background(), "movie", map[string]string{"tmdb": "90100"})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("IDMapper oversized error = %v, want ErrUnavailable", err)
		}
	})
}

func TestParseRetryAfterAndRateLimitResetBounds(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	fallback := 60 * time.Second

	if got := parseRetryAfter("9223372036854775807", now, fallback); got != maxRetryAfter {
		t.Fatalf("parseRetryAfter(MaxInt64) = %v, want %v", got, maxRetryAfter)
	}
	if got := parseRetryAfter("9999999999", now, fallback); got != maxRetryAfter {
		t.Fatalf("parseRetryAfter(9999999999) = %v, want %v", got, maxRetryAfter)
	}
	if got := parseRetryAfter("Wed, 21 Oct 2099 07:28:00 GMT", now, fallback); got != maxRetryAfter {
		t.Fatalf("parseRetryAfter(far-future date) = %v, want %v", got, maxRetryAfter)
	}
	if got := parseRetryAfter("Thu, 01 Jan 1970 00:00:00 GMT", now, fallback); got != fallback {
		t.Fatalf("parseRetryAfter(past date) = %v, want fallback %v", got, fallback)
	}
	if got := parseRetryAfter("-5", now, fallback); got != fallback {
		t.Fatalf("parseRetryAfter(-5) = %v, want fallback %v", got, fallback)
	}

	// X-RateLimit-Reset far in the future must be capped at maxRetryAfter, not pause for centuries.
	var (
		mu          sync.Mutex
		currentTime = now
		remHdr      = "0"
		resetHdr    = "9999999999"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		w.Header().Set("X-RateLimit-Remaining", remHdr)
		w.Header().Set("X-RateLimit-Reset", resetHdr)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"Page":{"media":[{"id":1,"averageScore":80},{"id":2,"averageScore":82}]}}}`))
	}))
	defer srv.Close()

	client := NewAniListClient(
		WithAniListEndpoint(srv.URL),
		WithAniListHTTPClient(srv.Client()),
		WithAniListBatchWindow(5*time.Millisecond),
		WithAniListClock(func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return currentTime
		}),
	)
	if _, err := client.FetchMany(context.Background(), []int{1}); err != nil {
		t.Fatalf("initial FetchMany error = %v", err)
	}
	if _, err := client.FetchMany(context.Background(), []int{2}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("paused FetchMany error = %v, want ErrRateLimited", err)
	}

	// Advancing past maxRetryAfter must lift the capped pause.
	mu.Lock()
	currentTime = currentTime.Add(maxRetryAfter + time.Second)
	remHdr = "25"
	resetHdr = ""
	mu.Unlock()

	if res, err := client.FetchMany(context.Background(), []int{2}); err != nil || res[2] == nil {
		t.Fatalf("post-cap FetchMany = (%+v, %v), want resumed fetch", res, err)
	}
}

func TestHTTPSURLRejectsMalformedAndDangerousURLs(t *testing.T) {
	t.Parallel()

	valid := "https://s4.anilist.co/file/poster.jpg"
	if got := ValidHTTPSURL("  " + valid + "  "); got != valid {
		t.Fatalf("ValidHTTPSURL(valid) = %q, want %q", got, valid)
	}

	invalid := []string{
		"",
		"http://s4.anilist.co/file/poster.jpg",
		"https://",
		"https:///etc/passwd",
		"https://:443/poster.jpg",
		"https://user:pass@s4.anilist.co/poster.jpg",
		"https://s4.anilist.co/poster.jpg\r\nX-Injected: 1",
		"javascript:alert(1)",
	}
	for _, raw := range invalid {
		if got := ValidHTTPSURL(raw); got != "" {
			t.Fatalf("ValidHTTPSURL(%q) = %q, want empty", raw, got)
		}
	}
}
