package newznab

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const emptyRSS = `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel></channel></rss>`

// indexer serves whatever handle does and counts the requests that reach it.
func indexer(t *testing.T, handle http.HandlerFunc) (*Client, *int) {
	t.Helper()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	return New("test", srv.URL, "key"), &hits
}

func body(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(s)) }
}

func TestRateLimitPausesSearches(t *testing.T) {
	for name, handle := range map[string]http.HandlerFunc{
		"omgwtf's 102": body(`<error code="102" description="Daily Hits Limit Reached"/>`),
		"standard 500": body(`<error code="500" description="Request limit reached"/>`),
		"http 429":     func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) },
	} {
		t.Run(name, func(t *testing.T) {
			c, hits := indexer(t, handle)
			if _, err := c.Search("a"); !errors.Is(err, ErrRateLimited) || !IsRetryable(err) {
				t.Fatalf("first search: %v, want a retryable rate limit", err)
			}
			if _, err := c.Search("b"); !errors.Is(err, ErrPaused) || !IsRetryable(err) {
				t.Fatalf("second search: %v, want paused", err)
			}
			if *hits != 1 {
				t.Errorf("indexer got %d requests, want 1", *hits)
			}
			until, limited := c.SearchPause()
			if wait := time.Until(until); !limited || wait < 14*time.Minute || wait > 15*time.Minute {
				t.Errorf("paused for %v, limited=%v; want 15m, true", wait, limited)
			}
		})
	}
}

func TestRetryAfterIsHonoured(t *testing.T) {
	c, _ := indexer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	c.Search("a")
	until, _ := c.SearchPause()
	if wait := time.Until(until); wait < 119*time.Minute || wait > 2*time.Hour {
		t.Errorf("paused for %v, want 2h", wait)
	}
}

func TestOutagePausesBrieflyAndIsNotCalledALimit(t *testing.T) {
	c, _ := indexer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	c.Search("a")
	until, limited := c.SearchPause()
	if wait := time.Until(until); limited || wait <= 0 || wait > time.Minute {
		t.Errorf("paused for %v, limited=%v; want about 1m, false", wait, limited)
	}
}

func TestOurOwnMistakesDoNotPause(t *testing.T) {
	c, _ := indexer(t, body(`<error code="201" description="Incorrect parameter"/>`))
	if _, err := c.Search("a"); err == nil {
		t.Fatal("want an error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.SearchContext(ctx, "b")
	if until, _ := c.SearchPause(); !until.IsZero() {
		t.Errorf("paused until %v", until)
	}
}

// A refused download arrives as 200 with an error document. It must not reach
// the NZB parser, which would condemn the release as corrupt.
func TestRefusedDownloadIsNotAnNZB(t *testing.T) {
	c, _ := indexer(t, body(`<?xml version="1.0"?><error code="501" description="Download limit reached"/>`))
	data, err := c.FetchNZB(context.Background(), c.URL+"/getnzb/1", 0)
	if data != nil || !errors.Is(err, ErrRateLimited) || !IsRetryable(err) {
		t.Errorf("got %q, %v; want a retryable rate limit", data, err)
	}
	if until, _ := c.SearchPause(); !until.IsZero() {
		t.Error("a download limit should not pause searches")
	}
}

// Caps used to shorten the shared client's timeout to 5s for good.
func TestCapsLeavesTheClientTimeoutAlone(t *testing.T) {
	c, _ := indexer(t, body(emptyRSS))
	if err := c.Caps(); err != nil {
		t.Fatal(err)
	}
	if c.http.Timeout != 30*time.Second {
		t.Errorf("timeout = %v", c.http.Timeout)
	}
}
