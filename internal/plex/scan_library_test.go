package plex

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestScanTargets(t *testing.T) {
	sections := []LibrarySection{
		{Key: "1", Type: "movie", Locations: []string{"/mnt/movies"}},
		{Key: "4", Type: "movie", Locations: []string{"/media/dubbed"}},
		{Key: "5", Type: "show", Locations: []string{"/media/tv-kids"}}, // listed before the real TV library
		{Key: "2", Type: "show", Locations: []string{"/media/tv"}},
	}
	for _, tc := range []struct {
		name, category, path string
		want                 []scanTarget
	}{
		{"the library holding the file, not the first", "episode", "/media/tv/Show (2026)/Season 01/a.mkv",
			[]scanTarget{{"2", "/media/tv/Show (2026)"}}},
		{"a similar prefix is not a match", "episode", "/media/tv-kids/Show/a.mkv",
			[]scanTarget{{"5", "/media/tv-kids/Show"}}},
		{"unclaimed path scans every library of the type", "movie", "/media/movies.upper/Film (2024)/a.mkv",
			[]scanTarget{{"1", ""}, {"4", ""}}},
	} {
		if got := scanTargets(sections, tc.category, tc.path); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestRefreshSendsTheFolder(t *testing.T) {
	var path, folder string
	status := http.StatusOK
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, folder = r.URL.Path, r.URL.Query().Get("path")
		w.WriteHeader(status)
	}))
	defer ts.Close()
	c := New("token")
	target := scanTarget{"2", "/media/tv/Tom & Jerry (2026)"}
	if err := c.refresh(Server{URI: ts.URL}, target); err != nil {
		t.Fatal(err)
	}
	if path != "/library/sections/2/refresh" || folder != target.folder {
		t.Errorf("requested %s for %q", path, folder)
	}
	status = http.StatusUnauthorized
	if err := c.refresh(Server{URI: ts.URL}, target); err == nil {
		t.Error("a refused scan should be reported")
	}
}
