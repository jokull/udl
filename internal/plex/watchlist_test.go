package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWatchlistConditionalAndPaged(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("X-Plex-Token") != "secret" {
			t.Fatalf("token query = %q", r.URL.Query().Get("X-Plex-Token"))
		}
		if r.Header.Get("If-None-Match") == `W/"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `W/"v1"`)
		start := r.URL.Query().Get("X-Plex-Container-Start")
		if start == "" {
			fmt.Fprint(w, `<?xml version="1.0"?><MediaContainer totalSize="2"><Video type="movie" title="One" year="2026"><Guid id="imdb://tt1"/><Guid id="tmdb://101"/></Video></MediaContainer>`)
			return
		}
		if start != "1" {
			t.Fatalf("second page start = %q", start)
		}
		fmt.Fprint(w, `<?xml version="1.0"?><MediaContainer totalSize="2"><Directory type="show" title="Two" year="2025"><Guid id="tmdb://202"/></Directory></MediaContainer>`)
	}))
	defer srv.Close()

	c := New("secret")
	c.watchlistURL = srv.URL
	got, err := c.Watchlist(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if got.ETag != `W/"v1"` || got.NotModified || len(got.Items) != 2 {
		t.Fatalf("result = %+v", got)
	}
	if got.Items[0].TMDBID != 101 || got.Items[0].IMDBID != "tt1" || got.Items[1].Type != "show" {
		t.Fatalf("items = %+v", got.Items)
	}

	unchanged, err := c.Watchlist(context.Background(), got.ETag)
	if err != nil {
		t.Fatal(err)
	}
	if !unchanged.NotModified || len(unchanged.Items) != 0 {
		t.Fatalf("conditional result = %+v", unchanged)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
}
